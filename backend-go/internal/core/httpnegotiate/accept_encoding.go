// Package httpnegotiate provides shared HTTP request-header negotiation
// helpers. The gzip middleware and the static router previously parsed
// Accept-Encoding independently — one as a substring check, one with its own
// quality parser — and disagreed on corner cases (P2-3).
package httpnegotiate

import (
	"strconv"
	"strings"
)

// AcceptableEncodings parses an Accept-Encoding header and reports whether br
// and gzip are acceptable. Encoding tokens are case-insensitive, x-gzip is an
// alias of gzip, quality values (q=0..1) are honored, and an explicit
// encoding always overrides the `*` wildcard regardless of order
// (`gzip;q=0, *` and `*, gzip;q=0` both refuse gzip). An invalid or
// out-of-range q value disables the encoding like q=0.
func AcceptableEncodings(header string) (br, gzip bool) {
	wildcardQ := -1.0 // -1: no wildcard part
	explicitBrQ := -1.0
	explicitGzipQ := -1.0

	for rest := header; rest != ""; {
		var part string
		if idx := strings.IndexByte(rest, ','); idx >= 0 {
			part, rest = rest[:idx], rest[idx+1:]
		} else {
			part, rest = rest, ""
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc, params := part, ""
		hasParams := false
		if idx := strings.IndexByte(part, ';'); idx >= 0 {
			enc, params, hasParams = part[:idx], part[idx+1:], true
		}
		enc = strings.ToLower(strings.TrimSpace(enc))
		q := 1.0
		if hasParams {
			for {
				var param string
				if idx := strings.IndexByte(params, ';'); idx >= 0 {
					param, params = params[:idx], params[idx+1:]
				} else {
					param, params = params, ""
				}
				if k, v, ok := strings.Cut(strings.TrimSpace(param), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
					if err != nil || parsed < 0 || parsed > 1 {
						// Malformed or out-of-range q: the encoding is not
						// accepted, matching RFC 7231's treatment of
						// impossible quality values.
						q = 0
					} else {
						q = parsed
					}
				}
				if params == "" {
					break
				}
			}
		}
		switch enc {
		case "br":
			explicitBrQ = q
		case "gzip", "x-gzip":
			explicitGzipQ = q
		case "*":
			wildcardQ = q
		}
	}

	accept := func(explicit, wildcard float64) bool {
		if explicit >= 0 {
			return explicit > 0
		}
		if wildcard >= 0 {
			return wildcard > 0
		}
		return false
	}
	return accept(explicitBrQ, wildcardQ), accept(explicitGzipQ, wildcardQ)
}
