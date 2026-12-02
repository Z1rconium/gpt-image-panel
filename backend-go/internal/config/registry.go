package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// OverallConfigType mirrors overall_config.OverallConfigType.
type OverallConfigType string

const (
	ConfigTypeString OverallConfigType = "string"
	ConfigTypeSecret OverallConfigType = "secret"
	ConfigTypeBool   OverallConfigType = "bool"
	ConfigTypeInt    OverallConfigType = "int"
)

// OverallConfigSpec describes one entry in OVERALL_CONFIG_REGISTRY.
type OverallConfigSpec struct {
	Name                   string
	Type                   OverallConfigType
	Default                string
	Group                  string
	Description            string
	Secret                 bool
	ExposedInSettings      bool
	ExposedInOverallConfig bool
	HotReload              bool
	RestartRequired        bool
	BuildOnly              bool
	MinValue               *int
	Validator              string
	StartupOnly            bool
}

func intPtr(v int) *int {
	return &v
}

// DerivedConfigNames matches settings.DERIVED_CONFIG_NAMES.
var DerivedConfigNames = []string{
	"AI_ASSISTANT_MAX_CONCURRENCY",
	"DB_EXECUTOR_WORKERS",
	"IMAGE_JOB_UNIT_LEASE_RENEW_SECONDS",
	"IMPORT_ARCHIVE_MAX_MB",
	"IMPORT_TEMP_RESERVATION_MAX_MB",
	"MAX_PENDING_EDIT_SOURCE_MB",
	"MAX_UPSTREAM_IMAGE_BYTES_PER_TASK_MB",
	"UPSTREAM_MEMORY_BUDGET_MB",
}

// StartupRuntimePathConfigNames matches overall_config.STARTUP_RUNTIME_PATH_CONFIG_NAMES.
var StartupRuntimePathConfigNames = []string{
	"DATABASE_FILE",
	"DATA_DIR",
	"IMAGES_DIR",
	"THUMBNAILS_DIR",
}

// OverallConfigRegistry is the read-only mirror of overall_config.OVERALL_CONFIG_REGISTRY.
var OverallConfigRegistry = []OverallConfigSpec{
	{Name: "DEFAULT_API_URL", Type: ConfigTypeString, Default: "", Group: "Upstream API", Description: "Default API base URL.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "DEFAULT_API_KEY", Type: ConfigTypeSecret, Default: "", Group: "Upstream API", Description: "Default API key.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "DEFAULT_API_PATH", Type: ConfigTypeString, Default: "/v1/images/generations", Group: "Upstream API", Description: "Default upstream route.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "DEFAULT_RESPONSES_MODEL", Type: ConfigTypeString, Default: "gpt-5.4", Group: "Upstream API", Description: "Fallback Responses API model.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "DEFAULT_UPSTREAM_SOCKS5_PROXY", Type: ConfigTypeSecret, Default: "", Group: "Upstream API", Description: "Global SOCKS5 proxy.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "APP_VERSION", Type: ConfigTypeString, Default: "", Group: "App / Version", Description: "Version override shown by /api/version.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "GITHUB_REPO", Type: ConfigTypeString, Default: "Z1rconium/gpt-image-linux", Group: "App / Version", Description: "GitHub owner/repo used for update checks.", ExposedInOverallConfig: true, HotReload: true, Validator: "github_repo"},
	{Name: "ENABLE_VERSION_CHECK", Type: ConfigTypeBool, Default: "true", Group: "App / Version", Description: "Enable latest version checks.", ExposedInOverallConfig: true, HotReload: true},
	{Name: "ENABLE_METRICS", Type: ConfigTypeBool, Default: "false", Group: "Observability", Description: "Enable /api/metrics.", ExposedInOverallConfig: true, HotReload: true},
	{Name: "ENABLE_NGINX_ACCEL_REDIRECT", Type: ConfigTypeBool, Default: "false", Group: "Observability", Description: "Return X-Accel-Redirect for authorized image files when an nginx internal alias is in front.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "PUBLIC_IMAGE_BASE_URL", Type: ConfigTypeString, Default: "", Group: "Observability", Description: "Optional public/CDN base URL for gallery image bytes.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "PUBLIC_THUMBNAIL_BASE_URL", Type: ConfigTypeString, Default: "", Group: "Observability", Description: "Optional public/CDN base URL for generated gallery thumbnail bytes.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "GRANIAN_WORKERS", Type: ConfigTypeInt, Default: "1", Group: "Granian Runtime", Description: "Granian worker process count; each worker claims at most ceil(MAX_ACTIVE_GENERATE_JOBS / GRANIAN_WORKERS) image units. Set equal to the actual process count.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true, MinValue: intPtr(1)},
	{Name: "PROMPT_OPTIMIZER_ENABLED", Type: ConfigTypeBool, Default: "false", Group: "Prompt Optimizer", Description: "Enable prompt optimizer.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "PROMPT_OPTIMIZER_API_URL", Type: ConfigTypeString, Default: "", Group: "Prompt Optimizer", Description: "Optimizer endpoint URL.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "PROMPT_OPTIMIZER_API_KEY", Type: ConfigTypeSecret, Default: "", Group: "Prompt Optimizer", Description: "Optimizer API key.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "PROMPT_OPTIMIZER_MODEL", Type: ConfigTypeString, Default: "gpt-4o-mini", Group: "Prompt Optimizer", Description: "Optimizer model.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "PROMPT_OPTIMIZER_TIMEOUT_SECONDS", Type: ConfigTypeInt, Default: "60", Group: "Prompt Optimizer", Description: "Optimizer timeout.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true, MinValue: intPtr(1)},
	{Name: "AI_ASSISTANT_ENABLED", Type: ConfigTypeBool, Default: "true", Group: "AI Assistant", Description: "Enable AI Assistant tools.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "AI_ASSISTANT_VISION_MODEL", Type: ConfigTypeString, Default: "gpt-4o-mini", Group: "AI Assistant", Description: "Assistant vision model.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_BACKUP_ENABLED", Type: ConfigTypeBool, Default: "false", Group: "R2 Backup", Description: "Enable R2 backup.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_ENDPOINT_URL", Type: ConfigTypeString, Default: "", Group: "R2 Backup", Description: "R2 endpoint URL.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_BUCKET_NAME", Type: ConfigTypeString, Default: "", Group: "R2 Backup", Description: "R2 bucket name.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_REGION", Type: ConfigTypeString, Default: "auto", Group: "R2 Backup", Description: "R2 region.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_KEY_PREFIX", Type: ConfigTypeString, Default: "gallery/", Group: "R2 Backup", Description: "R2 key prefix.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_ACCESS_KEY_ID", Type: ConfigTypeSecret, Default: "", Group: "R2 Backup", Description: "R2 access key ID.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_SECRET_ACCESS_KEY", Type: ConfigTypeSecret, Default: "", Group: "R2 Backup", Description: "R2 secret access key.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "R2_SYNC_INTERVAL_HOURS", Type: ConfigTypeInt, Default: "0", Group: "R2 Backup", Description: "Scheduled R2 sync interval in hours; 0 disables automatic sync.", ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true, MinValue: intPtr(0)},
	{Name: "NODEIMAGE_API_KEY", Type: ConfigTypeSecret, Default: "", Group: "NodeImage", Description: "NodeImage API key.", Secret: true, ExposedInSettings: true, ExposedInOverallConfig: true, HotReload: true},
	{Name: "ACCESS_KEY", Type: ConfigTypeSecret, Default: "", Group: "Access / Security", Description: "Access gate key.", Secret: true, ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, StartupOnly: true},
	{Name: "ALLOW_UNAUTHENTICATED", Type: ConfigTypeBool, Default: "false", Group: "Access / Security", Description: "Allow startup without access key; logs a warning because non-health APIs are unauthenticated.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true},
	{Name: "ACCESS_KEY_COOKIE_NAME", Type: ConfigTypeString, Default: "__Host-gpt_image_access", Group: "Access / Security", Description: "Access cookie name.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true},
	{Name: "ACCESS_COOKIE_SECURE", Type: ConfigTypeBool, Default: "true", Group: "Access / Security", Description: "Set Secure on access cookie.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true},
	{Name: "ACCESS_MAX_FAILURES", Type: ConfigTypeInt, Default: "5", Group: "Access / Security", Description: "Failed access attempts before lockout.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, MinValue: intPtr(1)},
	{Name: "ACCESS_LOCKOUT_SECONDS", Type: ConfigTypeInt, Default: "300", Group: "Access / Security", Description: "Access lockout duration.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, MinValue: intPtr(1)},
	{Name: "ACCESS_GLOBAL_MAX_ATTEMPTS_PER_MINUTE", Type: ConfigTypeInt, Default: "120", Group: "Access / Security", Description: "Process-wide ceiling on /api/access attempts per rolling minute; 0 disables.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, MinValue: intPtr(0)},
	{Name: "IP_ALLOWLIST", Type: ConfigTypeString, Default: "", Group: "Access / Security", Description: "Client IP/CIDR allowlist.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, Validator: "ip_list", StartupOnly: true},
	{Name: "TRUST_PROXY_HEADERS", Type: ConfigTypeBool, Default: "false", Group: "Access / Security", Description: "Trust reverse-proxy headers.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true},
	{Name: "TRUSTED_PROXY_IPS", Type: ConfigTypeString, Default: "", Group: "Access / Security", Description: "Trusted reverse proxy IP/CIDR list.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, Validator: "ip_list", StartupOnly: true},
	{Name: "PUBLIC_ORIGIN", Type: ConfigTypeString, Default: "", Group: "Access / Security", Description: "Canonical browser origin.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, Validator: "origin", StartupOnly: true},
	{Name: "ALLOWED_HOSTS", Type: ConfigTypeString, Default: "", Group: "Access / Security", Description: "Host / X-Forwarded-Host allowlist.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, Validator: "host_or_origin_list", StartupOnly: true},
	{Name: "CSRF_ORIGIN_CHECK_ENABLED", Type: ConfigTypeBool, Default: "true", Group: "Access / Security", Description: "Reject unsafe requests without valid Origin, Referer, or same-origin fetch metadata.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true},
	{Name: "ALLOW_PLAINTEXT_SECRETS", Type: ConfigTypeBool, Default: "false", Group: "Secret Persistence", Description: "Deprecated; web-managed literal secrets are disabled.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, StartupOnly: true},
	{Name: "ALLOW_LEGACY_ENV_REFS", Type: ConfigTypeBool, Default: "false", Group: "Secret Persistence", Description: "Deprecated compatibility switch: allow ${ENV_VAR} references that are not declared in SECRET_REGISTRY_JSON.", ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, StartupOnly: true},
	{Name: "WEBHOOK_SIGNING_SECRET", Type: ConfigTypeSecret, Default: "", Group: "Webhooks", Description: "Webhook signing secret.", Secret: true, ExposedInOverallConfig: false, HotReload: true, RestartRequired: true, StartupOnly: true},
	{Name: "MAX_FILE_SIZE_MB", Type: ConfigTypeInt, Default: "50", Group: "Limits", Description: "Max uploaded/downloaded image size.", ExposedInOverallConfig: true, HotReload: true, MinValue: intPtr(1)},
	{Name: "MASK_PASTE_BACK_DEFAULT", Type: ConfigTypeBool, Default: "true", Group: "Image Editing", Description: "Paste masked edit results onto the primary image by default.", ExposedInOverallConfig: true, HotReload: true},
	{Name: "MAX_ACTIVE_GENERATE_JOBS", Type: ConfigTypeInt, Default: "2", Group: "Job Queue / SSE", Description: "Concurrent generation/edit jobs.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true, MinValue: intPtr(1)},
	{Name: "MAX_QUEUED_GENERATE_JOBS", Type: ConfigTypeInt, Default: "20", Group: "Job Queue / SSE", Description: "Additional queued jobs before 429.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true, MinValue: intPtr(0)},
	{Name: "IMAGES_DIR", Type: ConfigTypeString, Default: "./images", Group: "Runtime Paths", Description: "Generated image directory.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "THUMBNAILS_DIR", Type: ConfigTypeString, Default: "./images/thumbs", Group: "Runtime Paths", Description: "Thumbnail directory.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "DATA_DIR", Type: ConfigTypeString, Default: "./data", Group: "Runtime Paths", Description: "Runtime data directory.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "DATABASE_FILE", Type: ConfigTypeString, Default: "./data/app.sqlite3", Group: "Runtime Paths", Description: "SQLite database path.", ExposedInOverallConfig: true, HotReload: true, RestartRequired: true},
	{Name: "PYTHON_BASE_IMAGE", Type: ConfigTypeString, Default: "python:3.11-slim", Group: "Docker Build", Description: "Python base image for Docker builds.", ExposedInOverallConfig: true, HotReload: true, BuildOnly: true},
	{Name: "NODE_BASE_IMAGE", Type: ConfigTypeString, Default: "node:24-alpine", Group: "Docker Build", Description: "Node base image for Docker builds.", ExposedInOverallConfig: true, HotReload: true, BuildOnly: true},
}

// OverallConfigByName indexes OverallConfigRegistry by variable name.
var OverallConfigByName = func() map[string]OverallConfigSpec {
	out := make(map[string]OverallConfigSpec, len(OverallConfigRegistry))
	for _, spec := range OverallConfigRegistry {
		out[spec.Name] = spec
	}
	return out
}()

// ParseBool parses overall_config boolean strings.
func ParseBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("must be a boolean: true/false, 1/0, yes/no, on/off")
	}
}

// CoerceValue normalizes and validates a raw string value against spec.
func CoerceValue(spec OverallConfigSpec, value string) (string, error) {
	raw := strings.TrimSpace(value)
	var normalized string
	switch spec.Type {
	case ConfigTypeString, ConfigTypeSecret:
		normalized = raw
	case ConfigTypeBool:
		b, err := ParseBool(raw)
		if err != nil {
			return "", err
		}
		if b {
			normalized = "true"
		} else {
			normalized = "false"
		}
	case ConfigTypeInt:
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return "", fmt.Errorf("must be an integer")
		}
		if spec.MinValue != nil && parsed < *spec.MinValue {
			return "", fmt.Errorf("must be >= %d", *spec.MinValue)
		}
		normalized = strconv.Itoa(parsed)
	default:
		return "", fmt.Errorf("unsupported config type")
	}

	if err := ValidateNamedValue(spec, normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

var registryGithubRepoRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)

// ValidateNamedValue applies spec.Validator rules matching overall_config.validate_named_value.
func ValidateNamedValue(spec OverallConfigSpec, value string) error {
	switch spec.Validator {
	case "github_repo":
		if value != "" && !registryGithubRepoRe.MatchString(value) {
			return fmt.Errorf("must be formatted as owner/repo")
		}
	case "ip_list":
		return validateIPList(value)
	case "host_or_origin_list":
		return validateHostOrOriginList(value)
	case "origin":
		if value != "" {
			u, err := url.Parse(value)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return fmt.Errorf("must be an http(s) origin")
			}
			if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("must not include path, query, or fragment")
			}
		}
	}
	return nil
}

func splitRegistryList(value string) []string {
	replaced := strings.NewReplacer(";", ",", "\n", ",", "\r", ",").Replace(value)
	var out []string
	for _, part := range strings.Split(replaced, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func validateIPList(value string) error {
	for _, entry := range splitRegistryList(value) {
		if strings.Contains(entry, "/") {
			if _, err := netip.ParsePrefix(entry); err != nil {
				return fmt.Errorf("invalid IP/CIDR entry: %s", entry)
			}
		} else if _, err := netip.ParseAddr(entry); err != nil {
			return fmt.Errorf("invalid IP/CIDR entry: %s", entry)
		}
	}
	return nil
}

func validateHostOrOriginList(value string) error {
	for _, entry := range splitRegistryList(value) {
		if strings.Contains(entry, "://") {
			u, err := url.Parse(entry)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return fmt.Errorf("invalid origin entry: %s", entry)
			}
			if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("origin must not include path/query/fragment: %s", entry)
			}
		} else if strings.Contains(entry, "/") || strings.Contains(entry, "@") || strings.ContainsAny(entry, " \t\n\r\v\f") {
			return fmt.Errorf("invalid host entry: %s", entry)
		}
	}
	return nil
}
