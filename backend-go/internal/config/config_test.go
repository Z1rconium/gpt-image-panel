package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

type envSnapshot struct {
	DerivedNames            []string          `json:"derived_names"`
	StartupRuntimePathNames []string          `json:"startup_runtime_path_names"`
	Variables               []envSnapshotItem `json:"variables"`
}

type envSnapshotItem struct {
	Name                   string  `json:"name"`
	Type                   string  `json:"type"`
	Default                string  `json:"default"`
	Group                  string  `json:"group"`
	Secret                 bool    `json:"secret"`
	Derived                bool    `json:"derived"`
	ExposedInSettings      bool    `json:"exposed_in_settings"`
	ExposedInOverallConfig bool    `json:"exposed_in_overall_config"`
	HotReload              bool    `json:"hot_reload"`
	RestartRequired        bool    `json:"restart_required"`
	StartupOnly            bool    `json:"startup_only"`
	BuildOnly              bool    `json:"build_only"`
	Deprecated             bool    `json:"deprecated"`
	Retired                bool    `json:"retired"`
	MinValue               *int    `json:"min_value"`
	Validator              *string `json:"validator"`
	InCompose              bool    `json:"in_compose"`
	InEnvExample           bool    `json:"in_env_example"`
}

func TestContractEnvParity(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "env.json"))
	if err != nil {
		t.Fatalf("read contracts/env.json: %v", err)
	}
	var snap envSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("unmarshal contracts/env.json: %v", err)
	}

	if !slices.Equal(snap.DerivedNames, DerivedConfigNames) {
		t.Fatalf("DerivedConfigNames mismatch: got %v want %v", DerivedConfigNames, snap.DerivedNames)
	}
	if !slices.Equal(snap.StartupRuntimePathNames, StartupRuntimePathConfigNames) {
		t.Fatalf("StartupRuntimePathConfigNames mismatch: got %v want %v", StartupRuntimePathConfigNames, snap.StartupRuntimePathNames)
	}

	registeredCount := 0
	for _, item := range snap.Variables {
		if item.Group == "Derived" || item.Group == "Runtime / Unregistered" {
			continue
		}
		registeredCount++
		spec, ok := OverallConfigByName[item.Name]
		if !ok {
			t.Fatalf("missing OverallConfigByName entry for %s", item.Name)
		}
		if string(spec.Type) != item.Type {
			t.Errorf("%s type=%q want %q", item.Name, spec.Type, item.Type)
		}
		if spec.Default != item.Default {
			t.Errorf("%s default=%q want %q", item.Name, spec.Default, item.Default)
		}
		if spec.Group != item.Group {
			t.Errorf("%s group=%q want %q", item.Name, spec.Group, item.Group)
		}
		if spec.Secret != item.Secret {
			t.Errorf("%s secret=%v want %v", item.Name, spec.Secret, item.Secret)
		}
		if spec.ExposedInSettings != item.ExposedInSettings {
			t.Errorf("%s exposed_in_settings=%v want %v", item.Name, spec.ExposedInSettings, item.ExposedInSettings)
		}
		if spec.ExposedInOverallConfig != item.ExposedInOverallConfig {
			t.Errorf("%s exposed_in_overall_config=%v want %v", item.Name, spec.ExposedInOverallConfig, item.ExposedInOverallConfig)
		}
		if spec.HotReload != item.HotReload {
			t.Errorf("%s hot_reload=%v want %v", item.Name, spec.HotReload, item.HotReload)
		}
		if spec.RestartRequired != item.RestartRequired {
			t.Errorf("%s restart_required=%v want %v", item.Name, spec.RestartRequired, item.RestartRequired)
		}
		if spec.StartupOnly != item.StartupOnly {
			t.Errorf("%s startup_only=%v want %v", item.Name, spec.StartupOnly, item.StartupOnly)
		}
		if spec.BuildOnly != item.BuildOnly {
			t.Errorf("%s build_only=%v want %v", item.Name, spec.BuildOnly, item.BuildOnly)
		}
		if (spec.MinValue == nil) != (item.MinValue == nil) || (spec.MinValue != nil && *spec.MinValue != *item.MinValue) {
			t.Errorf("%s min_value=%v want %v", item.Name, spec.MinValue, item.MinValue)
		}
		wantVal := ""
		if item.Validator != nil {
			wantVal = *item.Validator
		}
		if spec.Validator != wantVal {
			t.Errorf("%s validator=%q want %q", item.Name, spec.Validator, wantVal)
		}
	}

	if registeredCount != len(OverallConfigRegistry) {
		t.Fatalf("OverallConfigRegistry len=%d want %d", len(OverallConfigRegistry), registeredCount)
	}
}

func TestDerivedSettingsAndRetiredEnvIgnored(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"MAX_FILE_SIZE_MB":                  "25",
		"MAX_ACTIVE_GENERATE_JOBS":          "8",
		"RUNTIME_METRICS_REFRESH_SECONDS":   "999",
		"PROMPT_OPTIMIZER_MAX_OUTPUT_CHARS": "10",
		"IMPORT_ARCHIVE_MAX_MB":             "1",
	}
	cfg, err := LoadWithProcs(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}, 1)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.MaxUpstreamImageBytesPerTaskMB != 25 {
		t.Errorf("MaxUpstreamImageBytesPerTaskMB=%d want 25", cfg.MaxUpstreamImageBytesPerTaskMB)
	}
	if cfg.UpstreamMemoryBudgetMB != 256 {
		t.Errorf("UpstreamMemoryBudgetMB=%d want 256", cfg.UpstreamMemoryBudgetMB)
	}
	if cfg.MaxPendingEditSourceMB != 100 {
		t.Errorf("MaxPendingEditSourceMB=%d want 100", cfg.MaxPendingEditSourceMB)
	}
	if cfg.ImportArchiveMaxMB != 500 {
		t.Errorf("ImportArchiveMaxMB=%d want 500", cfg.ImportArchiveMaxMB)
	}
	if cfg.ImportTempReservationMaxMB != 1000 {
		t.Errorf("ImportTempReservationMaxMB=%d want 1000", cfg.ImportTempReservationMaxMB)
	}
	if cfg.DBExecutorWorkers != 6 {
		t.Errorf("DBExecutorWorkers=%d want 6", cfg.DBExecutorWorkers)
	}
	if cfg.AIAssistantMaxConcurrency != 8 {
		t.Errorf("AIAssistantMaxConcurrency=%d want 8", cfg.AIAssistantMaxConcurrency)
	}
	if cfg.RuntimeMetricsRefreshSeconds != 10.0 {
		t.Errorf("RuntimeMetricsRefreshSeconds=%v want 10", cfg.RuntimeMetricsRefreshSeconds)
	}
	if cfg.PromptOptimizerMaxOutputChars != 32000 {
		t.Errorf("PromptOptimizerMaxOutputChars=%d want 32000", cfg.PromptOptimizerMaxOutputChars)
	}

	// Explicit derived pin + lease clamp test
	cp := cfg.Clone()
	cp.ImportArchiveMaxMB = 7
	cp.ImageJobUnitLeaseSeconds = 120
	cp.ImageJobUnitLeaseRenewSeconds = 90
	cp.RecomputeDerived(map[string]bool{
		"IMPORT_ARCHIVE_MAX_MB":              true,
		"IMAGE_JOB_UNIT_LEASE_RENEW_SECONDS": true,
	})
	if cp.ImportArchiveMaxMB != 7 || cp.ImportTempReservationMaxMB != 14 {
		t.Errorf("explicit derived override failed: archive=%d temp=%d", cp.ImportArchiveMaxMB, cp.ImportTempReservationMaxMB)
	}
	if cp.ImageJobUnitLeaseRenewSeconds != 30.0 {
		t.Errorf("lease renew clamp=%v want 30", cp.ImageJobUnitLeaseRenewSeconds)
	}
}

func TestValidateStartupAndStoreConcurrency(t *testing.T) {
	t.Parallel()

	cfg, err := Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateStartup(); err == nil {
		t.Fatal("expected ValidateStartup error when ACCESS_KEY empty and ALLOW_UNAUTHENTICATED=false")
	}

	cfg2 := cfg.Clone()
	cfg2.AllowUnauthenticated = true
	if err := cfg2.ValidateStartup(); err != nil {
		t.Fatalf("unexpected ValidateStartup error: %v", err)
	}

	cfg3 := cfg2.Clone()
	cfg3.PublicImageBaseURL = "https://cdn.example.com"
	cfg3.CDNSigningSecret = "short"
	if err := cfg3.ValidateStartup(); err == nil {
		t.Fatal("expected ValidateStartup error for short CDN_SIGNING_SECRET")
	}

	cfg4 := cfg2.Clone()
	cfg4.TrustProxyHeaders = true
	if err := cfg4.ValidateStartup(); err == nil {
		t.Fatal("expected ValidateStartup error when TRUST_PROXY_HEADERS=true without TRUSTED_PROXY_IPS")
	}

	store := NewStore(cfg2)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if n%2 == 0 {
					c := store.Load()
					_ = c.MaxFileSizeMB
				} else {
					next := cfg2.Clone()
					next.MaxFileSizeMB = 50 + j
					store.Swap(next)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestReadAppVersion(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "VERSION"), []byte("v2.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ProjectRoot: tmp}
	if got := cfg.ReadAppVersion(func(string) string { return "" }); got != "v2.0.1" {
		t.Fatalf("ReadAppVersion from file = %q want v2.0.1", got)
	}
	if got := cfg.ReadAppVersion(func(k string) string {
		if k == "APP_VERSION" {
			return "v9.9.9"
		}
		return ""
	}); got != "v9.9.9" {
		t.Fatalf("ReadAppVersion from env = %q want v9.9.9", got)
	}
}

func TestDispatcherSwitchesAndClone(t *testing.T) {
	t.Parallel()

	cfg, err := Load(func(k string) (string, bool) {
		switch k {
		case "GO_DISPATCHERS_ENABLED":
			return "true", true
		case "GO_DISPATCHERS_DISABLED":
			return "thumbnail; gallery_sync", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DispatcherEnabled("thumbnail") || cfg.DispatcherEnabled("gallery_sync") {
		t.Fatalf("expected thumbnail and gallery_sync disabled")
	}
	if !cfg.DispatcherEnabled("gallery_export") {
		t.Fatalf("expected gallery_export enabled")
	}
	cp := cfg.Clone()
	cp.GoDispatchersDisabled["gallery_export"] = true
	if !cfg.DispatcherEnabled("gallery_export") {
		t.Fatalf("expected Clone to isolate GoDispatchersDisabled")
	}
	cp.GoDispatchersEnabled = false
	if cp.DispatcherEnabled("gallery_import") {
		t.Fatalf("expected global disable to disable all dispatchers")
	}
}

func TestGranianEnvCompatibilityAndSingleProcessLimit(t *testing.T) {
	t.Parallel()

	cfg, err := Load(func(k string) (string, bool) {
		switch k {
		case "MAX_ACTIVE_GENERATE_JOBS":
			return "4", true
		case "GRANIAN_WORKERS":
			return "3", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GoPythonSupervise {
		t.Fatal("expected GoPythonSupervise to default to false in v3")
	}
	if got := cfg.PerWorkerGenerateLimit(); got != 4 {
		t.Fatalf("PerWorkerGenerateLimit() = %d, want 4 in single-process Go mode", got)
	}

	gt1, ignored := AnalyzeGranianEnv([]string{
		"GRANIAN_HOST=0.0.0.0",
		"GRANIAN_PORT=9090",
		"GRANIAN_WORKERS=4",
		"GRANIAN_LOOP=uvloop",
		"GRANIAN_INTERFACE=asgi",
		"GRANIAN_BACKLOG=2048",
	})
	if !gt1 {
		t.Fatal("expected workersGreaterThanOne=true for GRANIAN_WORKERS=4")
	}
	wantIgnored := []string{"GRANIAN_BACKLOG", "GRANIAN_INTERFACE", "GRANIAN_LOOP"}
	if !slices.Equal(ignored, wantIgnored) {
		t.Fatalf("ignored = %v, want %v", ignored, wantIgnored)
	}
}

func TestGOMAXPROCSConcurrencyDefaultsAndRollback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		procs    int
		wantImg  int
		wantThm  int
		wantFile int
		wantDB   int
	}{
		{procs: 1, wantImg: 2, wantThm: 1, wantFile: 4, wantDB: 4},
		{procs: 2, wantImg: 2, wantThm: 1, wantFile: 4, wantDB: 4},
		{procs: 4, wantImg: 2, wantThm: 2, wantFile: 4, wantDB: 8},
		{procs: 8, wantImg: 4, wantThm: 4, wantFile: 8, wantDB: 16},
		{procs: 16, wantImg: 8, wantThm: 4, wantFile: 16, wantDB: 16},
		{procs: 32, wantImg: 8, wantThm: 4, wantFile: 16, wantDB: 16},
	}

	for _, tc := range cases {
		cfg, err := LoadWithProcs(func(string) (string, bool) { return "", false }, tc.procs)
		if err != nil {
			t.Fatalf("procs=%d LoadWithProcs: %v", tc.procs, err)
		}
		if cfg.ImageCPUConcurrency != tc.wantImg ||
			cfg.ThumbnailCPUConcurrency != tc.wantThm ||
			cfg.FileIOConcurrency != tc.wantFile ||
			cfg.DBExecutorWorkers != tc.wantDB {
			t.Fatalf("procs=%d got (img=%d thm=%d file=%d db=%d), want (%d %d %d %d)",
				tc.procs,
				cfg.ImageCPUConcurrency, cfg.ThumbnailCPUConcurrency, cfg.FileIOConcurrency, cfg.DBExecutorWorkers,
				tc.wantImg, tc.wantThm, tc.wantFile, tc.wantDB,
			)
		}
		if !cfg.GoSSEInProcessBus || !cfg.GoSSEInMemoryLimiter || !cfg.GoProgressGroupCommit ||
			!cfg.GoStaticPrecompressed || !cfg.GoStaticEmbedded || !cfg.GoAutoConcurrencyDefaults {
			t.Fatalf("procs=%d expected all P7 switches default true", tc.procs)
		}
	}

	// Rollback switch disables GOMAXPROCS scaling and restores v3.0.0 fixed defaults.
	offEnv := map[string]string{
		"GO_AUTO_CONCURRENCY_DEFAULTS": "false",
		"GO_SSE_INPROCESS_BUS":         "false",
		"GO_SSE_INMEMORY_LIMITER":      "false",
		"GO_PROGRESS_GROUP_COMMIT":     "false",
		"GO_STATIC_PRECOMPRESSED":      "false",
		"GO_STATIC_EMBEDDED":           "false",
		"GO_PPROF_ADDR":                "127.0.0.1:6060",
		"FRONTEND_BUILD_DIR":           "/tmp/custom-fe",
		"MAX_ACTIVE_GENERATE_JOBS":     "8",
	}
	cfgOff, err := LoadWithProcs(func(k string) (string, bool) {
		v, ok := offEnv[k]
		return v, ok
	}, 16)
	if err != nil {
		t.Fatalf("LoadWithProcs off: %v", err)
	}
	if cfgOff.ImageCPUConcurrency != 2 || cfgOff.ThumbnailCPUConcurrency != 1 ||
		cfgOff.FileIOConcurrency != 4 || cfgOff.DBExecutorWorkers != 6 {
		t.Fatalf("rollback defaults mismatch: img=%d thm=%d file=%d db=%d",
			cfgOff.ImageCPUConcurrency, cfgOff.ThumbnailCPUConcurrency, cfgOff.FileIOConcurrency, cfgOff.DBExecutorWorkers)
	}
	if cfgOff.GoSSEInProcessBus || cfgOff.GoSSEInMemoryLimiter || cfgOff.GoProgressGroupCommit ||
		cfgOff.GoStaticPrecompressed || cfgOff.GoStaticEmbedded || cfgOff.GoAutoConcurrencyDefaults {
		t.Fatalf("expected all P7 boolean switches false when disabled")
	}
	if cfgOff.GoPprofAddr != "127.0.0.1:6060" || !cfgOff.FrontendBuildDirExplicit {
		t.Fatalf("unexpected GoPprofAddr=%q FrontendBuildDirExplicit=%v", cfgOff.GoPprofAddr, cfgOff.FrontendBuildDirExplicit)
	}
}
