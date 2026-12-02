package galleryjobs

import (
	"time"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
)

const (
	KindExport          = "export"
	KindExportDirect    = "export_direct"
	KindSync            = "sync"
	KindImport          = "import"
	KindNodeImageUpload = "nodeimage_upload"
	KindAIAnalyze       = "ai_analyze"
	KindSelectionToken  = "batch_selection"

	MaxActiveExportJobs          = 5
	MaxActiveSyncJobs            = 1
	MaxActiveImportJobs          = 1
	MaxActiveNodeImageUploadJobs = 1

	ExportJobTTLSeconds          = 1800
	SyncJobTTLSeconds            = 1800
	ImportJobTTLSeconds          = 1800
	NodeImageUploadJobTTLSeconds = 1800
	AIAnalyzeJobTTLSeconds       = 1800
	SelectionTokenTTLSeconds     = 15 * 60

	GalleryJobLeaseSeconds       = 300
	DirectExportSlotLeaseSeconds = 6 * 3600

	DispatchInterval            = 500 * time.Millisecond
	DispatchMaxIdleBackoff      = 5 * time.Second
	ProgressMinInterval         = 500 * time.Millisecond
	ProgressMinItems            = 50
	SSEIdleCheckInterval        = 1 * time.Second
	TrackedExportStreamingBytes = 64 * 1024 * 1024
	NodeImageBatchMax           = 200
)

// JobKindDescriptor captures per-kind metadata matching backend/app/services/gallery_job_kinds.py.
type JobKindDescriptor struct {
	Kind             string
	EventName        string
	TerminalStatuses map[string]bool
	NotFoundDetail   string
	RunningLimit     int
	CountedKinds     []string
	TTLSeconds       int
}

// IsTerminal reports whether status is terminal for this job kind.
func (d JobKindDescriptor) IsTerminal(status string) bool {
	return d.TerminalStatuses[status]
}

// JobKinds is the authoritative registry of background gallery job kinds.
var JobKinds = map[string]JobKindDescriptor{
	KindExport: {
		Kind:             KindExport,
		EventName:        "export",
		TerminalStatuses: map[string]bool{"success": true, "error": true},
		NotFoundDetail:   "Gallery export job not found",
		RunningLimit:     MaxActiveExportJobs,
		CountedKinds:     []string{KindExport, KindExportDirect},
		TTLSeconds:       ExportJobTTLSeconds,
	},
	KindExportDirect: {
		Kind:             KindExportDirect,
		EventName:        "export",
		TerminalStatuses: map[string]bool{"success": true, "error": true},
		NotFoundDetail:   "Direct gallery export job not found",
		RunningLimit:     MaxActiveExportJobs,
		CountedKinds:     []string{KindExport, KindExportDirect},
		TTLSeconds:       ExportJobTTLSeconds,
	},
	KindSync: {
		Kind:             KindSync,
		EventName:        "sync",
		TerminalStatuses: map[string]bool{"success": true, "error": true},
		NotFoundDetail:   "Gallery sync job not found",
		RunningLimit:     MaxActiveSyncJobs,
		CountedKinds:     []string{KindSync},
		TTLSeconds:       SyncJobTTLSeconds,
	},
	KindImport: {
		Kind:             KindImport,
		EventName:        "import",
		TerminalStatuses: map[string]bool{"success": true, "error": true},
		NotFoundDetail:   "Gallery import job not found",
		RunningLimit:     MaxActiveImportJobs,
		CountedKinds:     []string{KindImport},
		TTLSeconds:       ImportJobTTLSeconds,
	},
	KindNodeImageUpload: {
		Kind:             KindNodeImageUpload,
		EventName:        "nodeimage_upload",
		TerminalStatuses: map[string]bool{"success": true, "partial_failure": true, "cancelled": true, "error": true},
		NotFoundDetail:   "NodeImage upload job not found",
		RunningLimit:     MaxActiveNodeImageUploadJobs,
		CountedKinds:     []string{KindNodeImageUpload},
		TTLSeconds:       NodeImageUploadJobTTLSeconds,
	},
	KindAIAnalyze: {
		Kind:             KindAIAnalyze,
		EventName:        "analysis",
		TerminalStatuses: map[string]bool{"success": true, "error": true},
		NotFoundDetail:   "Gallery AI analysis job not found",
		RunningLimit:     1,
		CountedKinds:     []string{KindAIAnalyze},
		TTLSeconds:       AIAnalyzeJobTTLSeconds,
	},
}

func domainNotFound(detail string) error {
	return coreerrors.New(404, detail)
}

func domainConflict(detail string) error {
	return coreerrors.New(409, detail)
}

func domainRateLimited(detail string) error {
	return coreerrors.New(429, detail)
}

func domainBadRequest(detail string) error {
	return coreerrors.New(400, detail)
}

func domainUnprocessable(detail string) error {
	return coreerrors.New(422, detail)
}
