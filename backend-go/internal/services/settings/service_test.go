package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

type fakeS3 struct {
	headErr error
	delErr  error
	putKeys []string
}

func (f *fakeS3) HeadBucket(context.Context, string) error { return f.headErr }
func (f *fakeS3) ListObjectsV2(context.Context, string, string, string, int) (r2.ListObjectsResult, error) {
	return r2.ListObjectsResult{}, nil
}
func (f *fakeS3) HeadObject(context.Context, string, string) (string, error) {
	return "", r2.ErrObjectNotFound
}
func (f *fakeS3) PutObjectFile(context.Context, string, string, string, string, map[string]string) error {
	return nil
}
func (f *fakeS3) PutObjectBytes(_ context.Context, _ string, key string, _ []byte, _ string, _ map[string]string) error {
	f.putKeys = append(f.putKeys, key)
	return nil
}
func (f *fakeS3) DeleteObject(context.Context, string, string) error { return f.delErr }

func setupSettingsTestService(t *testing.T, extraEnv map[string]string) (*Service, *config.Store, *db.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		if v, ok := extraEnv[k]; ok {
			return v, true
		}
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), `INSERT OR REPLACE INTO overall_config_values (name, env_value, override_value, is_env_set, updated_at) VALUES ('ALLOW_UNAUTHENTICATED', 'true', NULL, 1, '2026-01-01T00:00:00+00:00')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st := settingsstore.NewStore(database, cfgStore)
	svc := NewService(cfgStore, database, st, WithLookupIPs(func(context.Context, string) ([]string, error) {
		return []string{"93.184.216.34"}, nil
	}), WithReloadOverallConfig(func(ctx context.Context, inc bool) error {
		rows, rerr := database.ListOverallConfigValues(ctx)
		if rerr != nil {
			return rerr
		}
		cfgStore.Swap(config.ApplyOverallConfigRows(cfg, rows, inc, false, func(k string) string { return extraEnv[k] }))
		return nil
	}))
	return svc, cfgStore, database
}

func TestSettingsServiceLifecycleAndProviderPrompt(t *testing.T) {
	t.Parallel()
	s3 := &fakeS3{delErr: errors.New("cleanup denied")}
	svc, cfgStore, _ := setupSettingsTestService(t, map[string]string{
		"ALLOW_PLAINTEXT_SECRETS": "true",
		"DEFAULT_API_URL":         "https://api.example.com",
		"DEFAULT_API_KEY":         "sk-initial",
	})
	svc.s3ClientFactory = func(r2.EffectiveSettings, int) r2.S3Client { return s3 }
	ctx := context.Background()

	// Delete last preset -> 400 before 404
	if _, err := svc.DeletePreset(ctx, "nonexistent"); err == nil {
		t.Fatal("expected error deleting last preset")
	} else if de, ok := err.(*coreerrors.DomainError); !ok || de.Status != 400 {
		t.Fatalf("expected 400, got %v", err)
	}

	// Create preset -> switches origin -> clears inherited api_key
	u2 := "https://other.example.com"
	n2 := "Second"
	created, err := svc.CreatePreset(ctx, &settingsschema.PresetCreateRequest{
		Name:   &n2,
		APIURL: &u2,
	})
	if err != nil {
		t.Fatalf("CreatePreset: %v", err)
	}
	if len(created.Presets) != 2 || created.HasAPIKey {
		t.Fatalf("expected 2 presets and cleared api_key on origin change, got %+v", created)
	}

	// Export + preview + import
	exp, err := svc.ExportPreset(ctx, created.ActivePresetID)
	if err != nil {
		t.Fatalf("ExportPreset: %v", err)
	}
	pkgBytes, _ := json.Marshal(exp)
	prev, err := svc.PreviewImportPresets(ctx, string(pkgBytes))
	if err != nil || !prev.Valid || len(prev.Items) != 1 {
		t.Fatalf("PreviewImportPresets: %+v, %v", prev, err)
	}

	// Provider mapping prompt embedded JSON must resolve cleanly!
	promptResp := svc.GetProviderMappingPrompt()
	start := strings.Index(promptResp.Prompt, "{\n  \"version\": 2")
	end := strings.Index(promptResp.Prompt, "\n\nRules for the v2 fields:")
	if start < 0 || end <= start {
		t.Fatalf("missing v2 JSON example in prompt")
	}
	exampleJSON := promptResp.Prompt[start:end]
	if _, err := provider.ResolveProviderConfig(exampleJSON); err != nil {
		t.Fatalf("embedded example invalid: %v", err)
	}

	// ValidateProviderMapping offline
	valResp := svc.ValidateProviderMapping(&settingsschema.ProviderMappingValidateRequest{
		ProviderConfig: exampleJSON,
		SampleSubmit:   map[string]any{"data": map[string]any{"task_id": "t-123"}},
		SamplePoll:     map[string]any{"data": map[string]any{"status": "succeeded", "images": []any{map[string]any{"url": "https://cdn.example.com/out.png"}}}},
	})
	if !valResp.Valid || valResp.Extraction == nil || !valResp.Extraction.TaskID.Found || *valResp.Extraction.ImageCount != 1 {
		t.Fatalf("ValidateProviderMapping unexpected: %+v", valResp)
	}

	// R2 health: uncredentialed -> warning, credentialed -> warning due to delete failure
	r2Uncred, err := svc.CheckR2Health(ctx, &settingsschema.R2BackupSettingsRequest{})
	if err != nil || r2Uncred.Status != "warning" {
		t.Fatalf("uncred R2 health: %+v, %v", r2Uncred, err)
	}
	ep := "https://acct.r2.cloudflarestorage.com"
	bkt := "bkt"
	ak := "ak1"
	sk := "sk1"
	r2Cred, err := svc.CheckR2Health(ctx, &settingsschema.R2BackupSettingsRequest{
		EndpointURL:     &ep,
		BucketName:      &bkt,
		AccessKeyID:     &ak,
		SecretAccessKey: &sk,
		UseCredentials:  true,
	})
	if err != nil || r2Cred.Status != "warning" || len(s3.putKeys) != 1 {
		t.Fatalf("cred R2 health: %+v, %v", r2Cred, err)
	}

	// Overall config hot-reload recomputes derived limits
	val80 := "80"
	ocResp, err := svc.UpdateOverallConfig(ctx, &settingsschema.OverallConfigUpdateRequest{
		Updates: []settingsschema.OverallConfigUpdateItem{{Name: "MAX_FILE_SIZE_MB", Value: &val80}},
	})
	if err != nil {
		t.Fatalf("UpdateOverallConfig: %v", err)
	}
	if cfgStore.Load().MaxFileSizeMB != 80 || cfgStore.Load().MaxPendingEditSourceMB != 320 || len(ocResp.Items) == 0 {
		t.Fatalf("expected hot-reload recomputation, got MaxFileSizeMB=%d MaxPending=%d", cfgStore.Load().MaxFileSizeMB, cfgStore.Load().MaxPendingEditSourceMB)
	}
}
