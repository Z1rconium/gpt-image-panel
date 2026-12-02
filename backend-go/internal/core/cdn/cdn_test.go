package cdn

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestSignedMediaURL(t *testing.T) {
	t.Parallel()

	secret := strings.Repeat("s", 32)
	now := time.Unix(1700000000, 0).UTC()

	got, err := SignedMediaURL("https://cdn.example.com/media/", "my image.png", secret, 300, now)
	if err != nil {
		t.Fatalf("SignedMediaURL failed: %v", err)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("/media/my%20image.png\n1700000300"))
	wantSig := hex.EncodeToString(mac.Sum(nil))
	want := "https://cdn.example.com/media/my%20image.png?exp=1700000300&sig=" + wantSig
	if got != want {
		t.Fatalf("SignedMediaURL mismatch:\n got: %s\nwant: %s", got, want)
	}

	if _, err := SignedMediaURL("http://cdn.example.com", "a.png", secret, 300, now); err == nil {
		t.Fatal("expected http base URL to fail")
	}
	if _, err := SignedMediaURL("https://cdn.example.com", "a.png", "short", 300, now); err == nil {
		t.Fatal("expected short secret to fail")
	}
}
