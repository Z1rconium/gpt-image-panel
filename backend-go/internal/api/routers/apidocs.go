package routers

import (
	_ "embed"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
)

//go:embed openapi.json
var openAPIDocument string

func (s *StaticHandler) OpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "openapi.json", time.Time{}, strings.NewReader(openAPIDocument))
}

func (s *StaticHandler) SwaggerUI(w http.ResponseWriter, r *http.Request) {
	serveAPIDoc(w, r, "GPT Image Panel - Swagger UI", `
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css">
</head><body><div id="swagger-ui"></div>
<script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>
window.ui = SwaggerUIBundle({
  url: "/openapi.json",
  dom_id: "#swagger-ui",
  deepLinking: true,
  validatorUrl: null,
  oauth2RedirectUrl: location.origin + "/docs/oauth2-redirect",
  presets: [SwaggerUIBundle.presets.apis]
});
</script>`)
}

func (s *StaticHandler) ReDoc(w http.ResponseWriter, r *http.Request) {
	serveAPIDoc(w, r, "GPT Image Panel - ReDoc", `
</head><body><redoc spec-url="/openapi.json" disable-google-font></redoc>
<script src="https://cdn.jsdelivr.net/npm/redoc@2/bundles/redoc.standalone.js"></script>`)
}

func (s *StaticHandler) SwaggerOAuthRedirect(w http.ResponseWriter, r *http.Request) {
	serveAPIDoc(w, r, "Swagger UI: OAuth2 Redirect", `
</head><body><script>
const flow = window.opener?.swaggerUIRedirectOauth2;
if (flow) {
  const params = Object.fromEntries(new URLSearchParams(location.search.slice(1) || location.hash.slice(1)));
  const valid = params.state === flow.state;
  if (!valid || params.error) {
    flow.errCb({authId: flow.auth.name, source: "auth", level: "error",
                message: params.error_description || params.error || "OAuth state did not match"});
  } else if (params.code) {
    flow.auth.code = params.code;
    delete flow.state;
    flow.callback({auth: flow.auth, redirectUrl: flow.redirectUrl});
  } else {
    flow.callback({auth: flow.auth, token: params, isValid: valid, redirectUrl: flow.redirectUrl});
  }
  window.close();
}
</script>`)
}

func serveAPIDoc(w http.ResponseWriter, r *http.Request, title, body string) {
	nonce, err := middleware.NewScriptNonce()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'; "+
		"script-src 'nonce-"+nonce+"'; style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; "+
		"img-src 'self' data:; connect-src 'self'")
	header.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		html := `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>` +
			title + "</title>" + body + "</body></html>"
		_, _ = io.WriteString(w, middleware.AddScriptNonce(html, nonce))
	}
}
