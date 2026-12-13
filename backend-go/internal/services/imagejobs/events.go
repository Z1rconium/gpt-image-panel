package imagejobs

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

var activeStatusSlice = []string{"queued", "running"}

// imageJobPollBaseInterval reads the SSE poll base interval from the store so
// hot reloads of IMAGE_JOB_UNIT_POLL_INTERVAL_SECONDS apply to live feeds.
func imageJobPollBaseInterval(cfgStore *config.Store) time.Duration {
	if cfg := cfgStore.Load(); cfg != nil && cfg.ImageJobUnitPollIntervalSeconds > 0 {
		return time.Duration(cfg.ImageJobUnitPollIntervalSeconds * float64(time.Second))
	}
	return 350 * time.Millisecond
}

func (s *Service) ensureSSEFeeds() (*ssefeed.KeyedFeed, *ssefeed.KeyedFeed) {
	if pair := s.sseFeeds.Load(); pair != nil {
		return pair.jobFeed, pair.listFeed
	}
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if pair := s.sseFeeds.Load(); pair != nil {
		return pair.jobFeed, pair.listFeed
	}
	var jf, lf *ssefeed.KeyedFeed
	if s.store != nil && s.cfgStore != nil {
		jf = ssefeed.NewKeyedFeed(
			"GenerateJob",
			s.cfgStore,
			s.metrics,
			s.logger,
			"sse.poll_queries.generate",
			imageJobPollBaseInterval(s.cfgStore),
			func(ctx context.Context, keys []string) (map[string]string, error) {
				_, _, edges, err := s.store.GetGenerateSSEEdges(ctx, nil, keys, false)
				return edges, err
			},
			func(ctx context.Context, key string) (ssefeed.Event, error) {
				row, err := s.store.GetGenerateJob(ctx, key)
				if err != nil {
					return ssefeed.Event{}, err
				}
				if row == nil {
					return ssefeed.Event{Missing: true}, nil
				}
				return ssefeed.Event{Event: "job", Data: row.ToGenerateJobStatus()}, nil
			},
			ssefeed.WithBatchReadEvents(func(ctx context.Context, keys []string) (map[string]ssefeed.Event, error) {
				// Batch the same round's changed keys through the existing
				// batch fetch; absent rows keep the Missing close-frame
				// semantics of the single-key read.
				rows, err := s.store.GetGenerateJobsByIDs(ctx, keys)
				if err != nil {
					return nil, err
				}
				out := make(map[string]ssefeed.Event, len(keys))
				for _, id := range keys {
					row := rows[id]
					if row == nil {
						out[id] = ssefeed.Event{Missing: true}
						continue
					}
					out[id] = ssefeed.Event{Event: "job", Data: row.ToGenerateJobStatus()}
				}
				return out, nil
			}),
			ssefeed.WithBaseIntervalFn(func() time.Duration {
				return imageJobPollBaseInterval(s.cfgStore)
			}),
			ssefeed.WithPollContext(s.ssePollCtxFn),
		)
		if s.topology != nil {
			jf.SetTopology(s.topology)
		}
	}
	if lf == nil && s.store != nil && s.cfgStore != nil {
		lf = ssefeed.NewKeyedFeed(
			"GenerateJobs",
			s.cfgStore,
			s.metrics,
			s.logger,
			"sse.poll_queries.generate",
			imageJobPollBaseInterval(s.cfgStore),
			func(ctx context.Context, _ []string) (map[string]string, error) {
				rc, maxUpd, _, err := s.store.GetGenerateSSEEdges(ctx, activeStatusSlice, nil, true)
				if err != nil {
					return nil, err
				}
				return map[string]string{"all": fmt.Sprintf("%d:%s", rc, maxUpd)}, nil
			},
			func(ctx context.Context, _ string) (ssefeed.Event, error) {
				jobs, err := s.ReconcileActiveJobs(ctx)
				if err != nil {
					return ssefeed.Event{}, err
				}
				return ssefeed.Event{Event: "jobs", Data: jobs}, nil
			},
			ssefeed.WithBaseIntervalFn(func() time.Duration {
				return imageJobPollBaseInterval(s.cfgStore)
			}),
			ssefeed.WithPollContext(s.ssePollCtxFn),
		)
		if s.topology != nil {
			lf.SetTopology(s.topology)
		}
	}
	s.sseFeeds.Store(&sseFeedPair{jobFeed: jf, listFeed: lf})
	return jf, lf
}

// GetCachedPreviews returns currently cached partial-image frames for jobID.
func (s *Service) GetCachedPreviews(jobID string) []PreviewFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	slots := s.previews[jobID]
	if len(slots) == 0 {
		return nil
	}
	out := make([]PreviewFrame, 0, len(slots))
	for _, f := range slots {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UnitIndex != out[j].UnitIndex {
			return out[i].UnitIndex < out[j].UnitIndex
		}
		if out[i].CallIndex != out[j].CallIndex {
			return out[i].CallIndex < out[j].CallIndex
		}
		return out[i].Sequence < out[j].Sequence
	})
	return out
}

// SortGenerateJobs orders jobs by updated_at (falling back to created_at) descending.
func SortGenerateJobs(jobs []generation.GenerateJobStatus) {
	tsOf := func(j generation.GenerateJobStatus) string {
		if j.UpdatedAt != nil && *j.UpdatedAt != "" {
			return *j.UpdatedAt
		}
		if j.CreatedAt != nil {
			return *j.CreatedAt
		}
		return ""
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		ti, tj := tsOf(jobs[i]), tsOf(jobs[j])
		if ti != tj {
			return ti > tj
		}
		return jobs[i].JobID > jobs[j].JobID
	})
}

// SnapshotActiveJobs returns sorted active jobs currently cached in memory.
func (s *Service) SnapshotActiveJobs() []generation.GenerateJobStatus {
	s.mu.Lock()
	out := make([]generation.GenerateJobStatus, 0, len(s.jobs))
	for _, j := range s.jobs {
		if ijstore.ActiveStatuses[j.Status] {
			out = append(out, j)
		}
	}
	s.mu.Unlock()
	SortGenerateJobs(out)
	return out
}

// ReconcileActiveJobs merges authoritative active SQLite rows with fresher in-memory progress.
func (s *Service) ReconcileActiveJobs(ctx context.Context) ([]generation.GenerateJobStatus, error) {
	rows, err := s.store.ListGenerateJobs(ctx, activeStatusSlice, 500, 0, "", "")
	if err != nil {
		return nil, err
	}
	byID := make(map[string]generation.GenerateJobStatus, len(rows))
	for _, r := range rows {
		byID[r.JobID] = r.ToGenerateJobStatus()
	}

	s.mu.Lock()
	for jobID, mem := range s.jobs {
		if !ijstore.ActiveStatuses[mem.Status] {
			continue
		}
		stored, ok := byID[jobID]
		if !ok {
			continue
		}
		memUpd, stUpd := "", ""
		if mem.UpdatedAt != nil {
			memUpd = *mem.UpdatedAt
		}
		if stored.UpdatedAt != nil {
			stUpd = *stored.UpdatedAt
		}
		if memUpd >= stUpd {
			byID[jobID] = mem
		}
	}
	s.jobs = byID
	out := make([]generation.GenerateJobStatus, 0, len(byID))
	for _, j := range byID {
		if ijstore.ActiveStatuses[j.Status] {
			out = append(out, j)
		}
	}
	s.mu.Unlock()

	SortGenerateJobs(out)
	return out, nil
}

// ResolveGenerateJobView reads SQLite authoritatively and overlays fresher in-memory active progress.
func (s *Service) ResolveGenerateJobView(ctx context.Context, jobID string) (*generation.GenerateJobStatus, error) {
	row, err := s.store.GetGenerateJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		s.mu.Lock()
		mem, ok := s.jobs[jobID]
		s.mu.Unlock()
		if !ok {
			return nil, nil
		}
		cp := mem
		return &cp, nil
	}

	dbStatus := row.ToGenerateJobStatus()
	if !ijstore.ActiveStatuses[dbStatus.Status] {
		s.dropJobMemory(jobID)
		return &dbStatus, nil
	}

	s.mu.Lock()
	mem, ok := s.jobs[jobID]
	if ok && ijstore.ActiveStatuses[mem.Status] {
		memUpd, dbUpd := "", ""
		if mem.UpdatedAt != nil {
			memUpd = *mem.UpdatedAt
		}
		if dbStatus.UpdatedAt != nil {
			dbUpd = *dbStatus.UpdatedAt
		}
		if memUpd >= dbUpd {
			merged := dbStatus
			merged.Status = mem.Status
			merged.Stage = mem.Stage
			merged.Message = mem.Message
			merged.Operation = mem.Operation
			merged.UpdatedAt = mem.UpdatedAt
			s.mu.Unlock()
			return &merged, nil
		}
	}
	if ok {
		s.jobs[jobID] = dbStatus
	}
	s.mu.Unlock()
	return &dbStatus, nil
}

// ResolveGenerateJobViews batch-resolves authoritative job status views for jobIDs with active memory overlays.
func (s *Service) ResolveGenerateJobViews(ctx context.Context, jobIDs []string) (map[string]*generation.GenerateJobStatus, error) {
	out := make(map[string]*generation.GenerateJobStatus, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	rows, err := s.store.GetGenerateJobsByIDs(ctx, jobIDs)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range jobIDs {
		row := rows[id]
		if row == nil {
			if mem, ok := s.jobs[id]; ok {
				cp := mem
				out[id] = &cp
			}
			continue
		}
		dbStatus := row.ToGenerateJobStatus()
		if !ijstore.ActiveStatuses[dbStatus.Status] {
			delete(s.jobs, id)
			cp := dbStatus
			out[id] = &cp
			continue
		}
		if mem, ok := s.jobs[id]; ok && ijstore.ActiveStatuses[mem.Status] {
			memUpd, dbUpd := "", ""
			if mem.UpdatedAt != nil {
				memUpd = *mem.UpdatedAt
			}
			if dbStatus.UpdatedAt != nil {
				dbUpd = *dbStatus.UpdatedAt
			}
			if memUpd >= dbUpd {
				merged := dbStatus
				merged.Status = mem.Status
				merged.Stage = mem.Stage
				merged.Message = mem.Message
				merged.Operation = mem.Operation
				merged.UpdatedAt = mem.UpdatedAt
				out[id] = &merged
				continue
			}
		}
		cp := dbStatus
		out[id] = &cp
	}
	return out, nil
}
