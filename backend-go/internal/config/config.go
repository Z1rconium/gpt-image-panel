package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

var githubRepoPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)

// resolveConfiguredDir makes baseDir absolute and symlink-free. It returns ""
// when the directory cannot be resolved, so callers fall back to resolving on
// demand instead of rejecting the path.
func resolveConfiguredDir(baseDir string) string {
	if strings.TrimSpace(baseDir) == "" {
		return ""
	}
	abs, err := filepath.Abs(baseDir)
	if err != nil {
		return ""
	}
	resolved, rerr := filepath.EvalSymlinks(abs)
	if rerr != nil {
		return ""
	}
	return resolved
}

// Config holds an immutable snapshot of all backend and gateway runtime settings.
type Config struct {
	// Upstream & Provider
	DefaultAPIURL              string
	DefaultAPIKey              string
	DefaultAPIPath             string
	DefaultResponsesModel      string
	DefaultUpstreamSocks5Proxy string
	AiohttpConnectionLimit     int
	AiohttpConnectionLimitHost int
	AllowPlaintextSecrets      bool
	SecretRegistryJSON         string
	AllowLegacyEnvRefs         bool

	// App / Version
	AppVersion               string
	GitHubRepo               string
	EnableVersionCheck       bool
	VersionCheckTimeoutSecs  float64
	VersionCheckBranch       string
	VersionCheckCacheSeconds int

	// Observability & CDN
	EnableMetrics            bool
	SlowGalleryQueryMs       float64
	EnableNginxAccelRedirect bool
	PublicImageBaseURL       string
	PublicThumbnailBaseURL   string
	CDNSigningSecret         string
	CDNURLTTLSeconds         int

	// Access / Security
	AccessKey                     string
	AllowUnauthenticated          bool
	AccessKeyCookieName           string
	AccessCookieSecure            bool
	AccessKeySessionMinutes       int
	AccessMaxFailures             int
	AccessLockoutSeconds          int
	AccessGlobalMaxAttemptsPerMin int
	TurnstileEnabled              bool
	TurnstileSiteKey              string
	TurnstileSecretKey            string
	TurnstileVerifyURL            string
	TurnstileTimeoutSeconds       float64
	IPAllowlist                   string
	TrustProxyHeaders             bool
	TrustedProxyIPs               string
	PublicOrigin                  string
	AllowedHosts                  string
	CSRFOriginCheckEnabled        bool
	UpstreamUserAgent             string
	WebhookSigningSecret          string
	WebhookTimeoutSeconds         float64
	WebhookMaxAttempts            int

	// Limits & Concurrency
	MaxFileSizeMB                  int
	MaskPasteBackDefault           bool
	NodeImageUploadConcurrency     int
	MaxJSONBodyMB                  int
	RequestBodyIdleTimeoutSeconds  float64
	RequestBodyTotalTimeoutSeconds float64
	MaxUpstreamJSONMB              int
	MaxUpstreamImageBytesPerTaskMB int
	UpstreamMemoryBudgetMB         int
	MaxImagePixels                 int
	ImageCPUConcurrency            int
	VisionPreviewMemoryBudgetMB    int
	FileIOConcurrency              int
	MaxActiveGenerateJobs          int
	DBExecutorWorkers              int

	// SQLite tuning
	SQLiteBusyTimeoutMs             int
	SQLITEBusyRetryAttempts         int
	SQLiteBusyRetryBaseMs           int
	SQLiteCriticalBusyTimeoutMs     int
	SQLiteCriticalBusyRetryAttempts int
	SQLiteSlowTxnWarnMs             int
	SQLiteCacheSizeMB               int
	SQLiteMmapSizeMB                int
	SQLiteTempStore                 string
	SQLiteWalAutocheckpointPages    int
	SQLiteOptimizeIntervalSeconds   int

	// Job execution & polling
	ImageJobProgressPersistIntervalSecs float64
	ImageJobAggregateMinIntervalSecs    float64
	RuntimeMetricsRefreshSeconds        float64
	EventLoopLagSampleSeconds           float64
	MaxPendingEditSourceMB              int
	ImportArchiveMaxMB                  int
	ImportMaxFiles                      int
	ImportMaxUncompressedMB             int
	ImportMaxMetadataBytes              int
	ImportMaxMetadataLineBytes          int
	ImportMaxEntries                    int
	ImportMaxCollections                int
	ImportMaxOutputMB                   int
	ImportMaxCompressionRatio           float64
	ImportTempReservationMaxMB          int
	ImportUploadReservationTTLSeconds   int
	ImportUploadsPerIPPerMinute         int
	GranianWorkers                      int
	MaxQueuedGenerateJobs               int
	ImageJobUnitLeaseSeconds            int
	ImageJobUnitLeaseRenewSeconds       float64
	ImageJobUnitMaxAttempts             int
	ImageJobUnitPollIntervalSeconds     float64
	SSEIdleBackoffMaxSeconds            float64

	// Paths & Logging
	ProjectRoot              string
	FrontendBuildDir         string
	FrontendBuildDirExplicit bool
	ImagesDir                string
	ThumbnailsDir            string
	MasksDir                 string
	// Symlink-free absolute media directories, resolved once per snapshot.
	// /api/image, /api/thumb, and /api/download validate a filename on every
	// request; re-resolving the directory chain per request is pure syscall tax.
	ResolvedImagesDir     string
	ResolvedThumbnailsDir string
	ResolvedMasksDir      string
	DataDir               string
	DatabaseFile          string
	LogDir                string
	LogLevel              string
	LogRetentionHours     int

	// SSE & Streaming
	MaxSSESubscribersGlobal int
	MaxSSESubscribersPerIP  int
	SSEConnectionTTLSeconds int
	StreamingMaxFrameMB     int
	StreamingMaxTotalMB     int
	PreviewCacheMaxEntryMB  int
	PreviewCacheMaxEntries  int

	// Prompt Optimizer
	PromptOptimizerEnabled        bool
	PromptOptimizerAPIURL         string
	PromptOptimizerAPIKey         string
	PromptOptimizerModel          string
	PromptOptimizerTimeoutSeconds int
	PromptOptimizerMaxOutputChars int
	PromptOptimizerMaxResponseMB  int

	// AI Assistant
	AIAssistantEnabled        bool
	AIAssistantVisionModel    string
	AIAssistantMaxResponseMB  int
	AIAssistantMaxConcurrency int
	AIAssistantBatchMaxImages int
	AIAssistantImageMaxSide   int
	AIAssistantImageMaxBytes  int

	// Agent
	AgentMaxConversations             int
	AgentMaxTurnsPerConv              int
	AgentMaxUserTextChars             int
	AgentMaxImagePromptChars          int
	AgentMaxAttachmentsPerMsg         int
	AgentMaxImagesPerBatch            int
	AgentMaxImagesPerTurn             int
	AgentMaxToolRoundsCeiling         int
	AgentMaxHistoryImages             int
	AgentImageJobTimeoutSeconds       int
	AgentTurnLeaseSeconds             int
	AgentEventRetentionSeconds        int
	AgentMaxActiveTurns               int
	AgentMaxTurnsPerIPPerMinute       int
	AgentMaxTrackedImageCostUSDPerDay float64

	// R2 & NodeImage & Cost
	R2BackupEnabled     bool
	R2EndpointURL       string
	R2BucketName        string
	R2Region            string
	R2KeyPrefix         string
	R2AccessKeyID       string
	R2SecretAccessKey   string
	R2SyncIntervalHours int
	R2SyncConcurrency   int
	NodeImageAPIKey     string
	ImageCostRatesJSON  string

	// Gallery & Background Dispatchers
	ThumbnailMaxSide        int
	ThumbnailCPUConcurrency int

	// Go Gateway, Runtime Optimizations & Rollback Switches
	EffectiveGOMAXPROCS           int
	GranianHost                   string
	GranianPort                   int
	GoPythonSupervise             bool
	GoPythonHost                  string
	GoPythonPort                  int
	GoPythonCmd                   string
	GoDispatchersEnabled          bool
	GoDispatchersDisabled         map[string]bool
	GoSSEInProcessBus             bool
	GoProgressGroupCommit         bool
	GoProgressGroupCommitWindowMs float64
	GoStaticPrecompressed         bool
	GoStaticEmbedded              bool
	GoAutoConcurrencyDefaults     bool
	GoSettingsCacheDisabled       bool
	GoPprofAddr                   string
}

// Store provides lock-free atomic reads and atomic swaps of immutable Config snapshots.
type Store struct {
	ptr atomic.Pointer[Config]
}

// NewStore creates a Store initialized with the given immutable Config snapshot.
func NewStore(cfg *Config) *Store {
	s := &Store{}
	s.ptr.Store(cfg)
	return s
}

// Load returns the current immutable Config snapshot.
func (s *Store) Load() *Config {
	return s.ptr.Load()
}

// Swap atomically replaces the current Config snapshot.
func (s *Store) Swap(cfg *Config) {
	s.ptr.Store(cfg)
}

// LoadFromOS loads configuration from process environment variables.
func LoadFromOS() (*Config, error) {
	return Load(os.LookupEnv)
}

func envOrDefault(lookup func(string) (string, bool), name, def string) string {
	if v, ok := lookup(name); ok {
		return v
	}
	return def
}

func envFlag(lookup func(string) (string, bool), name, def string) bool {
	v := strings.ToLower(strings.TrimSpace(envOrDefault(lookup, name, def)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func envInt(lookup func(string) (string, bool), name string, def int) int {
	raw, ok := lookup(name)
	if !ok {
		return def
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return parsed
}

func envNonNegativeInt(lookup func(string) (string, bool), name string, def int) int {
	parsed := envInt(lookup, name, def)
	if parsed < 0 {
		return def
	}
	return parsed
}

func envFloat(lookup func(string) (string, bool), name string, def float64) float64 {
	raw, ok := lookup(name)
	if !ok {
		return def
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return def
	}
	return parsed
}

// envProgressGroupCommitWindow loads the progress group-commit coalesce
// window cap in milliseconds. Only the measured 0.25/0.5/2 set is accepted;
// anything else keeps the default so a typo cannot select an untested window.
func envProgressGroupCommitWindow(lookup func(string) (string, bool), name string, def float64) float64 {
	raw := envFloat(lookup, name, def)
	switch raw {
	case 0.25, 0.5, 2:
		return raw
	default:
		return def
	}
}

func validateGitHubRepo(value string) (string, error) {
	val := strings.TrimSpace(value)
	if val == "" {
		return "", nil
	}
	if !githubRepoPattern.MatchString(val) {
		return "", fmt.Errorf("Invalid GITHUB_REPO format: '%s'. Expected 'owner/repo'.", val)
	}
	return val, nil
}

func detectProjectRoot(lookup func(string) (string, bool)) string {
	if root := strings.TrimSpace(envOrDefault(lookup, "PROJECT_ROOT", "")); root != "" {
		return root
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	cur := wd
	for {
		if _, err := os.Stat(filepath.Join(cur, "VERSION")); err == nil {
			return cur
		}
		if _, err := os.Stat(filepath.Join(cur, "frontend", "build")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return wd
}

func parseDisabledSet(raw string) map[string]bool {
	out := make(map[string]bool)
	replaced := strings.ReplaceAll(raw, ";", ",")
	for _, part := range strings.Split(replaced, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out[trimmed] = true
		}
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Load parses environment variables via lookup and builds an immutable Config snapshot.
func Load(lookup func(string) (string, bool)) (*Config, error) {
	return LoadWithProcs(lookup, runtime.GOMAXPROCS(0))
}

// LoadWithProcs parses environment variables using an explicit GOMAXPROCS value for scaling defaults.
func LoadWithProcs(lookup func(string) (string, bool), procs int) (*Config, error) {
	procs = max(1, procs)
	githubRepo, err := validateGitHubRepo(envOrDefault(lookup, "GITHUB_REPO", "Z1rconium/gpt-image-linux"))
	if err != nil {
		return nil, err
	}

	projectRoot := detectProjectRoot(lookup)
	frontendBuildDir := strings.TrimSpace(envOrDefault(lookup, "FRONTEND_BUILD_DIR", ""))
	frontendBuildDirExplicit := frontendBuildDir != ""
	if frontendBuildDir == "" {
		frontendBuildDir = filepath.Join(projectRoot, "frontend", "build")
	}

	autoConcurrency := envFlag(lookup, "GO_AUTO_CONCURRENCY_DEFAULTS", "true")
	imageCPU := 2
	thumbCPU := 1
	fileIO := 4
	if autoConcurrency {
		imageCPU = clampInt(procs/2, 2, 8)
		thumbCPU = clampInt(procs/2, 1, 4)
		fileIO = clampInt(procs, 4, 16)
	}

	imagesDir := envOrDefault(lookup, "IMAGES_DIR", "./images")
	thumbnailsDir := envOrDefault(lookup, "THUMBNAILS_DIR", filepath.Join(imagesDir, "thumbs"))
	masksDir := envOrDefault(lookup, "MASKS_DIR", filepath.Join(imagesDir, "masks"))
	dataDir := envOrDefault(lookup, "DATA_DIR", "./data")
	databaseFile := envOrDefault(lookup, "DATABASE_FILE", filepath.Join(dataDir, "app.sqlite3"))
	logDir := envOrDefault(lookup, "LOG_DIR", filepath.Join(dataDir, "logs"))
	logLevel := strings.ToUpper(strings.TrimSpace(envOrDefault(lookup, "LOG_LEVEL", "INFO")))
	if logLevel == "" {
		logLevel = "INFO"
	}

	upstreamUA := strings.TrimSpace(envOrDefault(lookup, "UPSTREAM_USER_AGENT", ""))
	if upstreamUA == "" {
		upstreamUA = "opencode"
	}

	r2Region := strings.TrimSpace(envOrDefault(lookup, "R2_REGION", "auto"))
	if r2Region == "" {
		r2Region = "auto"
	}

	cdnTTL := max(30, min(3600, envInt(lookup, "CDN_URL_TTL_SECONDS", 300)))
	globalAttempts := max(0, envInt(lookup, "ACCESS_GLOBAL_MAX_ATTEMPTS_PER_MINUTE", 120))
	turnstileTimeout := max(1.0, envFloat(lookup, "TURNSTILE_TIMEOUT_SECONDS", 5))
	maxActiveJobs := max(1, envInt(lookup, "MAX_ACTIVE_GENERATE_JOBS", 2))
	granianWorkers := max(1, envInt(lookup, "GRANIAN_WORKERS", 1))
	maxQueuedJobs := max(0, envInt(lookup, "MAX_QUEUED_GENERATE_JOBS", 20))
	logRetentionHours := max(1, envInt(lookup, "LOG_RETENTION_HOURS", 24))
	promptOptimizerTimeout := max(1, envInt(lookup, "PROMPT_OPTIMIZER_TIMEOUT_SECONDS", 60))

	granianHost := strings.TrimSpace(envOrDefault(lookup, "GRANIAN_HOST", "0.0.0.0"))
	if granianHost == "" {
		granianHost = "0.0.0.0"
	}
	granianPort := envInt(lookup, "GRANIAN_PORT", 9090)
	if granianPort <= 0 || granianPort > 65535 {
		granianPort = 9090
	}

	goPythonHost := strings.TrimSpace(envOrDefault(lookup, "GO_PYTHON_HOST", "127.0.0.1"))
	if goPythonHost == "" {
		goPythonHost = "127.0.0.1"
	}
	goPythonPort := envInt(lookup, "GO_PYTHON_PORT", 0)
	if goPythonPort < 0 || goPythonPort > 65535 {
		goPythonPort = 0
	}

	cfg := &Config{
		DefaultAPIURL:              envOrDefault(lookup, "DEFAULT_API_URL", ""),
		DefaultAPIKey:              envOrDefault(lookup, "DEFAULT_API_KEY", ""),
		DefaultAPIPath:             envOrDefault(lookup, "DEFAULT_API_PATH", "/v1/images/generations"),
		DefaultResponsesModel:      envOrDefault(lookup, "DEFAULT_RESPONSES_MODEL", "gpt-5.4"),
		DefaultUpstreamSocks5Proxy: strings.TrimSpace(envOrDefault(lookup, "DEFAULT_UPSTREAM_SOCKS5_PROXY", "")),
		AiohttpConnectionLimit:     100,
		AiohttpConnectionLimitHost: 20,
		AllowPlaintextSecrets:      envFlag(lookup, "ALLOW_PLAINTEXT_SECRETS", "false"),
		SecretRegistryJSON:         strings.TrimSpace(envOrDefault(lookup, "SECRET_REGISTRY_JSON", "")),
		AllowLegacyEnvRefs:         envFlag(lookup, "ALLOW_LEGACY_ENV_REFS", "false"),

		AppVersion:               strings.TrimSpace(envOrDefault(lookup, "APP_VERSION", "")),
		GitHubRepo:               githubRepo,
		EnableVersionCheck:       envFlag(lookup, "ENABLE_VERSION_CHECK", "true"),
		VersionCheckTimeoutSecs:  3.0,
		VersionCheckBranch:       "main",
		VersionCheckCacheSeconds: 600,

		EnableMetrics:            envFlag(lookup, "ENABLE_METRICS", "false"),
		SlowGalleryQueryMs:       200.0,
		EnableNginxAccelRedirect: envFlag(lookup, "ENABLE_NGINX_ACCEL_REDIRECT", "false"),
		PublicImageBaseURL:       strings.TrimRight(strings.TrimSpace(envOrDefault(lookup, "PUBLIC_IMAGE_BASE_URL", "")), "/"),
		PublicThumbnailBaseURL:   strings.TrimRight(strings.TrimSpace(envOrDefault(lookup, "PUBLIC_THUMBNAIL_BASE_URL", "")), "/"),
		CDNSigningSecret:         strings.TrimSpace(envOrDefault(lookup, "CDN_SIGNING_SECRET", "")),
		CDNURLTTLSeconds:         cdnTTL,

		AccessKey:                     strings.TrimSpace(envOrDefault(lookup, "ACCESS_KEY", "")),
		AllowUnauthenticated:          envFlag(lookup, "ALLOW_UNAUTHENTICATED", "false"),
		AccessKeyCookieName:           envOrDefault(lookup, "ACCESS_KEY_COOKIE_NAME", "__Host-gpt_image_access"),
		AccessCookieSecure:            envFlag(lookup, "ACCESS_COOKIE_SECURE", "true"),
		AccessKeySessionMinutes:       180,
		AccessMaxFailures:             envInt(lookup, "ACCESS_MAX_FAILURES", 5),
		AccessLockoutSeconds:          envInt(lookup, "ACCESS_LOCKOUT_SECONDS", 300),
		AccessGlobalMaxAttemptsPerMin: globalAttempts,
		TurnstileEnabled:              envFlag(lookup, "TURNSTILE_ENABLED", "false"),
		TurnstileSiteKey:              strings.TrimSpace(envOrDefault(lookup, "TURNSTILE_SITE_KEY", "")),
		TurnstileSecretKey:            strings.TrimSpace(envOrDefault(lookup, "TURNSTILE_SECRET_KEY", "")),
		TurnstileVerifyURL:            "https://challenges.cloudflare.com/turnstile/v0/siteverify",
		TurnstileTimeoutSeconds:       turnstileTimeout,
		IPAllowlist:                   envOrDefault(lookup, "IP_ALLOWLIST", ""),
		TrustProxyHeaders:             envFlag(lookup, "TRUST_PROXY_HEADERS", "false"),
		TrustedProxyIPs:               strings.TrimSpace(envOrDefault(lookup, "TRUSTED_PROXY_IPS", "")),
		PublicOrigin:                  strings.TrimSpace(envOrDefault(lookup, "PUBLIC_ORIGIN", "")),
		AllowedHosts:                  strings.TrimSpace(envOrDefault(lookup, "ALLOWED_HOSTS", "")),
		CSRFOriginCheckEnabled:        envFlag(lookup, "CSRF_ORIGIN_CHECK_ENABLED", "true"),
		UpstreamUserAgent:             upstreamUA,
		WebhookSigningSecret:          strings.TrimSpace(envOrDefault(lookup, "WEBHOOK_SIGNING_SECRET", "")),
		WebhookTimeoutSeconds:         5.0,
		WebhookMaxAttempts:            3,

		MaxFileSizeMB:                  envInt(lookup, "MAX_FILE_SIZE_MB", 50),
		MaskPasteBackDefault:           envFlag(lookup, "MASK_PASTE_BACK_DEFAULT", "true"),
		NodeImageUploadConcurrency:     4,
		MaxJSONBodyMB:                  1,
		RequestBodyIdleTimeoutSeconds:  15.0,
		RequestBodyTotalTimeoutSeconds: 60.0,
		MaxUpstreamJSONMB:              128,
		MaxImagePixels:                 100000000,
		ImageCPUConcurrency:            imageCPU,
		VisionPreviewMemoryBudgetMB:    256,
		FileIOConcurrency:              fileIO,
		MaxActiveGenerateJobs:          maxActiveJobs,

		SQLiteBusyTimeoutMs:             250,
		SQLITEBusyRetryAttempts:         5,
		SQLiteBusyRetryBaseMs:           20,
		SQLiteCriticalBusyTimeoutMs:     2000,
		SQLiteCriticalBusyRetryAttempts: 6,
		SQLiteSlowTxnWarnMs:             500,
		SQLiteCacheSizeMB:               16,
		SQLiteMmapSizeMB:                256,
		SQLiteTempStore:                 "MEMORY",
		SQLiteWalAutocheckpointPages:    1000,
		SQLiteOptimizeIntervalSeconds:   300,

		ImageJobProgressPersistIntervalSecs: 1.0,
		ImageJobAggregateMinIntervalSecs:    5.0,
		RuntimeMetricsRefreshSeconds:        10.0,
		EventLoopLagSampleSeconds:           0.5,
		ImportMaxFiles:                      10002,
		ImportMaxUncompressedMB:             1024,
		ImportMaxMetadataBytes:              64 * 1024 * 1024,
		ImportMaxMetadataLineBytes:          1048576,
		ImportMaxEntries:                    10000,
		ImportMaxCollections:                1000,
		ImportMaxOutputMB:                   1024,
		ImportMaxCompressionRatio:           20.0,
		ImportUploadReservationTTLSeconds:   1800,
		ImportUploadsPerIPPerMinute:         3,
		GranianWorkers:                      granianWorkers,
		MaxQueuedGenerateJobs:               maxQueuedJobs,
		ImageJobUnitLeaseSeconds:            120,
		ImageJobUnitMaxAttempts:             2,
		ImageJobUnitPollIntervalSeconds:     0.35,
		SSEIdleBackoffMaxSeconds:            2.0,

		ProjectRoot:              projectRoot,
		FrontendBuildDir:         frontendBuildDir,
		FrontendBuildDirExplicit: frontendBuildDirExplicit,
		ImagesDir:                imagesDir,
		ThumbnailsDir:            thumbnailsDir,
		MasksDir:                 masksDir,
		ResolvedImagesDir:        resolveConfiguredDir(imagesDir),
		ResolvedThumbnailsDir:    resolveConfiguredDir(thumbnailsDir),
		ResolvedMasksDir:         resolveConfiguredDir(masksDir),
		DataDir:                  dataDir,
		DatabaseFile:             databaseFile,
		LogDir:                   logDir,
		LogLevel:                 logLevel,
		LogRetentionHours:        logRetentionHours,

		MaxSSESubscribersGlobal: 200,
		MaxSSESubscribersPerIP:  10,
		SSEConnectionTTLSeconds: 3600,
		StreamingMaxFrameMB:     8,
		StreamingMaxTotalMB:     64,
		PreviewCacheMaxEntryMB:  8,
		PreviewCacheMaxEntries:  500,

		PromptOptimizerEnabled:        envFlag(lookup, "PROMPT_OPTIMIZER_ENABLED", "false"),
		PromptOptimizerAPIURL:         strings.TrimSpace(envOrDefault(lookup, "PROMPT_OPTIMIZER_API_URL", "")),
		PromptOptimizerAPIKey:         strings.TrimSpace(envOrDefault(lookup, "PROMPT_OPTIMIZER_API_KEY", "")),
		PromptOptimizerModel:          strings.TrimSpace(envOrDefault(lookup, "PROMPT_OPTIMIZER_MODEL", "gpt-4o-mini")),
		PromptOptimizerTimeoutSeconds: promptOptimizerTimeout,
		PromptOptimizerMaxOutputChars: 32000,
		PromptOptimizerMaxResponseMB:  8,

		AIAssistantEnabled:        envFlag(lookup, "AI_ASSISTANT_ENABLED", "true"),
		AIAssistantVisionModel:    strings.TrimSpace(envOrDefault(lookup, "AI_ASSISTANT_VISION_MODEL", "gpt-4o-mini")),
		AIAssistantMaxResponseMB:  8,
		AIAssistantBatchMaxImages: 200,
		AIAssistantImageMaxSide:   1024,
		AIAssistantImageMaxBytes:  1048576,

		AgentMaxConversations:             200,
		AgentMaxTurnsPerConv:              100,
		AgentMaxUserTextChars:             8000,
		AgentMaxImagePromptChars:          4000,
		AgentMaxAttachmentsPerMsg:         8,
		AgentMaxImagesPerBatch:            4,
		AgentMaxImagesPerTurn:             12,
		AgentMaxToolRoundsCeiling:         12,
		AgentMaxHistoryImages:             8,
		AgentImageJobTimeoutSeconds:       900,
		AgentTurnLeaseSeconds:             60,
		AgentEventRetentionSeconds:        3600,
		AgentMaxActiveTurns:               4,
		AgentMaxTurnsPerIPPerMinute:       envNonNegativeInt(lookup, "AGENT_MAX_TURNS_PER_IP_PER_MINUTE", 60),
		AgentMaxTrackedImageCostUSDPerDay: max(0, envFloat(lookup, "AGENT_MAX_TRACKED_IMAGE_COST_USD_PER_DAY", 100)),

		R2BackupEnabled:     envFlag(lookup, "R2_BACKUP_ENABLED", "false"),
		R2EndpointURL:       strings.TrimSpace(envOrDefault(lookup, "R2_ENDPOINT_URL", "")),
		R2BucketName:        strings.TrimSpace(envOrDefault(lookup, "R2_BUCKET_NAME", "")),
		R2Region:            r2Region,
		R2KeyPrefix:         strings.TrimSpace(envOrDefault(lookup, "R2_KEY_PREFIX", "gallery/")),
		R2AccessKeyID:       strings.TrimSpace(envOrDefault(lookup, "R2_ACCESS_KEY_ID", "")),
		R2SecretAccessKey:   strings.TrimSpace(envOrDefault(lookup, "R2_SECRET_ACCESS_KEY", "")),
		R2SyncIntervalHours: envNonNegativeInt(lookup, "R2_SYNC_INTERVAL_HOURS", 0),
		R2SyncConcurrency:   4,
		NodeImageAPIKey:     strings.TrimSpace(envOrDefault(lookup, "NODEIMAGE_API_KEY", "")),
		ImageCostRatesJSON:  strings.TrimSpace(envOrDefault(lookup, "IMAGE_COST_RATES_JSON", "")),

		EffectiveGOMAXPROCS:           procs,
		GranianHost:                   granianHost,
		GranianPort:                   granianPort,
		GoPythonSupervise:             envFlag(lookup, "GO_PYTHON_SUPERVISE", "false"),
		GoPythonHost:                  goPythonHost,
		GoPythonPort:                  goPythonPort,
		GoPythonCmd:                   strings.TrimSpace(envOrDefault(lookup, "GO_PYTHON_CMD", "")),
		ThumbnailMaxSide:              512,
		ThumbnailCPUConcurrency:       thumbCPU,
		GoDispatchersEnabled:          envFlag(lookup, "GO_DISPATCHERS_ENABLED", "true"),
		GoDispatchersDisabled:         parseDisabledSet(envOrDefault(lookup, "GO_DISPATCHERS_DISABLED", "")),
		GoSSEInProcessBus:             envFlag(lookup, "GO_SSE_INPROCESS_BUS", "true"),
		GoProgressGroupCommit:         envFlag(lookup, "GO_PROGRESS_GROUP_COMMIT", "true"),
		GoProgressGroupCommitWindowMs: envProgressGroupCommitWindow(lookup, "GO_PROGRESS_GROUP_COMMIT_WINDOW_MS", 2),
		GoStaticPrecompressed:         envFlag(lookup, "GO_STATIC_PRECOMPRESSED", "true"),
		GoStaticEmbedded:              envFlag(lookup, "GO_STATIC_EMBEDDED", "true"),
		GoAutoConcurrencyDefaults:     autoConcurrency,
		// Rollback switch for the P1-4 version-validated settings cache:
		// true reads settings_kv/api_presets through to SQLite on every call.
		GoSettingsCacheDisabled: envFlag(lookup, "GO_SETTINGS_CACHE_DISABLED", "false"),
		GoPprofAddr:             strings.TrimSpace(envOrDefault(lookup, "GO_PPROF_ADDR", "")),
	}

	applyTestTimingHooks(cfg, lookup)
	cfg.RecomputeDerived(nil)
	return cfg, nil
}

func clampLeaseRenew(leaseSeconds int, value float64) float64 {
	lease := float64(leaseSeconds)
	renew := value
	if renew < 5.0 {
		renew = min(5.0, lease/4.0)
	}
	if lease > 0 && renew >= lease/2.0 {
		renew = lease / 4.0
	}
	return renew
}

// RecomputeDerived updates all settings derived from base settings unless explicitly pinned.
// Order matches DERIVED_CONFIG_NAMES in backend/app/core/settings.py.
func (c *Config) RecomputeDerived(explicit map[string]bool) {
	if !explicit["MAX_UPSTREAM_IMAGE_BYTES_PER_TASK_MB"] {
		c.MaxUpstreamImageBytesPerTaskMB = max(1, c.MaxFileSizeMB)
	}
	if !explicit["UPSTREAM_MEMORY_BUDGET_MB"] {
		c.UpstreamMemoryBudgetMB = max(c.MaxUpstreamImageBytesPerTaskMB, 256)
	}
	if !explicit["MAX_PENDING_EDIT_SOURCE_MB"] {
		c.MaxPendingEditSourceMB = max(0, c.MaxFileSizeMB*4)
	}
	if !explicit["IMPORT_ARCHIVE_MAX_MB"] {
		c.ImportArchiveMaxMB = c.MaxFileSizeMB * 20
	}
	if !explicit["IMPORT_TEMP_RESERVATION_MAX_MB"] {
		c.ImportTempReservationMaxMB = max(1, c.ImportArchiveMaxMB*2)
	}
	if !explicit["DB_EXECUTOR_WORKERS"] {
		base := max(4, c.MaxActiveGenerateJobs/2+2)
		if c.GoAutoConcurrencyDefaults {
			c.DBExecutorWorkers = max(base, clampInt(max(1, c.EffectiveGOMAXPROCS)*2, 4, 16))
		} else {
			c.DBExecutorWorkers = base
		}
	}
	if !explicit["AI_ASSISTANT_MAX_CONCURRENCY"] {
		c.AIAssistantMaxConcurrency = max(1, c.MaxActiveGenerateJobs)
	}
	if !explicit["IMAGE_JOB_UNIT_LEASE_RENEW_SECONDS"] {
		c.ImageJobUnitLeaseRenewSeconds = max(5.0, float64(c.ImageJobUnitLeaseSeconds)/3.0)
	}
	c.ImageJobUnitLeaseRenewSeconds = clampLeaseRenew(c.ImageJobUnitLeaseSeconds, c.ImageJobUnitLeaseRenewSeconds)
}

// Clone returns a shallow copy of Config with a cloned GoDispatchersDisabled map.
func (c *Config) Clone() *Config {
	cp := *c
	if c.GoDispatchersDisabled != nil {
		cp.GoDispatchersDisabled = make(map[string]bool, len(c.GoDispatchersDisabled))
		for k, v := range c.GoDispatchersDisabled {
			cp.GoDispatchersDisabled[k] = v
		}
	}
	return &cp
}

// PerWorkerGenerateLimit matches settings.per_worker_generate_limit().
// In single-process Go mode (!GoPythonSupervise), workers is always 1.
func (c *Config) PerWorkerGenerateLimit() int {
	workers := 1
	if c.GoPythonSupervise {
		workers = max(1, c.GranianWorkers)
	}
	return max(1, (c.MaxActiveGenerateJobs+workers-1)/workers)
}

// AnalyzeGranianEnv inspects GRANIAN_* environment variables for v3.0.0 deployment compatibility.
// It reports whether GRANIAN_WORKERS > 1 was configured and returns sorted ignored GRANIAN_* names
// (excluding GRANIAN_HOST, GRANIAN_PORT, and GRANIAN_WORKERS).
func AnalyzeGranianEnv(environ []string) (workersGreaterThanOne bool, ignored []string) {
	seen := make(map[string]bool)
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(k, "GRANIAN_") {
			continue
		}
		switch k {
		case "GRANIAN_HOST", "GRANIAN_PORT":
			continue
		case "GRANIAN_WORKERS":
			if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && parsed > 1 {
				workersGreaterThanOne = true
			}
		default:
			if !seen[k] {
				seen[k] = true
				ignored = append(ignored, k)
			}
		}
	}
	sort.Strings(ignored)
	return workersGreaterThanOne, ignored
}

// ValidateStartup checks startup security invariants matching backend/app/api/app.py.
func (c *Config) ValidateStartup() error {
	if c.AccessKey == "" && !c.AllowUnauthenticated {
		return errors.New("ACCESS_KEY is required. Set ACCESS_KEY, or set ALLOW_UNAUTHENTICATED=true to explicitly run without authentication.")
	}
	if (c.PublicImageBaseURL != "" || c.PublicThumbnailBaseURL != "") && len(c.CDNSigningSecret) < 32 {
		return errors.New("Public CDN media URLs require CDN_SIGNING_SECRET with at least 32 bytes")
	}
	if c.TrustProxyHeaders && !hasAnyValidCIDRorIP(c.TrustedProxyIPs) {
		return errors.New("TRUST_PROXY_HEADERS=true requires a valid TRUSTED_PROXY_IPS setting. Set TRUSTED_PROXY_IPS to the IP/CIDR of your reverse proxy (e.g. '172.17.0.0/16' or '10.0.0.1').")
	}
	return nil
}

func hasAnyValidCIDRorIP(raw string) bool {
	replaced := strings.NewReplacer(";", ",", "\n", ",", "\r", ",").Replace(raw)
	for _, entry := range strings.Split(replaced, ",") {
		part := strings.TrimSpace(entry)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if _, err := netip.ParsePrefix(part); err == nil {
				return true
			}
		} else if _, err := netip.ParseAddr(part); err == nil {
			return true
		}
	}
	return false
}

// ReadAppVersion reads APP_VERSION dynamically each call, falling back to <ProjectRoot>/VERSION, then "v0.0.0".
func (c *Config) ReadAppVersion(getenv func(string) string) string {
	if getenv != nil {
		if v := strings.TrimSpace(getenv("APP_VERSION")); v != "" {
			return v
		}
	}
	if c.ProjectRoot != "" {
		data, err := os.ReadFile(filepath.Join(c.ProjectRoot, "VERSION"))
		if err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				return v
			}
		}
	}
	return "v0.0.0"
}

// ActiveSecretValues returns configured non-empty secret strings for log redaction.
func (c *Config) ActiveSecretValues() []string {
	candidates := []string{
		c.AccessKey,
		c.TurnstileSecretKey,
		c.CDNSigningSecret,
		c.WebhookSigningSecret,
		c.DefaultAPIKey,
		c.PromptOptimizerAPIKey,
		c.DefaultUpstreamSocks5Proxy,
		c.R2AccessKeyID,
		c.R2SecretAccessKey,
		c.NodeImageAPIKey,
	}
	var out []string
	for _, v := range candidates {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// DispatcherEnabled returns true when Go background dispatchers are globally enabled and name is not disabled via GO_DISPATCHERS_DISABLED.
func (c *Config) DispatcherEnabled(name string) bool {
	if c == nil || !c.GoDispatchersEnabled {
		return false
	}
	if c.GoDispatchersDisabled == nil {
		return true
	}
	return !c.GoDispatchersDisabled[name] && !c.GoDispatchersDisabled["*"] && !c.GoDispatchersDisabled["all"]
}
