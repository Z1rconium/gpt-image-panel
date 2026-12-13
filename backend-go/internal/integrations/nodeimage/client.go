package nodeimage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

const (
	DefaultAPIURL        = "https://api.nodeimage.com"
	DefaultUploadURL     = "https://api.nodeimage.com/api/upload"
	MaxResponseBytes     = 2 * 1024 * 1024
	MaxAttempts          = 2
	RetryBackoff         = 200 * time.Millisecond
	DefaultUploadTimeout = 120 * time.Second
)

// ConfigurationError indicates NodeImage is disabled or misconfigured.
type ConfigurationError struct{ Message string }

func (e *ConfigurationError) Error() string { return e.Message }

// AuthError indicates NodeImage rejected the configured API key.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return e.Message }

// UploadError indicates a non-auth upload failure from NodeImage.
type UploadError struct {
	Message   string
	Transient bool
}

func (e *UploadError) Error() string { return e.Message }

// EffectiveSettings holds resolved runtime enablement and API key.
type EffectiveSettings struct {
	Enabled bool
	APIKey  string
}

// UploadResult holds the public image URL and formatted Markdown link.
type UploadResult struct {
	URL      string
	Markdown string
}

// Client uploads gallery images to NodeImage using SSRF-safe transport.
type Client struct {
	uploadURL  string
	httpClient *http.Client
}

// NewClient constructs a NodeImage client with optional custom URL/HTTPClient (used in tests).
func NewClient(uploadURL string, httpClient *http.Client) *Client {
	u := strings.TrimSpace(uploadURL)
	if u == "" {
		u = DefaultUploadURL
	}
	hc := httpClient
	if hc == nil {
		tr := httpx.NewSafeTransport(httpx.TransportOptions{MaxConnsPerHost: 16})
		hc = &http.Client{
			Transport: tr,
			Timeout:   DefaultUploadTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{uploadURL: u, httpClient: hc}
}

// ResolveSettings resolves and validates NodeImage settings and API key secret references.
func ResolveSettings(cfg *config.Config, settings settingsschema.NodeImageSettings, requireEnabled bool) (EffectiveSettings, error) {
	enabled := settings.Enabled
	rawKey := strings.TrimSpace(settings.APIKey)
	if requireEnabled && !enabled {
		return EffectiveSettings{}, &ConfigurationError{Message: "NodeImage upload is disabled."}
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	apiKey, err := reg.ResolveSecretReference(rawKey, secrets.PurposeNodeImageAPIKey, DefaultAPIURL, "NodeImage API key")
	if err != nil {
		return EffectiveSettings{}, &ConfigurationError{Message: err.Error()}
	}
	if apiKey == "" {
		return EffectiveSettings{}, &ConfigurationError{Message: "NodeImage API key is not configured."}
	}
	return EffectiveSettings{Enabled: enabled, APIKey: apiKey}, nil
}

func isAuthErrorMessage(message string) bool {
	low := strings.ToLower(message)
	return strings.Contains(low, "unauthorized") || strings.Contains(low, "invalid api key")
}

func markdownEscapeAlt(value string) string {
	s := value
	if s == "" {
		s = "image.png"
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	for _, ch := range "`*_[]()<>" {
		s = strings.ReplaceAll(s, string(ch), `\`+string(ch))
	}
	return s
}

// upperHex maps a nibble to its uppercase ASCII hex digit.
const upperHex = "0123456789ABCDEF"

func quotePreservingRFC2396(raw string) string {
	// Match Python urllib.parse.quote(direct, safe=":/?#[]@!$&'*+,;=%-._~")
	const safe = ":/?#[]@!$&'*+,;=%-._~"
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if isAlphaNum || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

// MarkdownForDirectURL formats the markdown image snippet matching backend/app/integrations/nodeimage/client.py.
func MarkdownForDirectURL(directURL, filename string) string {
	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." {
		safeName = "image.png"
	}
	alt := markdownEscapeAlt(safeName)
	return fmt.Sprintf("![%s](%s)", alt, quotePreservingRFC2396(directURL))
}

func validateDirectURL(raw string) (string, error) {
	direct := strings.TrimSpace(raw)
	parsed, err := url.Parse(direct)
	if err != nil {
		return "", &UploadError{Message: "NodeImage returned an invalid direct link."}
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Hostname() == "" {
		return "", &UploadError{Message: "NodeImage returned an invalid direct link."}
	}
	return direct, nil
}

func extractErrorText(payload map[string]any, status int, apiKey string) string {
	var errVal string
	if e, ok := payload["error"]; ok && e != nil {
		switch t := e.(type) {
		case map[string]any:
			if m, ok := t["message"].(string); ok && m != "" {
				errVal = m
			} else if d, ok := t["detail"].(string); ok && d != "" {
				errVal = d
			}
		case string:
			errVal = t
		default:
			errVal = fmt.Sprint(t)
		}
	}
	if errVal == "" {
		if m, ok := payload["message"].(string); ok && m != "" {
			errVal = m
		}
	}
	if errVal == "" {
		errVal = fmt.Sprintf("NodeImage returned HTTP %d", status)
	}
	msg := strings.TrimSpace(errVal)
	if apiKey != "" {
		msg = strings.ReplaceAll(msg, apiKey, "[REDACTED]")
	}
	msg = redaction.RedactSensitiveText(msg, apiKey)
	msg = utils.ClipRunes(msg, 500)
	return msg
}

// filenameEscapeReplacer escapes Content-Disposition filename quoting; a
// package-level replacer avoids rebuilding it per upload.
var filenameEscapeReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func (c *Client) uploadOnce(ctx context.Context, filePath, safeFilename string, eff EffectiveSettings) (UploadResult, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return UploadResult{}, err
	}
	defer func() { _ = f.Close() }()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	errCh := make(chan error, 1)
	go func() {
		var writeErr error
		defer func() {
			_ = mw.Close()
			if writeErr != nil {
				_ = pw.CloseWithError(writeErr)
			} else {
				_ = pw.Close()
			}
			errCh <- writeErr
		}()
		h := make(textproto.MIMEHeader)
		escapedName := filenameEscapeReplacer.Replace(safeFilename)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="%s"`, escapedName))
		h.Set("Content-Type", media.ImageContentTypeForFilename(safeFilename))
		part, err := mw.CreatePart(h)
		if err != nil {
			writeErr = err
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			writeErr = err
			return
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.uploadURL, pr)
	if err != nil {
		_ = pr.Close()
		<-errCh
		return UploadResult{}, &UploadError{Message: "NodeImage upload request failed."}
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-API-Key", eff.APIKey)

	resp, err := c.httpClient.Do(req)
	pipeErr := <-errCh
	if err != nil {
		return UploadResult{}, &UploadError{Message: "NodeImage upload request failed.", Transient: true}
	}
	defer func() { _ = resp.Body.Close() }()
	if pipeErr != nil {
		return UploadResult{}, &UploadError{Message: "Image file could not be read"}
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return UploadResult{}, &AuthError{Message: "NodeImage API key was rejected."}
	}

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if readErr != nil {
		return UploadResult{}, &UploadError{
			Message:   "NodeImage returned an unreadable response.",
			Transient: resp.StatusCode >= 500,
		}
	}
	if len(raw) > MaxResponseBytes {
		return UploadResult{}, &UploadError{Message: "NodeImage response was too large."}
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return UploadResult{}, &UploadError{
			Message:   "NodeImage returned an invalid JSON response.",
			Transient: resp.StatusCode >= 500,
		}
	}

	msg := extractErrorText(payload, resp.StatusCode, eff.APIKey)
	if resp.StatusCode >= 500 {
		return UploadResult{}, &UploadError{Message: msg, Transient: true}
	}
	if isAuthErrorMessage(msg) {
		return UploadResult{}, &AuthError{Message: "NodeImage API key was rejected."}
	}
	if successVal, ok := payload["success"].(bool); resp.StatusCode >= 400 || (ok && !successVal) {
		return UploadResult{}, &UploadError{Message: msg}
	}

	links, ok := payload["links"].(map[string]any)
	if !ok || links == nil {
		return UploadResult{}, &UploadError{Message: "NodeImage response did not include upload links."}
	}
	directRaw, _ := links["direct"].(string)
	direct, err := validateDirectURL(directRaw)
	if err != nil {
		return UploadResult{}, err
	}
	return UploadResult{
		URL:      direct,
		Markdown: MarkdownForDirectURL(direct, safeFilename),
	}, nil
}

// UploadImageFile uploads filePath to NodeImage with bounded transient retries.
func (c *Client) UploadImageFile(ctx context.Context, filePath, filename string, eff EffectiveSettings) (UploadResult, error) {
	if !eff.Enabled {
		return UploadResult{}, &ConfigurationError{Message: "NodeImage upload is disabled."}
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return UploadResult{}, err
	}
	if info.Size() <= 0 {
		return UploadResult{}, &UploadError{Message: "Image file is empty."}
	}
	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." {
		safeName = "image.png"
	}

	for attempt := 1; ; attempt++ {
		res, err := c.uploadOnce(ctx, filePath, safeName, eff)
		if err == nil {
			return res, nil
		}
		var uerr *UploadError
		if errors.As(err, &uerr) && uerr.Transient && attempt < MaxAttempts {
			timer := time.NewTimer(RetryBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return UploadResult{}, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return UploadResult{}, err
	}
}
