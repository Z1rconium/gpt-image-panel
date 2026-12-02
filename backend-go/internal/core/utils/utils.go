package utils

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"
)

// UTCNow formats now as Python's datetime.now(timezone.utc).isoformat().
func UTCNow(now time.Time) string {
	return now.UTC().Format("2006-01-02T15:04:05.000000+00:00")
}

// BeijingNow formats now in Asia/Shanghai (+08:00) matching Python's beijing_now().
func BeijingNow(now time.Time) string {
	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	return now.In(loc).Format("2006-01-02T15:04:05.000000+08:00")
}

// MarshalNoEscapeHTML encodes v as compact JSON without HTML escaping (<, >, &).
func MarshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// NewCorrelationID returns a 32-char lowercase hex correlation ID matching Python uuid.uuid4().hex.
func NewCorrelationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b[:])
}
