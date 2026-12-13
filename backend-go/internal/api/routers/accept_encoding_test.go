package routers

import (
	"strconv"
	"strings"
	"testing"
)

// parseAcceptedEncodingsReference is the pre-optimization implementation, kept
// as the oracle for the single-pass parser.
func parseAcceptedEncodingsReference(header string) (br, gzip bool) {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc, params, hasParams := strings.Cut(part, ";")
		enc = strings.ToLower(strings.TrimSpace(enc))
		q := 1.0
		if hasParams {
			for _, param := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok || strings.ToLower(strings.TrimSpace(k)) != "q" {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil {
					q = 0
				} else {
					q = parsed
				}
			}
		}
		if q <= 0 {
			continue
		}
		switch enc {
		case "br":
			br = true
		case "gzip":
			gzip = true
		}
	}
	return br, gzip
}

func TestParseAcceptedEncodingsMatchesReference(t *testing.T) {
	t.Parallel()

	headers := []string{
		"",
		"gzip",
		"br",
		"gzip, deflate, br",
		"gzip;q=1.0, br;q=0.8",
		"gzip;q=0, br",
		"br;q=0",
		"GZIP;Q=0.5",
		"br ; q = 0.1 , gzip ; q = 0.9",
		"br;q=abc, gzip",
		"br;q=, gzip",
		"br;,gzip",
		"br;;q=0.2;gzip",
		" , , br , ",
		"br;level=9;q=0.7",
		"gzip;Q=0.0",
		"deflate",
		"br;q=0.5;q=0",
	}
	for _, h := range headers {
		wantBR, wantGZ := parseAcceptedEncodingsReference(h)
		gotBR, gotGZ := parseAcceptedEncodings(h)
		if gotBR != wantBR || gotGZ != wantGZ {
			t.Fatalf("header %q: got (br=%v gzip=%v), want (br=%v gzip=%v)", h, gotBR, gotGZ, wantBR, wantGZ)
		}
	}
}

// TestParseAcceptedEncodingsWildcard asserts the shared parser's wildcard and
// quality semantics: an explicit encoding always overrides `*` regardless of
// order, x-gzip aliases gzip, and out-of-range q values refuse.
func TestParseAcceptedEncodingsWildcard(t *testing.T) {
	t.Parallel()

	cases := []struct {
		header   string
		wantBR   bool
		wantGzip bool
	}{
		{"*", true, true},
		{"*;q=0.1", true, true},
		{"*;q=0", false, false},
		{"gzip;q=0, *", true, false},
		{"*, gzip;q=0", true, false},
		{"br;q=0, *", false, true},
		{"*;q=0, gzip", false, true},
		{"x-gzip", false, true},
		{"X-GZIP", false, true},
		{"identity;q=0.5, *;q=0.1", true, true},
		{"gzip;q=1.5", false, false},
		{"gzip;q=-1", false, false},
	}
	for _, tc := range cases {
		gotBR, gotGZ := parseAcceptedEncodings(tc.header)
		if gotBR != tc.wantBR || gotGZ != tc.wantGzip {
			t.Fatalf("header %q: got (br=%v gzip=%v), want (br=%v gzip=%v)", tc.header, gotBR, gotGZ, tc.wantBR, tc.wantGzip)
		}
	}
}
