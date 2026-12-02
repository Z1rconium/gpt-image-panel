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

// CheckpointFunc persists async provider checkpoint JSON state under the unit's claim fence.
type CheckpointFunc func(ctx context.Context, state map[string]any) error

// ShouldCancelRemoteFunc returns true only if the persisted unit status is cancelled.
type ShouldCancelRemoteFunc func(ctx context.Context) bool

// ChromaFunc performs solid-color backdrop chroma removal (returned image bytes and status).
type ChromaFunc func(imageBytes []byte, mode string) (outBytes []byte, status string, err error)

// PasteBackFunc composites an edited output image onto the original source using its mask.
type PasteBackFunc func(imageBytes []byte) (outBytes []byte, status string, metadata map[string]any, err error)

// GalleryEntry represents one persisted image metadata result returned by PersistGalleryFunc.
type GalleryEntry struct {
	ID       string         `json:"id"`
	ImageURL string         `json:"image_url"`
	Filename string         `json:"filename"`
	Width    *int           `json:"image_width,omitempty"`
	Height   *int           `json:"image_height,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// PersistGalleryParams carries one validated generated/edited image ready for gallery persistence.
type PersistGalleryParams struct {
	ImageBytes []byte
	ImageID    string
	Prompt     string
	Size       string
	Filename   string
	Metadata   map[string]any
}

// PersistGalleryFunc persists one image into the gallery store and returns its GalleryEntry.
type PersistGalleryFunc func(ctx context.Context, p PersistGalleryParams) (*GalleryEntry, error)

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

// ExecutionHooks carries optional callbacks/sinks attached to one upstream execution.
type ExecutionHooks struct {
	Progress           ProgressFunc
	Preview            PreviewFunc
	PersistGallery     PersistGalleryFunc
	Chroma             ChromaFunc
	PasteBack          PasteBackFunc
	StableImageID      func(imageIndex int) string
	StageTimer         *observability.JobStageTimer
	UsageSink          *observability.UsageSink
	AsyncRemote        map[string]any
	Checkpoint         CheckpointFunc
	ShouldCancelRemote ShouldCancelRemoteFunc
	Diagnostics        *diagnostics.UnitDiagnostics
}
