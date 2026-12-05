package upstream

import (
	"context"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

// ProviderEditInlineMaxBytes caps inline base64 data URLs sent to JSON-body edit providers (24 MiB).
const ProviderEditInlineMaxBytes = 24 * 1024 * 1024

// ProgressFunc reports unit execution stage transitions to the caller.
type ProgressFunc func(stage, message string)

// PreviewFunc receives streamed partial image frames (0-based partial index, mime type, raw bytes, optional call index).
type PreviewFunc func(partialIndex int, mimeType string, imageBytes []byte, callIndex int)

// PreviewB64Func receives canonical un-decoded base64 partial image frames (avoids decode + re-encode).
type PreviewB64Func func(partialIndex int, mimeType string, b64Payload string, callIndex int)

// CheckpointFunc persists async provider checkpoint JSON state under the unit's claim fence.
type CheckpointFunc func(ctx context.Context, state map[string]any) error

// ShouldCancelRemoteFunc returns true only if the persisted unit status is cancelled.
type ShouldCancelRemoteFunc func(ctx context.Context) bool

// RawImageArtifact holds one validated raw image decoded or downloaded from upstream
// before local post-processing (chroma/paste-back) or gallery persistence.
type RawImageArtifact struct {
	Bytes              []byte
	DetectedFormat     string
	FormatExtension    string
	Width              int
	Height             int
	RevisedPrompt      string
	ReportedSize       string
	ReportedQuality    string
	SentPrompt         string
	APIPath            string
	UpstreamDurationMs int
	Metadata           map[string]any
}

// ImageEditSource describes an image, mask, or markup temp file uploaded for an edit operation.
type ImageEditSource struct {
	TempPath    string
	Filename    string
	ContentType string
	ByteSize    int64
	Width       int
	Height      int
}

// EditUpload describes one validated file part for custom provider edit submission.
type EditUpload struct {
	TempPath    string
	Filename    string
	ContentType string
	ByteSize    int64
}

// EditUploads bundles multipart and inline-JSON representations of edit files.
type EditUploads struct {
	Parts           []EditUpload
	MaskPart        *EditUpload
	MarkupPart      *EditUpload
	InlineVariables map[string]any
}

// ExecutionHooks carries optional transport and diagnostics sinks attached to one upstream execution.
type ExecutionHooks struct {
	Progress           ProgressFunc
	Preview            PreviewFunc
	PreviewB64         PreviewB64Func
	StageTimer         *observability.JobStageTimer
	UsageSink          *observability.UsageSink
	AsyncRemote        map[string]any
	Checkpoint         CheckpointFunc
	ShouldCancelRemote ShouldCancelRemoteFunc
	Diagnostics        *diagnostics.UnitDiagnostics
}
