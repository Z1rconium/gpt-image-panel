package imagejobs

import (
	"context"
	"errors"
	"net/http"
	"os"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// TerminalOutcome specifies either finalize-from-units or atomic cancel plus source policy.
type TerminalOutcome struct {
	FinalizeDerive func(cur *ijstore.JobRecord, agg *ijstore.UnitAggregate) *ijstore.JobRecord
	CancelMessage  string
	IsCancel       bool
	Sources        string // "delete", "release_only", or "" (auto on cancel)
}

// CleanupParentEditSources unlinks staged temp files referenced by parentJobID units and releases its byte reservation.
func (s *Service) CleanupParentEditSources(ctx context.Context, parentJobID string) error {
	units, err := s.store.GetUnitsForParent(ctx, parentJobID)
	if err != nil {
		return err
	}
	paths := make(map[string]bool)
	for _, u := range units {
		for _, m := range u.EditSources {
			if tp, ok := m["temp_path"].(string); ok && tp != "" {
				paths[tp] = true
			}
		}
	}
	for p := range paths {
		_ = os.Remove(p)
	}
	_, err = s.store.ReleaseEditSourceReservation(ctx, parentJobID)
	return err
}

// SettleTerminal performs the invariant 4-step parent job settlement:
// 1. Critical DB terminal write (`FinalizeParentJobFromUnits` or `CancelGenerateJobWithCountsTx`)
// 2. Publish authoritative row + one-shot webhook delivery ONLY when transitioned
// 3. `TrimGenerateJobs(MaxGenerateJobs)`
// 4. For edit operations, delete temp files (if finalized / cancel saw running=0) or release reservation only (if cancel saw running>0)
func (s *Service) SettleTerminal(
	ctx context.Context,
	jobID string,
	outcome TerminalOutcome,
	dispatchWebhook bool,
	operation string,
	requireTransition bool,
) (*ijstore.JobRecord, error) {
	var row *ijstore.JobRecord
	var transitioned bool
	effectiveSources := outcome.Sources
	var err error

	if outcome.IsCancel {
		var runningCount int
		row, transitioned, runningCount, err = s.store.CancelGenerateJobWithCountsTx(ctx, jobID, outcome.CancelMessage)
		if err != nil {
			return nil, err
		}
		if effectiveSources == "" {
			if runningCount > 0 {
				effectiveSources = "release_only"
			} else {
				effectiveSources = "delete"
			}
		}
	} else {
		if outcome.Sources == "" {
			return nil, errors.New("sources policy is required for FinalizeFromUnitsOutcome")
		}
		row, transitioned, err = s.store.FinalizeParentJobFromUnits(ctx, jobID, outcome.FinalizeDerive)
		if err != nil {
			return nil, err
		}
	}

	if row == nil {
		if requireTransition {
			return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
		}
		return nil, nil
	}
	if requireTransition && !transitioned {
		return nil, &domainerr.DomainError{Status: http.StatusConflict, Detail: "Generation job already finished"}
	}

	s.PublishGenerateJobRow(ctx, row, dispatchWebhook && transitioned)
	_ = s.store.TrimGenerateJobs(ctx, MaxGenerateJobs)

	effectiveOp := operation
	if row.Operation != nil && *row.Operation != "" {
		effectiveOp = *row.Operation
	}
	if effectiveOp == "edit" {
		if effectiveSources == "release_only" {
			_, _ = s.store.ReleaseEditSourceReservation(ctx, jobID)
		} else {
			_ = s.CleanupParentEditSources(ctx, jobID)
		}
	}
	return row, nil
}
