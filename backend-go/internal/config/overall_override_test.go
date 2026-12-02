package config

import "testing"

func TestApplyOverallConfigRows(t *testing.T) {
	t.Parallel()

	base, err := Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	metricsOn := "true"
	maxFile := "80"
	startupOverride := "new-key"
	appVersionOverride := "v9.9.9"

	rows := map[string]OverallConfigRow{
		"ENABLE_METRICS": {
			Name:          "ENABLE_METRICS",
			OverrideValue: &metricsOn,
		},
		"MAX_FILE_SIZE_MB": {
			Name:          "MAX_FILE_SIZE_MB",
			OverrideValue: &maxFile,
		},
		"ACCESS_KEY": {
			Name:          "ACCESS_KEY",
			OverrideValue: &startupOverride,
		},
		"APP_VERSION": {
			Name:          "APP_VERSION",
			OverrideValue: &appVersionOverride,
		},
	}

	// Hot reload (includeRestartRequired=false) skips APP_VERSION and startup-only ACCESS_KEY.
	hot := ApplyOverallConfigRows(base, rows, false, false, nil)
	if !hot.EnableMetrics {
		t.Fatal("expected EnableMetrics=true from override")
	}
	if hot.MaxFileSizeMB != 80 || hot.MaxPendingEditSourceMB != 320 {
		t.Fatalf("expected MaxFileSizeMB=80 and derived MaxPendingEditSourceMB=320, got %d / %d", hot.MaxFileSizeMB, hot.MaxPendingEditSourceMB)
	}
	if hot.AccessKey != "" {
		t.Fatalf("expected startup-only ACCESS_KEY override to be ignored, got %q", hot.AccessKey)
	}
	if hot.AppVersion != "" {
		t.Fatalf("expected restart-required APP_VERSION to be skipped on hot reload, got %q", hot.AppVersion)
	}

	// Startup (includeRestartRequired=true) applies APP_VERSION too.
	startup := ApplyOverallConfigRows(base, rows, true, false, nil)
	if startup.AppVersion != "v9.9.9" {
		t.Fatalf("expected APP_VERSION=v9.9.9 on startup reload, got %q", startup.AppVersion)
	}
}
