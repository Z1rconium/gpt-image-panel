package secrets

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

// SecretPurpose names the allowed credential bindings matching backend/app/core/secrets.py.
type SecretPurpose string

const (
	PurposeUpstreamAPI     SecretPurpose = "upstream_api"
	PurposePromptOptimizer SecretPurpose = "prompt_optimizer"
	PurposeUpstreamProxy   SecretPurpose = "upstream_proxy"
	PurposeWebhookURL      SecretPurpose = "webhook_url"
	PurposeR2AccessKeyID   SecretPurpose = "r2_access_key_id"
	PurposeR2SecretKey     SecretPurpose = "r2_secret_access_key"
	PurposeNodeImageAPIKey SecretPurpose = "nodeimage_api_key"
)

var (
	allowedPurposes = map[SecretPurpose]bool{
		PurposeUpstreamAPI:     true,
		PurposePromptOptimizer: true,
		PurposeUpstreamProxy:   true,
		PurposeWebhookURL:      true,
		PurposeR2AccessKeyID:   true,
		PurposeR2SecretKey:     true,
		PurposeNodeImageAPIKey: true,
	}
	secretIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{2,127}$`)
	envNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envVarRefRe = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
)

// Entry represents one declared or built-in secret registry binding.
type Entry struct {
	SecretID string
	Purpose  SecretPurpose
	Origin   string
	EnvName  string
	Value    string
}

// Resolve returns the resolved credential string using getenv (or os.Getenv if nil).
func (e Entry) Resolve(getenv func(string) string) string {
	if e.EnvName != "" {
		if getenv != nil {
			return strings.TrimSpace(getenv(e.EnvName))
		}
		return strings.TrimSpace(os.Getenv(e.EnvName))
	}
	return strings.TrimSpace(e.Value)
}

// GetEnvVarRefName returns the VAR_NAME when value is formatted as ${VAR_NAME}.
func GetEnvVarRefName(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	m := envVarRefRe.FindStringSubmatch(trimmed)
	if len(m) != 2 {
		return "", false
	}
	return m[1], true
}

// IsMalformedEnvVarRef reports true when value contains ${ or } without matching ${VAR_NAME}.
func IsMalformedEnvVarRef(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || (!strings.Contains(trimmed, "${") && !strings.Contains(trimmed, "}")) {
		return false
	}
	_, ok := GetEnvVarRefName(trimmed)
	return !ok
}

// CanonicalOrigin normalizes a target URL to scheme://host:port matching Python's canonical_origin.
func CanonicalOrigin(rawURL string) (string, error) {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return "", fmt.Errorf("target URL is required")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("target URL has an invalid port")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" && scheme != "socks5" {
		return "", fmt.Errorf("target URL has an unsupported scheme")
	}
	rawHost := parsed.Hostname()
	if rawHost == "" {
		return "", fmt.Errorf("target URL has no hostname")
	}
	var port int
	if portStr := parsed.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 0 || p > 65535 {
			return "", fmt.Errorf("target URL has an invalid port")
		}
		port = p
	} else {
		// Detect non-numeric port left on Host when url.Parse didn't split cleanly.
		if strings.Contains(parsed.Host, ":") && !strings.HasSuffix(parsed.Host, "]") {
			return "", fmt.Errorf("target URL has an invalid port")
		}
		switch scheme {
		case "https":
			port = 443
		case "http":
			port = 80
		default:
			return "", fmt.Errorf("SOCKS5 target URL must declare a port")
		}
	}
	hostname := strings.TrimRight(strings.ToLower(rawHost), ".")
	host := hostname
	if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, port), nil
}

// SameOrigin returns true iff both URLs yield the same CanonicalOrigin.
func SameOrigin(left, right string) bool {
	a, err1 := CanonicalOrigin(left)
	b, err2 := CanonicalOrigin(right)
	return err1 == nil && err2 == nil && a == b
}

// Registry holds immutable secret entries and env bindings derived from Config.
type Registry struct {
	entries               map[string]Entry
	envBindings           map[string][]Entry
	allowLegacyEnvRefs    bool
	allowPlaintextSecrets bool
	getenv                func(string) string
}

type rawRegistryItem struct {
	Purpose string `json:"purpose"`
	Origin  string `json:"origin"`
	Env     string `json:"env"`
}

// NewRegistry builds an immutable secret Registry from cfg.
func NewRegistry(cfg *config.Config, getenv func(string) string) (*Registry, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	declared := make(map[string]Entry)
	if cfg != nil && strings.TrimSpace(cfg.SecretRegistryJSON) != "" {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(cfg.SecretRegistryJSON), &payload); err != nil {
			return nil, fmt.Errorf("SECRET_REGISTRY_JSON must be valid JSON")
		}
		if payload == nil {
			return nil, fmt.Errorf("SECRET_REGISTRY_JSON must be a JSON object")
		}
		for rawID, rawVal := range payload {
			secretID := strings.TrimSpace(rawID)
			if !secretIDRe.MatchString(secretID) {
				return nil, fmt.Errorf("secret_id must be 3-128 ASCII letters, digits, dots, underscores, or hyphens")
			}
			var item rawRegistryItem
			if err := json.Unmarshal(rawVal, &item); err != nil {
				return nil, fmt.Errorf("Secret registry entry '%s' must be an object", secretID)
			}
			purpose := SecretPurpose(strings.TrimSpace(item.Purpose))
			if !allowedPurposes[purpose] {
				return nil, fmt.Errorf("Secret registry entry '%s' has an invalid purpose", secretID)
			}
			origin, err := CanonicalOrigin(item.Origin)
			if err != nil {
				return nil, err
			}
			envName := strings.TrimSpace(item.Env)
			if !envNameRe.MatchString(envName) {
				return nil, fmt.Errorf("Secret registry entry '%s' has an invalid env name", secretID)
			}
			declared[secretID] = Entry{
				SecretID: secretID,
				Purpose:  purpose,
				Origin:   origin,
				EnvName:  envName,
			}
		}
	}

	candidates := builtinCandidates(cfg)
	entries := make(map[string]Entry)
	envBindings := make(map[string][]Entry)

	for _, c := range candidates {
		normalized := strings.TrimSpace(c.value)
		if normalized == "" || strings.TrimSpace(c.targetURL) == "" {
			continue
		}
		origin, err := CanonicalOrigin(c.targetURL)
		if err != nil {
			continue
		}
		if envName, isEnv := GetEnvVarRefName(normalized); isEnv {
			envBindings[envName] = append(envBindings[envName], Entry{
				SecretID: c.secretID,
				Purpose:  c.purpose,
				Origin:   origin,
				EnvName:  envName,
			})
			continue
		}
		if strings.Contains(normalized, "${") || strings.Contains(normalized, "}") {
			continue
		}
		entries[c.secretID] = Entry{
			SecretID: c.secretID,
			Purpose:  c.purpose,
			Origin:   origin,
			Value:    normalized,
		}
	}

	var overlaps []string
	for k := range entries {
		if _, exists := declared[k]; exists {
			overlaps = append(overlaps, k)
		}
	}
	if len(overlaps) > 0 {
		sort.Strings(overlaps)
		return nil, fmt.Errorf("Reserved secret_id cannot be overridden: %s", overlaps[0])
	}
	for k, e := range declared {
		entries[k] = e
		if e.EnvName != "" {
			envBindings[e.EnvName] = append(envBindings[e.EnvName], e)
		}
	}

	return &Registry{
		entries:               entries,
		envBindings:           envBindings,
		allowLegacyEnvRefs:    cfg != nil && cfg.AllowLegacyEnvRefs,
		allowPlaintextSecrets: cfg != nil && cfg.AllowPlaintextSecrets,
		getenv:                getenv,
	}, nil
}

type builtinCandidate struct {
	secretID  string
	purpose   SecretPurpose
	targetURL string
	value     string
}

func builtinCandidates(cfg *config.Config) []builtinCandidate {
	if cfg == nil {
		return nil
	}
	return []builtinCandidate{
		{"builtin-default-api-key", PurposeUpstreamAPI, cfg.DefaultAPIURL, cfg.DefaultAPIKey},
		{"builtin-prompt-optimizer-key", PurposePromptOptimizer, cfg.PromptOptimizerAPIURL, cfg.PromptOptimizerAPIKey},
		{"builtin-upstream-proxy", PurposeUpstreamProxy, cfg.DefaultUpstreamSocks5Proxy, cfg.DefaultUpstreamSocks5Proxy},
		{"builtin-r2-access-key-id", PurposeR2AccessKeyID, cfg.R2EndpointURL, cfg.R2AccessKeyID},
		{"builtin-r2-secret-access-key", PurposeR2SecretKey, cfg.R2EndpointURL, cfg.R2SecretAccessKey},
		{"builtin-nodeimage-api-key", PurposeNodeImageAPIKey, "https://api.nodeimage.com", cfg.NodeImageAPIKey},
	}
}

func checkEntryBinding(e Entry, purpose SecretPurpose, targetURL string) error {
	if e.Purpose != purpose {
		return fmt.Errorf("secret_id is not permitted for this purpose")
	}
	origin, err := CanonicalOrigin(targetURL)
	if err != nil {
		return err
	}
	if e.Origin != origin {
		return fmt.Errorf("secret_id is not bound to the target origin")
	}
	return nil
}

// HasSecretID reports whether secretID exists in the registry.
func (r *Registry) HasSecretID(secretID string) bool {
	if r == nil || secretID == "" {
		return false
	}
	_, ok := r.entries[secretID]
	return ok
}

// EntryByID returns the Entry for secretID if declared in the registry.
func (r *Registry) EntryByID(secretID string) (Entry, bool) {
	if r == nil || secretID == "" {
		return Entry{}, false
	}
	e, ok := r.entries[secretID]
	return e, ok
}

// DeclaredEnvNames returns the set of environment variable names declared in SECRET_REGISTRY_JSON or bound at startup.
func (r *Registry) DeclaredEnvNames() map[string]bool {
	out := make(map[string]bool)
	if r == nil {
		return out
	}
	for envName := range r.envBindings {
		if envName != "" {
			out[envName] = true
		}
	}
	return out
}

// ValidateSecretBinding validates that secretID is permitted for purpose and targetURL's canonical origin.
func (r *Registry) ValidateSecretBinding(secretID string, purpose SecretPurpose, targetURL string) error {
	trimmed := strings.TrimSpace(secretID)
	if trimmed == "" || !r.HasSecretID(trimmed) {
		return nil
	}
	entry := r.entries[trimmed]
	return checkEntryBinding(entry, purpose, targetURL)
}

// NormalizeSecretEnvRefOrPlaintext validates a credential input as empty, ${ENV_VAR}, declared secret_id, or plaintext (if allowed).
func (r *Registry) NormalizeSecretEnvRefOrPlaintext(
	value string,
	fieldName string,
	normalizer func(string) (string, error),
) (string, error) {
	normalized := strings.TrimSpace(value)
	if normalized == "" {
		return "", nil
	}
	if IsMalformedEnvVarRef(normalized) {
		return "", fmt.Errorf("%s env ref must be formatted as ${ENV_VAR_NAME}.", fieldName)
	}
	if envName, ok := GetEnvVarRefName(normalized); ok {
		allowLegacy := r != nil && r.allowLegacyEnvRefs
		declared := r.DeclaredEnvNames()
		if !allowLegacy && !declared[envName] {
			return "", fmt.Errorf("%s references environment variable %s, which is not declared in SECRET_REGISTRY_JSON. Declare it with a purpose and origin and use its secret_id.", fieldName, envName)
		}
		return "${" + envName + "}", nil
	}
	if r != nil && r.HasSecretID(normalized) {
		if !secretIDRe.MatchString(normalized) {
			return "", fmt.Errorf("%s secret_id must be 3-128 ASCII letters, digits, dots, underscores, or hyphens", fieldName)
		}
		return normalized, nil
	}
	if r == nil || !r.allowLegacyPlaintext() {
		return "", fmt.Errorf("%s must use ${ENV_VAR_NAME} unless ALLOW_PLAINTEXT_SECRETS=true.", fieldName)
	}
	if normalizer != nil {
		return normalizer(normalized)
	}
	return normalized, nil
}

// AllowPlaintextSecrets reports whether plaintext secret storage is enabled on this registry's config.
// Note: Registry stores allowLegacyEnvRefs; check config directly when needed, or set allowPlaintextSecrets via NewRegistry.
func (r *Registry) allowLegacyPlaintext() bool {
	return r != nil && r.allowPlaintextSecrets
}

// SecretView describes the masked/source metadata of a stored secret reference.
type SecretView struct {
	Masked   string
	Has      bool
	Source   string
	EnvVar   *string
	SecretID *string
}

// ClassifySecret classifies a stored credential reference into masked/source/env_var/secret_id fields.
func (r *Registry) ClassifySecret(value string) SecretView {
	trimmed := strings.TrimSpace(value)
	if envVar, ok := GetEnvVarRefName(trimmed); ok {
		return SecretView{
			Masked: trimmed,
			Has:    true,
			Source: "env",
			EnvVar: &envVar,
		}
	}
	if trimmed != "" && r.HasSecretID(trimmed) {
		sid := trimmed
		return SecretView{
			Masked:   sid,
			Has:      true,
			Source:   "registry",
			SecretID: &sid,
		}
	}
	if trimmed != "" {
		return SecretView{
			Masked: "********",
			Has:    true,
			Source: "stored",
		}
	}
	return SecretView{
		Masked: "***",
		Has:    false,
		Source: "empty",
	}
}

// ResolveSecretReference resolves an optional secret_id, ${ENV_VAR}, or plaintext value against purpose and origin.
func (r *Registry) ResolveSecretReference(
	value string,
	purpose SecretPurpose,
	targetURL string,
	fieldName string,
) (string, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", nil
	}
	if fieldName == "" {
		fieldName = "credential"
	}

	if envName, ok := GetEnvVarRefName(raw); ok {
		if r != nil && r.allowLegacyEnvRefs {
			v := strings.TrimSpace(r.getenv(envName))
			if v == "" {
				return "", fmt.Errorf("%s environment variable %s is not set or empty.", fieldName, envName)
			}
			return v, nil
		}
		var candidates []Entry
		if r != nil {
			candidates = r.envBindings[envName]
		}
		if len(candidates) == 0 {
			return "", fmt.Errorf("%s environment variable %s is not declared in SECRET_REGISTRY_JSON. Declare it with a purpose and origin, then reference its secret_id.", fieldName, envName)
		}
		var lastErr error
		for _, entry := range candidates {
			if err := checkEntryBinding(entry, purpose, targetURL); err != nil {
				lastErr = err
				continue
			}
			val := entry.Resolve(r.getenv)
			if val != "" {
				return val, nil
			}
			lastErr = fmt.Errorf("%s environment variable %s is not set or empty.", fieldName, envName)
		}
		return "", fmt.Errorf("%s: %v", fieldName, lastErr)
	}

	if strings.Contains(raw, "${") || strings.Contains(raw, "}") {
		return "", fmt.Errorf("%s env ref must be formatted as ${ENV_VAR_NAME}.", fieldName)
	}

	if r != nil {
		if entry, ok := r.entries[raw]; ok {
			if err := checkEntryBinding(entry, purpose, targetURL); err != nil {
				return "", fmt.Errorf("%s: %v", fieldName, err)
			}
			resolved := entry.Resolve(r.getenv)
			if resolved == "" {
				return "", fmt.Errorf("%s: secret_id resolves to an empty value", fieldName)
			}
			return resolved, nil
		}
	}

	return raw, nil
}

// ActiveSecretValues returns all resolved registry secrets combined with config direct secrets.
func (r *Registry) ActiveSecretValues(cfg *config.Config) []string {
	uniq := make(map[string]struct{})
	if r != nil {
		for _, e := range r.entries {
			if v := e.Resolve(r.getenv); v != "" {
				uniq[v] = struct{}{}
			}
		}
	}
	if cfg != nil {
		for _, v := range cfg.ActiveSecretValues() {
			if v != "" {
				uniq[v] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(uniq))
	for v := range uniq {
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}
