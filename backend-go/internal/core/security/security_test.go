package security

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type goldenSecurity struct {
	AccessKey     string `json:"access_key"`
	ClientIPCases []struct {
		DirectIP      string `json:"direct_ip"`
		ResolvedIP    string `json:"resolved_ip"`
		XForwardedFor string `json:"x_forwarded_for"`
		XRealIP       string `json:"x_real_ip"`
	} `json:"client_ip_cases"`
	ExpiresAt    string `json:"expires_at"`
	FrozenEpoch  int64  `json:"frozen_epoch"`
	IPAllowCases []struct {
		Allowed bool   `json:"allowed"`
		IP      string `json:"ip"`
	} `json:"ip_allow_cases"`
	IPAllowlist     string `json:"ip_allowlist"`
	SessionMinutes  int    `json:"session_minutes"`
	Token           string `json:"token"`
	TrustedProxyIPs string `json:"trusted_proxy_ips"`
	VerifyExpired   bool   `json:"verify_expired"`
	VerifyTampered  bool   `json:"verify_tampered"`
	VerifyValidISO  string `json:"verify_valid_iso"`
	VerifyWrongKey  bool   `json:"verify_wrong_key"`
}

func TestSecurityGolden(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "security.json"))
	if err != nil {
		t.Fatalf("read golden security.json: %v", err)
	}
	var g goldenSecurity
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}

	now := time.Unix(g.FrozenEpoch, 0).UTC()
	tok, exp, err := CreateAccessToken(g.AccessKey, g.SessionMinutes, now)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	if tok != g.Token {
		t.Errorf("token=%q want %q", tok, g.Token)
	}
	if gotISO := exp.Format("2006-01-02T15:04:05+00:00"); gotISO != g.ExpiresAt {
		t.Errorf("expires_at=%q want %q", gotISO, g.ExpiresAt)
	}

	verifiedExp, ok := VerifyAccessToken(g.AccessKey, g.Token, now)
	if !ok {
		t.Fatal("VerifyAccessToken expected ok=true")
	}
	if gotISO := verifiedExp.Format("2006-01-02T15:04:05+00:00"); gotISO != g.VerifyValidISO {
		t.Errorf("verify_valid_iso=%q want %q", gotISO, g.VerifyValidISO)
	}

	if _, ok := VerifyAccessToken(g.AccessKey, g.Token+"x", now); ok != g.VerifyTampered {
		t.Errorf("tampered verify=%v want %v", ok, g.VerifyTampered)
	}
	if _, ok := VerifyAccessToken("wrong-key", g.Token, now); ok != g.VerifyWrongKey {
		t.Errorf("wrong-key verify=%v want %v", ok, g.VerifyWrongKey)
	}
	afterExpiry := exp.Add(time.Second)
	if _, ok := VerifyAccessToken(g.AccessKey, g.Token, afterExpiry); ok != g.VerifyExpired {
		t.Errorf("expired verify=%v want %v", ok, g.VerifyExpired)
	}

	networks := ParseTrustedProxyNetworks(g.TrustedProxyIPs)
	for _, tc := range g.ClientIPCases {
		got := ResolveClientIP(tc.DirectIP, tc.XForwardedFor, tc.XRealIP, true, networks)
		if got != tc.ResolvedIP {
			t.Errorf("ResolveClientIP(%q, %q, %q)=%q want %q", tc.DirectIP, tc.XForwardedFor, tc.XRealIP, got, tc.ResolvedIP)
		}
	}

	for _, tc := range g.IPAllowCases {
		if got := IsIPAllowed(tc.IP, g.IPAllowlist); got != tc.Allowed {
			t.Errorf("IsIPAllowed(%q)=%v want %v", tc.IP, got, tc.Allowed)
		}
	}
}
