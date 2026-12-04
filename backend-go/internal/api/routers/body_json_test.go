package routers

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

// failingReader fails the test if the handler reads the request body: the
// buffered-body path must never touch r.Body.
type failingReader struct{ t *testing.T }

func (f failingReader) Read([]byte) (int, error) {
	f.t.Helper()
	f.t.Error("readJSONBody read r.Body although a buffered body was available")
	return 0, errors.New("stop")
}

func TestReadJSONBodyReusesBufferedBody(t *testing.T) {
	t.Parallel()

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	stores := config.NewStore(cfg)

	cases := []struct {
		name       string
		buffered   string
		wantOK     bool
		wantCode   int
		wantDetail string
	}{
		{name: "valid", buffered: `{"api_url":"https://x.test/v1"}`, wantOK: true},
		{name: "empty", buffered: "", wantOK: true},
		{name: "invalid json", buffered: `{"api_url":`, wantCode: http.StatusUnprocessableEntity, wantDetail: "JSON decode error"},
		{name: "invalid utf8", buffered: "{\"prompt\":\"\xff\"}", wantCode: http.StatusBadRequest, wantDetail: "There was an error parsing the body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/settings", io.NopCloser(failingReader{t: t}))
			r.Header.Set("Content-Type", "application/json")
			r = r.WithContext(middleware.WithBufferedJSONBody(r.Context(), []byte(tc.buffered)))
			rec := httptest.NewRecorder()

			raw, ok := readJSONBody(rec, r, stores)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v (code=%d body=%s)", ok, tc.wantOK, rec.Code, rec.Body.String())
			}
			if tc.wantOK {
				if string(raw) != tc.buffered {
					t.Fatalf("raw=%q want %q", raw, tc.buffered)
				}
				return
			}
			if rec.Code != tc.wantCode {
				t.Fatalf("code=%d want %d (body=%s)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantDetail) {
				t.Fatalf("body %q missing %q", rec.Body.String(), tc.wantDetail)
			}
		})
	}
}
