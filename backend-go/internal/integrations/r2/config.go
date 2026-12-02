package r2

import (
	"context"
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
)

const (
	RemoteListingFallbackThreshold = 100_000
	RemoteHeadLookupThreshold      = 1_000
	SyncBatchSize                  = 500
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

// NormalizeKeyPrefix normalizes an R2 prefix to "" or "<trimmed>/".
func NormalizeKeyPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	rawParts := strings.Split(strings.Trim(trimmed, "/"), "/")
	var parts []string
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/") + "/"
}

func mapBoolSetting(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		return s == "1" || s == "true" || s == "yes" || s == "on"
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	default:
		return false
	}
}

func mapStrSetting(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// ResolveBackupSettings resolves and validates R2 backup settings and secrets.
func ResolveBackupSettings(
	ctx context.Context,
	cfg *config.Config,
	settings map[string]any,
	requireEnabled bool,
	resolveDNS bool,
	lookupIPs func(context.Context, string) ([]string, error),
) (EffectiveSettings, error) {
	enabled := mapBoolSetting(settings, "enabled")
	if requireEnabled && !enabled {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 backup is disabled."}
	}

	endpointURL, err := validators.NormalizeR2EndpointURL(mapStrSetting(settings, "endpoint_url"))
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	if endpointURL == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 endpoint URL is not configured."}
	}
	if err := validators.ValidateR2EndpointURL(ctx, endpointURL, resolveDNS, lookupIPs); err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}

	bucketName := mapStrSetting(settings, "bucket_name")
	if bucketName == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "R2 bucket name is not configured."}
	}
	region := mapStrSetting(settings, "region")
	if region == "" {
		region = "auto"
	}
	keyPrefix := NormalizeKeyPrefix(mapStrSetting(settings, "key_prefix"))

	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}

	accessKeyID, err := reg.ResolveSecretReference(
		mapStrSetting(settings, "access_key_id"),
		secrets.PurposeR2AccessKeyID,
		endpointURL,
		"R2 access key ID",
	)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	secretAccessKey, err := reg.ResolveSecretReference(
		mapStrSetting(settings, "secret_access_key"),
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
