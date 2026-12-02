package imagejobs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// SummarizeUnitFailures produces the concise aggregate failure string matching Python job_queue.py.
func SummarizeUnitFailures(failures []*ijstore.UnitRecord, total int, operation string) string {
	msgOf := func(u *ijstore.UnitRecord) string {
		if u.Error != nil && *u.Error != "" {
			return *u.Error
		}
		if u.Message != nil && *u.Message != "" {
			return *u.Message
		}
		return "failed"
	}
	if total == 1 && len(failures) > 0 {
		return msgOf(failures[0])
	}
	var samples []string
	limit := min(3, len(failures))
	for i := 0; i < limit; i++ {
		u := failures[i]
		samples = append(samples, fmt.Sprintf("#%d: %s", u.UnitIndex+1, msgOf(u)))
	}
	if len(failures) > limit {
		samples = append(samples, fmt.Sprintf("... and %d more", len(failures)-limit))
	}
	suffix := "no image data"
	if len(samples) > 0 {
		suffix = strings.Join(samples, "; ")
	}
	noun := "image generation requests"
	if operation == "edit" {
		noun = "image edit requests"
	}
	return fmt.Sprintf("%d of %d %s failed: %s", len(failures), total, noun, suffix)
}

// AggregateImageJobDuration computes overall job duration from unit durations or timestamps.
func AggregateImageJobDuration(units []*ijstore.UnitRecord) *string {
	type durSample struct {
		sec float64
		str string
	}
	var durs []durSample
	var starts, ends []time.Time

	for _, u := range units {
		if u.Duration != nil {
			d := strings.TrimSpace(*u.Duration)
			if strings.HasSuffix(d, "s") {
				if sec, err := strconv.ParseFloat(d[:len(d)-1], 64); err == nil && sec >= 0 {
					durs = append(durs, durSample{sec: sec, str: d})
				}
			}
		}
		if u.StartedAt != nil && u.CompletedAt != nil {
			st, err1 := parseTimestamp(*u.StartedAt)
			en, err2 := parseTimestamp(*u.CompletedAt)
			if err1 == nil && err2 == nil {
				starts = append(starts, st)
				ends = append(ends, en)
			}
		}
	}
	if len(units) == 1 && len(durs) > 0 {
		s := durs[0].str
		return &s
	}
	if len(starts) > 0 && len(ends) > 0 {
		minStart, maxEnd := starts[0], ends[0]
		for _, s := range starts[1:] {
			if s.Before(minStart) {
				minStart = s
			}
		}
		for _, e := range ends[1:] {
			if e.After(maxEnd) {
				maxEnd = e
			}
		}
		if sec := maxEnd.Sub(minStart).Seconds(); sec >= 0 {
			s := fmt.Sprintf("%.2fs", sec)
			return &s
		}
	}
	if len(durs) > 0 {
		best := durs[0]
		for _, d := range durs[1:] {
			if d.sec > best.sec {
				best = d
			}
		}
		s := best.str
		return &s
	}
	return nil
}

func parseTimestamp(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999-07:00", raw)
}

// DeriveParentUpdate maps parent row and unit aggregate into the next JobRecord state.
func DeriveParentUpdate(parent *ijstore.JobRecord, agg *ijstore.UnitAggregate, operation string) *ijstore.JobRecord {
	total := agg.Total
	if total == 0 && parent.N != nil && *parent.N > 0 {
		total = *parent.N
	}
	if total == 0 {
		total = 1
	}
	unitStatuses := make(map[string]string, len(agg.Units))
	for _, u := range agg.Units {
		unitStatuses[strconv.Itoa(u.UnitIndex)] = u.Status
	}

	next := *parent
	compCnt := agg.Completed
	succCnt := agg.SuccessCount
	failCnt := agg.FailureCount
	next.CompletedCount = &compCnt
	next.SuccessCount = &succCnt
	next.FailureCount = &failCnt
	next.UnitStatuses = unitStatuses
	next.Usage = agg.Usage
	next.Cost = agg.Cost

	if agg.AllTerminal {
		completedAt := utils.BeijingNow(time.Now())
		// Preserve unit/image completion timestamp if present
		for _, u := range agg.Units {
			if u.Result != nil {
				if imgs, ok := u.Result["images"].([]any); ok && len(imgs) > 0 {
					if m, ok := imgs[0].(map[string]any); ok {
						if ca, ok := m["completed_at"].(string); ok && ca != "" {
							completedAt = ca
							break
						}
					}
				}
			}
		}
		next.Duration = AggregateImageJobDuration(agg.Units)
		next.CompletedAt = &completedAt
		next.Operation = &operation

		if len(agg.Images) > 0 {
			first := agg.Images[0]
			msg := "Image generation completed"
			if operation == "edit" {
				msg = "Image edit completed"
			}
			st := "success"
			stage := "completed"
			if len(agg.Failures) > 0 {
				st = "partial_failure"
				stage = "completed_with_failures"
				msg = fmt.Sprintf("Generated %d of %d requested images; %d failed", len(agg.Images), total, len(agg.Failures))
				errStr := SummarizeUnitFailures(agg.Failures, total, operation)
				next.Error = &errStr
			}
			next.Status = st
			next.Stage = &stage
			next.Message = &msg
			next.ImageID = &first.ImageID
			next.ImageURL = &first.ImageURL
			next.Images = agg.Images
			next.ImageWidth = first.ImageWidth
			next.ImageHeight = first.ImageHeight
			next.StageTimings = agg.StageTimings
			return &next
		}
		if agg.AllCancelled {
			cancelMsg := "Generation job cancelled"
			if operation == "edit" {
				cancelMsg = "Image edit job cancelled"
			}
			st := "cancelled"
			next.Status = st
			next.Stage = &st
			next.Message = &cancelMsg
			next.Error = &cancelMsg
			return &next
		}

		failures := agg.Failures
		if len(failures) == 0 {
			failures = agg.Units
		}
		allUpstreamErr := len(failures) > 0
		for _, u := range failures {
			if u.Status != "upstream_error" {
				allUpstreamErr = false
				break
			}
		}
		st := "error"
		if allUpstreamErr {
			st = "upstream_error"
		}
		stage := "generation_failed"
		if operation == "edit" {
			stage = "edit_failed"
		}
		errMsg := SummarizeUnitFailures(failures, total, operation)
		next.Status = st
		next.Stage = &stage
		next.Message = &errMsg
		next.Error = &errMsg
		next.StageTimings = agg.StageTimings
		return &next
	}

	if agg.RunningCount > 0 || agg.Completed > 0 {
		stage := "waiting_for_api"
		msg := fmt.Sprintf("Generating images (%d/%d completed)", agg.Completed, total)
		if operation == "edit" {
			msg = fmt.Sprintf("Editing images (%d/%d completed)", agg.Completed, total)
		}
		next.Status = "running"
		next.Stage = &stage
		next.Message = &msg
		next.Operation = &operation
		if next.StartedAt == nil {
			now := utils.UTCNow(time.Now().UTC())
			next.StartedAt = &now
		}
		next.Images = agg.Images
		if len(agg.Images) > 0 {
			first := agg.Images[0]
			next.ImageID = &first.ImageID
			next.ImageURL = &first.ImageURL
			next.ImageWidth = first.ImageWidth
			next.ImageHeight = first.ImageHeight
		}
		return &next
	}

	if agg.QueuedCount > 0 {
		stage := "queued"
		next.Status = "queued"
		next.Stage = &stage
		if next.Message == nil || *next.Message == "" {
			msg := "Queued image generation"
			next.Message = &msg
		}
		next.Operation = &operation
		return &next
	}
	return nil
}

// AggregateParentImageJob inspects unit state and settles or updates the parent job row.
func (s *Service) AggregateParentImageJob(ctx context.Context, parentJobID string, forcePublish bool) (*ijstore.JobRecord, error) {
	parent, err := s.store.GetGenerateJob(ctx, parentJobID)
	if err != nil || parent == nil {
		return nil, err
	}
	agg, err := s.store.AggregateImageJobUnits(ctx, parentJobID)
	if err != nil {
		return nil, err
	}
	for _, u := range agg.Units {
		if !ijstore.ActiveStatuses[u.Status] {
			s.ClearUnitPreviews(parentJobID, u.UnitIndex)
		}
	}
	operation := "generation"
	if parent.Operation != nil && *parent.Operation != "" {
		operation = *parent.Operation
	}

	if agg.AllTerminal {
		return s.SettleTerminal(ctx, parentJobID, TerminalOutcome{
			FinalizeDerive: func(cur *ijstore.JobRecord, unitAgg *ijstore.UnitAggregate) *ijstore.JobRecord {
				op := operation
				if cur.Operation != nil && *cur.Operation != "" {
					op = *cur.Operation
				}
				return DeriveParentUpdate(cur, unitAgg, op)
			},
			Sources: "delete",
		}, true, operation, false)
	}

	return s.StoreGenerateJob(ctx, parentJobID, func(cur *ijstore.JobRecord) *ijstore.JobRecord {
		op := operation
		if cur.Operation != nil && *cur.Operation != "" {
			op = *cur.Operation
		}
		return DeriveParentUpdate(cur, agg, op)
	}, forcePublish)
}
