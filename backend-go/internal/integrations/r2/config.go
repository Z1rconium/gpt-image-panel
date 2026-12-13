package r2

import (
	"context"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

const (
	RemoteListingFallbackThreshold = 100_000
	RemoteHeadLookupThreshold      = 1_000
	SyncBatchSize                  = 500
	// maxSyncErrorSamples bounds how many per-image failure messages are kept
	// for the final SyncError summary; the total is reported separately.
	maxSyncErrorSamples = 3
)

// ConfigurationError indicates missing or invalid R2 settings/secrets.
type ConfigurationError struct {
	Message string
}

func (e *ConfigurationError) Error() string { return e.Message }

// SyncError indicates an R2 sync finished with one or more failed objects.
type SyncError struct {
	Message string
	Result  SyncResult
}

func (e *SyncError) Error() string { return e.Message }

// EffectiveSettings holds resolved runtime credentials and bucket coordinates for R2.
type EffectiveSettings struct {
	Enabled         bool
	EndpointURL     string
	BucketName      string
	Region          string
	KeyPrefix       string
	AccessKeyID     string
	SecretAccessKey string
}

// SyncResult captures counters and byte totals produced by SyncGalleryToR2.
type SyncResult struct {
	TotalCount           int64 `json:"total_count"`
	ComparedCount        int64 `json:"compared_count"`
	UploadedCount        int64 `json:"uploaded_count"`
	PendingUploadCount   int64 `json:"pending_upload_count"`
	SkippedExistingCount int64 `json:"skipped_existing_count"`
	MissingLocalCount    int64 `json:"missing_local_count"`
	FailedCount          int64 `json:"failed_count"`
	BytesTotal           int64 `json:"bytes_total"`
	BytesUploaded        int64 `json:"bytes_uploaded"`
}

// ResolveBackupSettings resolves and validates R2 backup settings and secrets.
func ResolveBackupSettings(
	ctx context.Context,
	cfg *config.Config,
	settings settingsschema.R2BackupSettings,
	requireEnabled bool,
	resolveDNS bool,
	lookupIPs func(context.Context, string) ([]string, error),
) (EffectiveSettings, error) {
	enabled := settings.Enabled
	if requireEnabled && !enabled {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 backup is disabled."}
	}

	endpointURL, err := validators.NormalizeR2EndpointURL(strings.TrimSpace(settings.EndpointURL))
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	if endpointURL == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 endpoint URL is not configured."}
	}
	if err := validators.ValidateR2EndpointURL(ctx, endpointURL, resolveDNS, lookupIPs); err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}

	bucketName := strings.TrimSpace(settings.BucketName)
	if bucketName == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 bucket name is not configured."}
	}
	region := strings.TrimSpace(settings.Region)
	if region == "" {
		region = "auto"
	}
	keyPrefix := settingsschema.NormalizeR2KeyPrefix(settings.KeyPrefix)

	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}

	accessKeyID, err := reg.ResolveSecretReference(
		strings.TrimSpace(settings.AccessKeyID),
		secrets.PurposeR2AccessKeyID,
		endpointURL,
		"R2 access key ID",
	)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	secretAccessKey, err := reg.ResolveSecretReference(
		strings.TrimSpace(settings.SecretAccessKey),
		secrets.PurposeR2SecretKey,
		endpointURL,
		"R2 secret access key",
	)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	if accessKeyID == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 access key ID is not configured."}
	}
	if secretAccessKey == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 secret access key is not configured."}
	}

	return EffectiveSettings{
		Enabled:         enabled,
		EndpointURL:     endpointURL,
		BucketName:      bucketName,
		Region:          region,
		KeyPrefix:       keyPrefix,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
	}, nil
}

// NormalizeConcurrency clamps R2 sync concurrency to [1, 32].
func NormalizeConcurrency(v int) int {
	if v <= 0 {
		v = 4
	}
	if v > 32 {
		v = 32
	}
	return v
}
