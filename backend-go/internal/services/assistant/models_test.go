package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// stubModelsUpstream records every model list request it receives.
type stubModelsUpstream struct {
	server   *httptest.Server
	hits     atomic.Int32
	path     atomic.Value
	authz    atomic.Value
	response func(http.ResponseWriter, *http.Request)
}

func newStubModelsUpstream(t *testing.T) *stubModelsUpstream {
	t.Helper()
	up := &stubModelsUpstream{}
	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.hits.Add(1)
		up.path.Store(r.URL.Path)
		up.authz.Store(r.Header.Get("Authorization"))
		if up.response != nil {
			up.response(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "model-b"}, {"id": "org/model-a"}},
		})
	}))
	t.Cleanup(up.server.Close)
	return up
}

func (s *stubModelsUpstream) lastPath() string {
	v, _ := s.path.Load().(string)
	return v
}

func (s *stubModelsUpstream) lastAuthz() string {
	v, _ := s.authz.Load().(string)
	return v
}

func strPtr(value string) *string { return &value }

func seedModelsSettings(t *testing.T, st *settingsstore.Store, apiURL, apiKey, model string, assistantEnabled bool) {
	t.Helper()
	ctx := context.Background()
	if err := st.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         apiURL,
		APIKey:         apiKey,
		Model:          model,
		TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            assistantEnabled,
		AgentEnabled:       assistantEnabled,
		AgentMaxToolRounds: 2,
	}); err != nil {
		t.Fatal(err)
	}
}

func wantDomainCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	var domErr *coreerrors.DomainError
	if !errors.As(err, &domErr) {
		t.Fatalf("err = %v, want *DomainError", err)
	}
	if domErr.StatusCode() != status || domErr.Code != code {
		t.Fatalf("got status=%d code=%q, want %d %q (detail=%q)", domErr.StatusCode(), domErr.Code, status, code, domErr.Detail)
	}
}

func TestListAssistantModelsUsesSavedConnectionWithoutModelAndKeepsSettings(t *testing.T) {
	up := newStubModelsUpstream(t)
	_, database, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	// No general, vision, or agent model is configured: listing must still work.
	seedModelsSettings(t, st, "https://api.example.com/relay/team/v1/chat/completions", "sk-opt-secret", "", true)

	before, err := st.LoadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{})
	if err != nil {
		t.Fatalf("ListAssistantModels error: %v", err)
	}
	if len(res.Models) != 2 || res.Models[0] != "model-b" || res.Models[1] != "org/model-a" {
		t.Fatalf("models = %v", res.Models)
	}
	if got := up.lastPath(); got != "/relay/team/v1/models" {
		t.Fatalf("upstream path = %q, want /relay/team/v1/models", got)
	}
	if got := up.lastAuthz(); got != "Bearer sk-opt-secret" {
		t.Fatalf("upstream authorization = %q", got)
	}

	after, err := st.LoadSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	beforeJSON, _ := json.Marshal(before)
	afterJSON, _ := json.Marshal(after)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("settings changed by a read-only model list query:\n before=%s\n after =%s", beforeJSON, afterJSON)
	}
	_ = database
}

func TestListAssistantModelsRequiresEnabledAssistantForSavedConnection(t *testing.T) {
	up := newStubModelsUpstream(t)
	_, _, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	seedModelsSettings(t, st, "https://api.example.com/v1/chat/completions", "sk-opt-secret", "gpt-4o-mini", false)

	_, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{})
	wantDomainCode(t, err, http.StatusBadRequest, assistantclient.ModelsCodeDisabled)
	if up.hits.Load() != 0 {
		t.Fatalf("disabled assistant still queried upstream")
	}

	// A draft query carries its own connection, so it works before the toggle is saved.
	res, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{
		APIURL: strPtr("https://api.example.com/v1/chat/completions"),
		APIKey: strPtr("sk-draft-secret"),
	})
	if err != nil {
		t.Fatalf("draft ListAssistantModels error: %v", err)
	}
	if len(res.Models) != 2 {
		t.Fatalf("draft models = %v", res.Models)
	}
	if got := up.lastAuthz(); got != "Bearer sk-draft-secret" {
		t.Fatalf("draft authorization = %q", got)
	}
}

func TestListAssistantModelsReusesSavedKeyOnlyForMatchingRelayBase(t *testing.T) {
	up := newStubModelsUpstream(t)
	_, _, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	seedModelsSettings(t, st, "https://api.example.com/v1/chat/completions", "sk-opt-secret", "gpt-4o-mini", true)

	// Same normalized relay base reached through the responses path: the saved key applies.
	if _, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{
		APIURL: strPtr("https://api.example.com/v1/responses"),
	}); err != nil {
		t.Fatalf("same-base draft error: %v", err)
	}
	if got := up.lastAuthz(); got != "Bearer sk-opt-secret" {
		t.Fatalf("same-base authorization = %q", got)
	}

	hitsBefore := up.hits.Load()
	_, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{
		APIURL: strPtr("https://relay.example/v1"),
	})
	wantDomainCode(t, err, http.StatusBadRequest, assistantclient.ModelsCodeKeyRequired)
	if up.hits.Load() != hitsBefore {
		t.Fatalf("stored credential was forwarded to a different relay base")
	}
}

func TestListAssistantModelsRejectsExplicitlyClearedConnection(t *testing.T) {
	up := newStubModelsUpstream(t)
	_, _, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	seedModelsSettings(t, st, "https://api.example.com/v1/chat/completions", "sk-opt-secret", "gpt-4o-mini", true)

	_, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{APIURL: strPtr("")})
	wantDomainCode(t, err, http.StatusBadRequest, assistantclient.ModelsCodeNotConfigured)

	_, err = svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{APIKey: strPtr("")})
	wantDomainCode(t, err, http.StatusBadRequest, assistantclient.ModelsCodeNotConfigured)

	if up.hits.Load() != 0 {
		t.Fatalf("cleared connection still queried upstream")
	}
}

func TestListAssistantModelsResolvesEnvReference(t *testing.T) {
	up := newStubModelsUpstream(t)
	cfgStore, _, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	seedModelsSettings(t, st, "https://api.example.com/v1/chat/completions", "sk-opt-secret", "gpt-4o-mini", true)

	next := *cfgStore.Load()
	next.AllowLegacyEnvRefs = true
	cfgStore.Swap(&next)
	t.Setenv("RELAY_MODELS_KEY", "sk-env-secret")

	if _, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{
		APIURL: strPtr("https://api.example.com/v1/chat/completions"),
		APIKey: strPtr("${RELAY_MODELS_KEY}"),
	}); err != nil {
		t.Fatalf("env reference error: %v", err)
	}
	if got := up.lastAuthz(); got != "Bearer sk-env-secret" {
		t.Fatalf("env reference authorization = %q", got)
	}
}

func TestListAssistantModelsRejectsUnboundRegistrySecret(t *testing.T) {
	up := newStubModelsUpstream(t)
	cfgStore, _, st, _, _, _, _, svc := seedAssistantTestEnvWithPool(t, 2, httpx.WithTestOrigins(up.server.URL, up.server.URL))
	seedModelsSettings(t, st, "https://api.example.com/v1/chat/completions", "sk-opt-secret", "gpt-4o-mini", true)

	next := *cfgStore.Load()
	next.SecretRegistryJSON = `{"other-relay-key":{"purpose":"prompt_optimizer","origin":"https://relay.example","env":"OTHER_RELAY_KEY"}}`
	cfgStore.Swap(&next)
	t.Setenv("OTHER_RELAY_KEY", "sk-other-secret")

	_, err := svc.ListAssistantModels(context.Background(), assistantschema.AssistantModelsRequest{
		APIURL: strPtr("https://api.example.com/v1/chat/completions"),
		APIKey: strPtr("other-relay-key"),
	})
	var domErr *coreerrors.DomainError
	if !errors.As(err, &domErr) || domErr.Code != assistantclient.ModelsCodeInvalidTarget {
		t.Fatalf("err = %v, want invalid_target", err)
	}
	if strings.Contains(err.Error(), "sk-other-secret") {
		t.Fatalf("secret leaked in %q", err.Error())
	}
	if up.hits.Load() != 0 {
		t.Fatalf("unbound registry secret still reached upstream")
	}
}
