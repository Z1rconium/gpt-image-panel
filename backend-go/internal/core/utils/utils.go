package utils

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

type marshalState struct {
	buf *bytes.Buffer
	enc *json.Encoder
}

// marshalPool recycles the encoder+buffer pair used by every API JSON
// response; SetEscapeHTML(false) is configured once per pooled encoder.
var marshalPool = sync.Pool{
	New: func() any {
		buf := &bytes.Buffer{}
		enc := json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		return &marshalState{buf: buf, enc: enc}
	},
}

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
	st := marshalPool.Get().(*marshalState)
	st.buf.Reset()
	err := st.enc.Encode(v)
	b := st.buf.Bytes()
	if err != nil {
		marshalPool.Put(st)
		return nil, err
	}
	// Encoder.Encode appends a trailing newline; the wire format is compact JSON.
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
	}
	out := make([]byte, len(b))
	copy(out, b)
	marshalPool.Put(st)
	return out, nil
}

// ClipRunes truncates s to at most maxRunes runes without cutting a UTF-8
// sequence in half (byte slicing can produce invalid UTF-8 error text).
func ClipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// NewCorrelationID returns a 32-char lowercase hex correlation ID matching Python uuid.uuid4().hex.
func NewCorrelationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b[:])
}
