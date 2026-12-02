package config

import (
	"fmt"
	"strconv"
	"strings"
)

// OverallConfigRow mirrors one row from the overall_config_values SQLite table.
type OverallConfigRow struct {
	Name              string
	EnvValue          string
	OverrideValue     *string
	IsEnvSet          bool
	UpdatedAt         string
	OverrideUpdatedAt *string
}

// EffectiveOverallValue resolves the effective string value and source ("override", "env", or "default")
// matching backend/app/core/overall_config.py:effective_value.
func EffectiveOverallValue(spec OverallConfigSpec, row *OverallConfigRow, getenv func(string) string) (string, string) {
	if !spec.StartupOnly && row != nil && row.OverrideValue != nil {
		return *row.OverrideValue, "override"
	}
	if row != nil && row.IsEnvSet {
		if spec.Secret {
			if getenv != nil {
				return getenv(spec.Name), "env"
			}
			return "", "env"
		}
		return row.EnvValue, "env"
	}
	return spec.Default, "default"
}

// ApplyOverallConfigRows applies overall_config_values rows onto a cloned Config snapshot,
// mirroring backend/app/core/overall_config.py:apply_rows_to_config.
func ApplyOverallConfigRows(
	base *Config,
	rows map[string]OverallConfigRow,
	includeRestartRequired bool,
	overridesOnly bool,
	getenv func(string) string,
) *Config {
	if base == nil {
		return nil
	}
	cp := base.Clone()
	derivedSet := make(map[string]bool, len(DerivedConfigNames))
	for _, name := range DerivedConfigNames {
		derivedSet[name] = true
	}
	startupPaths := make(map[string]bool, len(StartupRuntimePathConfigNames))
	for _, name := range StartupRuntimePathConfigNames {
		startupPaths[name] = true
	}
	explicit := make(map[string]bool)

	for _, spec := range OverallConfigRegistry {
		if spec.BuildOnly || startupPaths[spec.Name] || spec.ExposedInSettings {
			continue
		}
		if spec.RestartRequired && !includeRestartRequired {
			continue
		}
		row, hasRow := rows[spec.Name]
		if !hasRow {
			continue
		}
		if overridesOnly && row.OverrideValue == nil {
			continue
		}
		rowCopy := row
		rowPtr := &rowCopy
		rawVal, source := EffectiveOverallValue(spec, rowPtr, getenv)
		if source == "default" && derivedSet[spec.Name] {
			continue
		}
		normalized, err := CoerceValue(spec, rawVal)
		if err != nil {
			continue
		}
		applyTypedConfigField(cp, spec, normalized)
		if source == "env" || source == "override" {
			explicit[spec.Name] = true
		}
	}

	cp.RecomputeDerived(explicit)
	return cp
}

func applyTypedConfigField(c *Config, spec OverallConfigSpec, normalized string) {
	switch spec.Type {
	case ConfigTypeBool:
		b, err := ParseBool(normalized)
		if err != nil {
			return
		}
		switch spec.Name {
		case "ENABLE_VERSION_CHECK":
			c.EnableVersionCheck = b
		case "ENABLE_METRICS":
			c.EnableMetrics = b
		case "ENABLE_NGINX_ACCEL_REDIRECT":
			c.EnableNginxAccelRedirect = b
		case "ALLOW_UNAUTHENTICATED":
			c.AllowUnauthenticated = b
		case "ACCESS_COOKIE_SECURE":
			c.AccessCookieSecure = b
		case "TRUST_PROXY_HEADERS":
			c.TrustProxyHeaders = b
		case "CSRF_ORIGIN_CHECK_ENABLED":
			c.CSRFOriginCheckEnabled = b
		case "ALLOW_PLAINTEXT_SECRETS":
			c.AllowPlaintextSecrets = b
		case "ALLOW_LEGACY_ENV_REFS":
			c.AllowLegacyEnvRefs = b
		case "MASK_PASTE_BACK_DEFAULT":
			c.MaskPasteBackDefault = b
		}
	case ConfigTypeInt:
		v, err := strconv.Atoi(normalized)
		if err != nil {
			return
		}
		switch spec.Name {
		case "GRANIAN_WORKERS":
			c.GranianWorkers = v
		case "ACCESS_MAX_FAILURES":
			c.AccessMaxFailures = v
		case "ACCESS_LOCKOUT_SECONDS":
			c.AccessLockoutSeconds = v
		case "ACCESS_GLOBAL_MAX_ATTEMPTS_PER_MINUTE":
			c.AccessGlobalMaxAttemptsPerMin = v
		case "MAX_FILE_SIZE_MB":
			c.MaxFileSizeMB = v
		case "MAX_ACTIVE_GENERATE_JOBS":
			c.MaxActiveGenerateJobs = v
		case "MAX_QUEUED_GENERATE_JOBS":
			c.MaxQueuedGenerateJobs = v
		}
	default:
		switch spec.Name {
		case "APP_VERSION":
			c.AppVersion = normalized
		case "GITHUB_REPO":
			c.GitHubRepo = normalized
		case "PUBLIC_IMAGE_BASE_URL":
			c.PublicImageBaseURL = strings.TrimRight(normalized, "/")
		case "PUBLIC_THUMBNAIL_BASE_URL":
			c.PublicThumbnailBaseURL = strings.TrimRight(normalized, "/")
		case "ACCESS_KEY":
			c.AccessKey = normalized
		case "ACCESS_KEY_COOKIE_NAME":
			c.AccessKeyCookieName = normalized
		case "IP_ALLOWLIST":
			c.IPAllowlist = normalized
		case "TRUSTED_PROXY_IPS":
			c.TrustedProxyIPs = normalized
		case "PUBLIC_ORIGIN":
			c.PublicOrigin = normalized
		case "ALLOWED_HOSTS":
			c.AllowedHosts = normalized
		case "WEBHOOK_SIGNING_SECRET":
			c.WebhookSigningSecret = normalized
		}
	}
}

// NormalizeSecretOverride validates an override value against spec, rejecting startup-only or non-empty secret overrides.
func NormalizeSecretOverride(spec OverallConfigSpec, value string) (string, error) {
	if spec.StartupOnly {
		return "", fmt.Errorf("%s can only be configured at process startup", spec.Name)
	}
	normalized, err := CoerceValue(spec, value)
	if err != nil {
		return "", err
	}
	if !spec.Secret || normalized == "" {
		return normalized, nil
	}
	return "", fmt.Errorf("%s can only be configured at process startup", spec.Name)
}

// ValidateEffectiveSecurity validates security invariants across projected overall_config rows.
func ValidateEffectiveSecurity(rows map[string]OverallConfigRow, getenv func(string) string) error {
	getVal := func(name string) (string, error) {
		spec, ok := OverallConfigByName[name]
		if !ok {
			return "", fmt.Errorf("unknown config %s", name)
		}
		var rowPtr *OverallConfigRow
		if r, exists := rows[name]; exists {
			rc := r
			rowPtr = &rc
		}
		raw, _ := EffectiveOverallValue(spec, rowPtr, getenv)
		return CoerceValue(spec, raw)
	}
	getBool := func(name string) (bool, error) {
		v, err := getVal(name)
		if err != nil {
			return false, err
		}
		return ParseBool(v)
	}

	trustProxy, err := getBool("TRUST_PROXY_HEADERS")
	if err != nil {
		return err
	}
	trustedProxyIPs, err := getVal("TRUSTED_PROXY_IPS")
	if err != nil {
		return err
	}
	if trustProxy && len(splitRegistryList(trustedProxyIPs)) == 0 {
		return fmt.Errorf("TRUST_PROXY_HEADERS=true requires TRUSTED_PROXY_IPS")
	}
	allowUnauth, err := getBool("ALLOW_UNAUTHENTICATED")
	if err != nil {
		return err
	}
	accessKey, err := getVal("ACCESS_KEY")
	if err != nil {
		return err
	}
	if !allowUnauth && accessKey == "" {
		return fmt.Errorf("ACCESS_KEY is required when ALLOW_UNAUTHENTICATED=false")
	}
	cookieName, err := getVal("ACCESS_KEY_COOKIE_NAME")
	if err != nil {
		return err
	}
	cookieSecure, err := getBool("ACCESS_COOKIE_SECURE")
	if err != nil {
		return err
	}
	if strings.HasPrefix(cookieName, "__Host-") && !cookieSecure {
		return fmt.Errorf("ACCESS_COOKIE_SECURE=true is required when ACCESS_KEY_COOKIE_NAME starts with __Host-")
	}
	return nil
}
