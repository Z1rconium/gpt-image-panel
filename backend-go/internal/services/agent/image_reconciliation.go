package agent

import (
	"context"
	"fmt"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// settleAgentImageJobView applies the authoritative job-to-Agent outcome mapping.
// The boolean is false only while the job is still active and the Agent row must
// remain pending/reconcilable. Display diagnostics stay on the Agent row; model
// history later reduces them to neutral codes.
func settleAgentImageJobView(
	ctx context.Context,
	store *agentstore.Store,
	row agentstore.ImageRecord,
	view *generation.GenerateJobStatus,
	owner *string,
	secretVals []string,
) (*agentstore.ImageRecord, bool, error) {
	if view != nil && ijstore.ActiveStatuses[view.Status] {
		return nil, false, nil
	}

	status := "failed"
	var imageID *string
	var errMsg *string
	jobImageID := ""
	if view != nil {
		jobImageID = extractJobImageID(view)
	}
	switch {
	case view == nil:
		msg := "The image job is no longer available."
		errMsg = &msg
	case (view.Status == "success" || view.Status == "partial_failure") && jobImageID != "":
		status = "succeeded"
		imageID = &jobImageID
	case view.Status == "cancelled":
		status = "cancelled"
	default:
		rawErr := fmt.Sprintf("The image job ended with status %s.", view.Status)
		if view.Error != nil && *view.Error != "" {
			rawErr = *view.Error
		} else if view.Message != nil && *view.Message != "" {
			rawErr = *view.Message
		}
		msg := redaction.RedactSensitiveText(rawErr, secretVals...)
		errMsg = &msg
	}

	settled, err := store.SettleImage(ctx, row.ID, status, imageID, errMsg, owner)
	if err != nil {
		return nil, true, err
	}
	return settled, true, nil
}
