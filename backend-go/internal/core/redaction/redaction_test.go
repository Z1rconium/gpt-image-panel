package redaction

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type goldenRedaction struct {
	MaskSocks5ProxyURL []struct {
		Input  string `json:"input"`
		Output string `json:"output"`
	} `json:"mask_socks5_proxy_url"`
	MaskURL []struct {
		Input          string `json:"input"`
		MaskURLDefault string `json:"mask_url_default"`
		RedactURL      string `json:"redact_url"`
	} `json:"mask_url"`
	MaskWebhookURL []struct {
		Input  string `json:"input"`
		Output string `json:"output"`
	} `json:"mask_webhook_url"`
	RedactSensitiveText []struct {
		Input        string   `json:"input"`
		Output       string   `json:"output"`
		SecretValues []string `json:"secret_values"`
	} `json:"redact_sensitive_text"`
}

func TestRedactionGolden(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "redaction.json"))
	if err != nil {
		t.Fatalf("read golden redaction.json: %v", err)
	}
	var g goldenRedaction
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}

	for _, tc := range g.MaskSocks5ProxyURL {
		if got := MaskSocks5ProxyURL(tc.Input); got != tc.Output {
			t.Errorf("MaskSocks5ProxyURL(%q)=%q want %q", tc.Input, got, tc.Output)
		}
	}

	for _, tc := range g.MaskURL {
		if tc.MaskURLDefault != "" {
			if got := MaskURL(tc.Input, "[REDACTED]", "[REDACTED_URL]", true, false); got != tc.MaskURLDefault {
				t.Errorf("MaskURL(%q)=%q want %q", tc.Input, got, tc.MaskURLDefault)
			}
		}
		if got := RedactURL(tc.Input); got != tc.RedactURL {
			t.Errorf("RedactURL(%q)=%q want %q", tc.Input, got, tc.RedactURL)
		}
	}

	for _, tc := range g.MaskWebhookURL {
		if got := MaskWebhookURL(tc.Input); got != tc.Output {
			t.Errorf("MaskWebhookURL(%q)=%q want %q", tc.Input, got, tc.Output)
		}
	}

	for _, tc := range g.RedactSensitiveText {
		if got := RedactSensitiveText(tc.Input, tc.SecretValues...); got != tc.Output {
			t.Errorf("RedactSensitiveText(%q)=%q want %q", tc.Input, got, tc.Output)
		}
	}
}
