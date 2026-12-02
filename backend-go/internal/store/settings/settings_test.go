package settings

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func TestLoadR2AndNodeImageSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "R2_ENDPOINT_URL":
			return "https://acct.r2.cloudflarestorage.com", true
		case "R2_BUCKET_NAME":
			return "bkt", true
		case "R2_ACCESS_KEY_ID":
			return "ak_direct", true
		case "R2_SECRET_ACCESS_KEY":
			return "sk_direct", true
		case "NODEIMAGE_API_KEY":
			return "ni_direct", true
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
	defer func() { _ = database.Close() }()
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}

	st := NewStore(database, cfgStore)
	r2, err := st.LoadR2BackupSettings(context.Background())
	if err != nil || r2["access_key_id"] != "builtin-r2-access-key-id" || r2["key_prefix"] != "gallery/" {
		t.Fatalf("LoadR2BackupSettings got (%+v, %v)", r2, err)
	}
	ni, err := st.LoadNodeImageSettings(context.Background())
	if err != nil || ni["api_key"] != "builtin-nodeimage-api-key" || ni["enabled"] != false {
		t.Fatalf("LoadNodeImageSettings got (%+v, %v)", ni, err)
	}

	if err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), `INSERT INTO settings_kv (key, value) VALUES ('nodeimage_settings', '{"enabled":true}')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ni2, err := st.LoadNodeImageSettings(context.Background())
	if err != nil || ni2["enabled"] != true || ni2["api_key"] != "builtin-nodeimage-api-key" {
		t.Fatalf("LoadNodeImageSettings stored got (%+v, %v)", ni2, err)
	}
}
