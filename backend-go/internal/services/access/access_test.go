package access

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/turnstile"
	accessschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/access"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func setupAccessService(t *testing.T, mutCfg func(*config.Config)) (*Service, *time.Time) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		case "ACCESS_KEY":
			return "secret-key-123", true
		case "ACCESS_MAX_FAILURES":
			return "2", true
		case "ACCESS_LOCKOUT_SECONDS":
			return "300", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if mutCfg != nil {
		mutCfg(cfg)
	}

	d, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(100), slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	now := time.Unix(1700000000, 0).UTC()
	svc := NewService(config.NewStore(cfg), coordination.NewStore(d), nil, WithNowFunc(func() time.Time { return now }))
	return svc, &now
}

func TestAccessUnlockFlowAndLockout(t *testing.T) {
	t.Parallel()

	svc, _ := setupAccessService(t, nil)
	ctx := context.Background()

	st := svc.Status(ctx, "")
	if st.Authenticated {
		t.Fatal("expected unauthenticated initially")
	}

	// Wrong key twice -> 401 then 429 lockout
	for i := 0; i < 2; i++ {
		_, err := svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "wrong"}, "198.51.100.1")
		var ae *AccessError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %v", i, err)
		}
	}
	_, err := svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "secret-key-123"}, "198.51.100.1")
	var ae *AccessError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 lockout, got %v", err)
	}

	// Different IP succeeds and mints valid cookie
	res, err := svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "secret-key-123"}, "198.51.100.2")
	if err != nil {
		t.Fatalf("expected unlock success: %v", err)
	}
	if !res.Response.Authenticated || res.Cookie == nil || res.Cookie.Value == "" {
		t.Fatalf("unexpected unlock result: %+v", res)
	}
	st = svc.Status(ctx, res.Cookie.Value)
	if !st.Authenticated || st.ExpiresAt == nil {
		t.Fatalf("expected authenticated status with cookie, got %+v", st)
	}
}

func TestAccessTurnstileAndGlobalRateLimit(t *testing.T) {
	t.Parallel()

	tsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":false,"error-codes":["invalid-input-response"]}`))
	}))
	defer tsSrv.Close()

	svc, _ := setupAccessService(t, func(c *config.Config) {
		c.TurnstileEnabled = true
		c.TurnstileSiteKey = "site-key"
		c.TurnstileSecretKey = "secret-key"
		c.TurnstileVerifyURL = tsSrv.URL
		c.AccessGlobalMaxAttemptsPerMin = 2
	})
	svc.turnstile = turnstile.NewClient(tsSrv.Client())
	ctx := context.Background()

	// Missing token -> 400
	_, err := svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "secret-key-123"}, "198.51.100.10")
	var ae *AccessError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 missing turnstile token, got %v", err)
	}

	// Invalid token -> 401
	_, err = svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "secret-key-123", TurnstileToken: "bad"}, "198.51.100.11")
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 failed turnstile, got %v", err)
	}

	// Third attempt hits global rate limit -> 429 with Retry-After
	_, err = svc.Unlock(ctx, accessschema.AccessRequest{AccessKey: "secret-key-123", TurnstileToken: "ok"}, "198.51.100.12")
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusTooManyRequests || ae.RetryAfter <= 0 {
		t.Fatalf("expected 429 global rate limit with Retry-After, got %v", err)
	}
}
