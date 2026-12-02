package validators

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type goldenValidators struct {
	IsPrivateIP []struct {
		IP      string `json:"ip"`
		Private bool   `json:"private"`
	} `json:"is_private_ip"`
	NormalizeSocks5ProxyURL []struct {
		Input string `json:"input"`
		OK    bool   `json:"ok"`
		Value string `json:"value"`
		Error string `json:"error"`
	} `json:"normalize_socks5_proxy_url"`
	NormalizeWebhookURL []struct {
		Input string `json:"input"`
		OK    bool   `json:"ok"`
		Value string `json:"value"`
		Error string `json:"error"`
	} `json:"normalize_webhook_url"`
	SplitAllowlist []struct {
		Input  string   `json:"input"`
		Output []string `json:"output"`
	} `json:"split_allowlist"`
}

func TestValidatorsGolden(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "validators.json"))
	if err != nil {
		t.Fatalf("read golden validators.json: %v", err)
	}
	var g goldenValidators
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}

	for _, tc := range g.IsPrivateIP {
		if got := IsPrivateIP(tc.IP); got != tc.Private {
			t.Errorf("IsPrivateIP(%q)=%v want %v", tc.IP, got, tc.Private)
		}
	}

	for _, tc := range g.NormalizeSocks5ProxyURL {
		got, err := NormalizeSocks5ProxyURL(tc.Input)
		if tc.OK {
			if err != nil || got != tc.Value {
				t.Errorf("NormalizeSocks5ProxyURL(%q)=(%q,%v) want (%q,nil)", tc.Input, got, err, tc.Value)
			}
		} else if err == nil || err.Error() != tc.Error {
			t.Errorf("NormalizeSocks5ProxyURL(%q) err=%v want %q", tc.Input, err, tc.Error)
		}
	}

	for _, tc := range g.NormalizeWebhookURL {
		got, err := NormalizeWebhookURL(tc.Input)
		if tc.OK {
			if err != nil || got != tc.Value {
				t.Errorf("NormalizeWebhookURL(%q)=(%q,%v) want (%q,nil)", tc.Input, got, err, tc.Value)
			}
		} else if err == nil || err.Error() != tc.Error {
			t.Errorf("NormalizeWebhookURL(%q) err=%v want %q", tc.Input, err, tc.Error)
		}
	}

	for _, tc := range g.SplitAllowlist {
		got := SplitAllowlist(tc.Input, ",;")
		if !slices.Equal(got, tc.Output) {
			t.Errorf("SplitAllowlist(%q)=%#v want %#v", tc.Input, got, tc.Output)
		}
	}
}

func TestNormalizeAndValidateR2EndpointURL(t *testing.T) {
	t.Parallel()

	if got, err := NormalizeR2EndpointURL(" https://Account.r2.cloudflarestorage.com/ "); err != nil || got != "https://account.r2.cloudflarestorage.com" {
		t.Fatalf("NormalizeR2EndpointURL got (%q, %v)", got, err)
	}
	if got, err := NormalizeR2EndpointURL(""); err != nil || got != "" {
		t.Fatalf("NormalizeR2EndpointURL empty got (%q, %v)", got, err)
	}
	if _, err := NormalizeR2EndpointURL("https://127.0.0.1"); err == nil {
		t.Fatal("expected IP endpoint to fail")
	}
	err := ValidateR2EndpointURL(context.Background(), "https://r2.example.com", true, func(context.Context, string) ([]string, error) {
		return []string{"10.0.0.5"}, nil
	})
	if err == nil {
		t.Fatal("expected private IP resolution to fail")
	}
}
