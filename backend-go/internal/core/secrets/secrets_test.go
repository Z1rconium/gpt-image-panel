package secrets

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

type secretsGoldenFile struct {
	CanonicalOrigin []struct {
		Input     string `json:"input"`
		OK        bool   `json:"ok"`
		Canonical string `json:"canonical"`
		Error     string `json:"error"`
	} `json:"canonical_origin"`
	EnvRefParsing []struct {
		Input     string  `json:"input"`
		EnvVarRef *string `json:"env_var_ref"`
		Malformed bool    `json:"malformed"`
	} `json:"env_ref_parsing"`
	SameOriginExamples []struct {
		A    string `json:"a"`
		B    string `json:"b"`
		Same bool   `json:"same"`
	} `json:"same_origin_examples"`
}

func TestSecretsGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "secrets.json"))
	if err != nil {
		t.Fatalf("read golden secrets.json: %v", err)
	}
	var golden secretsGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse golden secrets.json: %v", err)
	}

	for _, tc := range golden.CanonicalOrigin {
		got, err := CanonicalOrigin(tc.Input)
		if tc.OK {
			if err != nil || got != tc.Canonical {
				t.Errorf("CanonicalOrigin(%q)=(%q,%v) want (%q,nil)", tc.Input, got, err, tc.Canonical)
			}
		} else if err == nil || err.Error() != tc.Error {
			t.Errorf("CanonicalOrigin(%q) err=%v want %q", tc.Input, err, tc.Error)
		}
	}

	for _, tc := range golden.EnvRefParsing {
		gotRef, ok := GetEnvVarRefName(tc.Input)
		if tc.EnvVarRef == nil {
			if ok {
				t.Errorf("GetEnvVarRefName(%q)=%q want nil", tc.Input, gotRef)
			}
		} else if !ok || gotRef != *tc.EnvVarRef {
			t.Errorf("GetEnvVarRefName(%q)=(%q,%v) want %q", tc.Input, gotRef, ok, *tc.EnvVarRef)
		}
		if gotMal := IsMalformedEnvVarRef(tc.Input); gotMal != tc.Malformed {
			t.Errorf("IsMalformedEnvVarRef(%q)=%v want %v", tc.Input, gotMal, tc.Malformed)
		}
	}

	for _, tc := range golden.SameOriginExamples {
		if got := SameOrigin(tc.A, tc.B); got != tc.Same {
			t.Errorf("SameOrigin(%q,%q)=%v want %v", tc.A, tc.B, got, tc.Same)
		}
	}
}

func TestRegistryPurposeAndOriginBinding(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		SecretRegistryJSON: `{"my-nodeimage":{"purpose":"nodeimage_api_key","origin":"https://api.nodeimage.com","env":"NI_SECRET"}}`,
	}
	env := map[string]string{"NI_SECRET": "ni_live_secret_123"}
	reg, err := NewRegistry(cfg, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	if got, err := reg.ResolveSecretReference("my-nodeimage", PurposeNodeImageAPIKey, "https://api.nodeimage.com/api/upload", "NodeImage API key"); err != nil || got != "ni_live_secret_123" {
		t.Fatalf("ResolveSecretReference ok=(%q,%v)", got, err)
	}
	if _, err := reg.ResolveSecretReference("my-nodeimage", PurposeUpstreamAPI, "https://api.nodeimage.com", "NodeImage API key"); err == nil {
		t.Fatal("expected purpose mismatch error")
	}
	if _, err := reg.ResolveSecretReference("my-nodeimage", PurposeNodeImageAPIKey, "https://evil.example.com", "NodeImage API key"); err == nil {
		t.Fatal("expected origin mismatch error")
	}
	if _, err := reg.ResolveSecretReference("${UNDECLARED_ENV}", PurposeNodeImageAPIKey, "https://api.nodeimage.com", "NodeImage API key"); err == nil {
		t.Fatal("expected undeclared env ref error in strict mode")
	}
}
