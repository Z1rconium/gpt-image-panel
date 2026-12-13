package access

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/turnstile"
	accessschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/access"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

const (
	accessFailuresMaxSize       = 10000
	accessAttemptsWindowSeconds = 60 * time.Second
)

// AccessError represents an HTTP error returned by access unlock validation/auth checks.
type AccessError struct {
	StatusCode int
	Detail     string
	RetryAfter int
}

func (e *AccessError) Error() string {
	return e.Detail
}

// UnlockResult holds the response body and optional session cookie on successful unlock.
type UnlockResult struct {
	Response accessschema.AccessStatusResponse
	Cookie   *http.Cookie
}

// Service implements /api/access/status and /api/access business logic.
type Service struct {
	cfgStore  *config.Store
	coord     *coordination.Store
	turnstile *turnstile.Client
	nowFn     func() time.Time

	mu           sync.Mutex
	attemptTimes []time.Time
}

// Option configures an access Service.
type Option func(*Service)

// WithNowFunc injects a clock function for testing.
func WithNowFunc(fn func() time.Time) Option {
	return func(s *Service) {
		s.nowFn = fn
	}
}

// NewService constructs an access Service.
func NewService(
	cfgStore *config.Store,
	coord *coordination.Store,
	tsClient *turnstile.Client,
	opts ...Option,
) *Service {
	if tsClient == nil {
		// Verify through the shared SSRF-guarded client pool instead of a
		// per-verification http.Client on the default transport.
		tsClient = turnstile.NewClientFromStore(cfgStore)
	}
	s := &Service{
		cfgStore:  cfgStore,
		coord:     coord,
		turnstile: tsClient,
		nowFn:     time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func formatExpiresAt(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05+00:00")
}

func (s *Service) globalAccessRateRetryAfter(now time.Time, limit int) int {
	if limit <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := now.Add(-accessAttemptsWindowSeconds)
	idx := 0
	for idx < len(s.attemptTimes) && !s.attemptTimes[idx].After(cutoff) {
		idx++
	}
	if idx > 0 {
		s.attemptTimes = append(s.attemptTimes[:0], s.attemptTimes[idx:]...)
	}

	if len(s.attemptTimes) >= limit {
		remaining := int(accessAttemptsWindowSeconds.Seconds() - now.Sub(s.attemptTimes[0]).Seconds())
		if remaining < 1 {
			remaining = 1
		}
		return remaining
	}
	s.attemptTimes = append(s.attemptTimes, now)
	return 0
}

// Status evaluates the current access cookie against ACCESS_KEY and Turnstile config.
func (s *Service) Status(_ context.Context, cookieValue string) accessschema.AccessStatusResponse {
	cfg := s.cfgStore.Load()
	if cfg.AccessKey == "" {
		return accessschema.AccessStatusResponse{Authenticated: true}
	}

	now := s.nowFn().UTC()
	exp, valid := security.VerifyAccessToken(cfg.AccessKey, cookieValue, now)
	var expPtr *string
	if valid {
		formatted := formatExpiresAt(exp)
		expPtr = &formatted
	}
	tsActive := turnstile.Active(cfg)
	var siteKeyPtr *string
	if tsActive {
		k := cfg.TurnstileSiteKey
		siteKeyPtr = &k
	}
	return accessschema.AccessStatusResponse{
		Authenticated:    valid,
		ExpiresAt:        expPtr,
		TurnstileEnabled: tsActive,
		TurnstileSiteKey: siteKeyPtr,
	}
}

// Unlock validates rate limits, SQLite lockout, optional Turnstile token, and ACCESS_KEY.
func (s *Service) Unlock(ctx context.Context, req accessschema.AccessRequest, clientIP string) (*UnlockResult, error) {
	cfg := s.cfgStore.Load()
	if cfg.AccessKey == "" {
		return &UnlockResult{
			Response: accessschema.AccessStatusResponse{Authenticated: true},
		}, nil
	}

	now := s.nowFn().UTC()
	if retryAfter := s.globalAccessRateRetryAfter(now, cfg.AccessGlobalMaxAttemptsPerMin); retryAfter > 0 {
		return nil, &AccessError{
			StatusCode: http.StatusTooManyRequests,
			Detail:     fmt.Sprintf("Too many access attempts. Try again in %d seconds.", retryAfter),
			RetryAfter: retryAfter,
		}
	}

	remaining, err := s.coord.GetAccessLockout(ctx, clientIP, cfg.AccessMaxFailures, cfg.AccessLockoutSeconds, now)
	if err != nil {
		return nil, err
	}
	if remaining > 0 {
		return nil, &AccessError{
			StatusCode: http.StatusTooManyRequests,
			Detail:     fmt.Sprintf("Too many failed attempts. Try again in %d seconds.", remaining),
		}
	}

	if turnstile.Active(cfg) {
		token := strings.TrimSpace(req.TurnstileToken)
		if token == "" {
			return nil, &AccessError{
				StatusCode: http.StatusBadRequest,
				Detail:     "Human verification required",
			}
		}
		verification := s.turnstile.VerifyToken(ctx, cfg, token, clientIP)
		if !verification.OK {
			if _, recErr := s.coord.RecordAccessFailure(ctx, clientIP, cfg.AccessLockoutSeconds, accessFailuresMaxSize, now); recErr != nil {
				return nil, recErr
			}
			return nil, &AccessError{
				StatusCode: http.StatusUnauthorized,
				Detail:     "Human verification failed",
			}
		}
	}

	if subtle.ConstantTimeCompare([]byte(req.AccessKey), []byte(cfg.AccessKey)) != 1 {
		if _, recErr := s.coord.RecordAccessFailure(ctx, clientIP, cfg.AccessLockoutSeconds, accessFailuresMaxSize, now); recErr != nil {
			return nil, recErr
		}
		return nil, &AccessError{
			StatusCode: http.StatusUnauthorized,
			Detail:     "Invalid access key",
		}
	}

	if _, err := s.coord.ClearAccessFailure(ctx, clientIP); err != nil {
		return nil, err
	}

	token, expiresAt, err := security.CreateAccessToken(cfg.AccessKey, cfg.AccessKeySessionMinutes, now)
	if err != nil {
		return nil, err
	}
	expStr := formatExpiresAt(expiresAt)
	maxAge := cfg.AccessKeySessionMinutes * 60

	return &UnlockResult{
		Response: accessschema.AccessStatusResponse{
			Authenticated: true,
			ExpiresAt:     &expStr,
		},
		Cookie: &http.Cookie{
			Name:     cfg.AccessKeyCookieName,
			Value:    token,
			Path:     "/",
			MaxAge:   maxAge,
			Expires:  now.Add(time.Duration(maxAge) * time.Second),
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   cfg.AccessCookieSecure,
		},
	}, nil
}
