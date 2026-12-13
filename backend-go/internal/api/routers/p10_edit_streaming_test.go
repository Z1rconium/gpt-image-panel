package routers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func writeMultipartImagePart(t *testing.T, mw *multipart.Writer, field, filename, contentType string, body []byte) {
	t.Helper()
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	h.Set("Content-Type", contentType)
	pw, err := mw.CreatePart(h)
	if err != nil {
		t.Fatalf("create part %s: %v", field, err)
	}
	if _, err := pw.Write(body); err != nil {
		t.Fatalf("write part %s: %v", field, err)
	}
}

// makeSizedTestPNGForRouters encodes a w x h PNG with distinct pixel values
// and a half-transparent left half, so it passes mask alpha validation.
func makeSizedTestPNGForRouters(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if x < w/2 {
				a = 0
			}
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 5), B: 90, A: a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// loadExifOrientationJPEG returns the golden JPEG with the requested EXIF
// orientation plus its raw and upright sizes.
func loadExifOrientationJPEG(t *testing.T, orientation int) ([]byte, [2]int, [2]int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "exif_orientation.json"))
	if err != nil {
		t.Fatalf("read exif golden: %v", err)
	}
	var golden struct {
		Cases []struct {
			Orientation int    `json:"orientation"`
			JPEGB64     string `json:"jpeg_b64"`
			RawSize     [2]int `json:"raw_size"`
			UprightSize [2]int `json:"upright_size"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse exif golden: %v", err)
	}
	for _, c := range golden.Cases {
		if c.Orientation == orientation {
			jpeg, err := base64.StdEncoding.DecodeString(c.JPEGB64)
			if err != nil {
				t.Fatalf("decode jpeg b64: %v", err)
			}
			return jpeg, c.RawSize, c.UprightSize
		}
	}
	t.Fatalf("orientation %d missing from golden file", orientation)
	return nil, [2]int{}, [2]int{}
}

// blockingUploadBody is a request body fed chunk-by-chunk by the test; reads
// block until the next chunk or the context is cancelled, mimicking a client
// that stalls mid-upload.
type blockingUploadBody struct {
	ctx    context.Context
	chunks chan []byte
	closed chan struct{}
}

func newBlockingUploadBody(ctx context.Context) *blockingUploadBody {
	return &blockingUploadBody{ctx: ctx, chunks: make(chan []byte), closed: make(chan struct{})}
}

func (b *blockingUploadBody) push(chunk []byte) {
	select {
	case b.chunks <- chunk:
	case <-b.closed:
	}
}

func (b *blockingUploadBody) Read(p []byte) (int, error) {
	select {
	case chunk, ok := <-b.chunks:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, chunk), nil
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-b.closed:
		return 0, io.ErrClosedPipe
	}
}

func (b *blockingUploadBody) closeWrite() {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
}

// TestEditUploadOverBudgetRejected413 streams a multipart body larger than the
// staging budget without a Content-Length: the upload must be rejected with 413
// mid-stream, the staged temp file must never exceed the cap, and no staged
// file or reservation may survive the response.
func TestEditUploadOverBudgetRejected413(t *testing.T) {
	t.Parallel()
	cfgStore, database, _, _, jobsSvc, _, editsH, _ := newP4RouterHarness(t)
	cfg := cfgStore.Load().Clone()
	cfg.MaxPendingEditSourceMB = 1 // 1 MiB staging budget
	cfgStore.Swap(cfg)
	stagingDir := jobsSvc.EditSourcesTempDir()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const chunkBytes = 64 * 1024
	const totalChunks = 64 // 4 MiB body against a 1 MiB budget

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	written := make(chan int64, 1)
	go func() {
		var n int64
		defer func() { written <- n }()
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="image"; filename="big.png"`)
		h.Set("Content-Type", "image/png")
		part, err := mw.CreatePart(h)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		chunk := bytes.Repeat([]byte{0xA5}, chunkBytes)
		for i := 0; i < totalChunks; i++ {
			if _, err := part.Write(chunk); err != nil {
				return
			}
			n += int64(len(chunk))
		}
		_ = mw.Close()
		_ = pw.Close()
	}()

	req := httptest.NewRequest(http.MethodPost, "/api/edits", pr)
	req.ContentLength = -1 // chunked: the reservation must grow while streaming
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()

	// Track the largest staged file observed while the request is in flight.
	stopPolling := make(chan struct{})
	pollDone := make(chan struct{})
	var maxStaged int64
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-stopPolling:
				return
			default:
			}
			if entries, err := os.ReadDir(stagingDir); err == nil {
				for _, e := range entries {
					if info, ierr := e.Info(); ierr == nil && info.Size() > maxStaged {
						maxStaged = info.Size()
					}
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()

	editsH.EditImage(rec, req)
	close(stopPolling)
	<-pollDone
	_ = pw.CloseWithError(nil) // unblock the writer goroutine
	wroteBeforeAbort := <-written

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s, want 413", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Request body too large") {
		t.Fatalf("body = %s, want the body-limit detail", rec.Body.String())
	}
	if wroteBeforeAbort >= totalChunks*chunkBytes {
		t.Fatalf("handler consumed the full body before rejecting: wrote %d bytes", wroteBeforeAbort)
	}
	if maxStaged > 1024*1024 {
		t.Fatalf("staged file grew to %d bytes, exceeding the 1 MiB cap", maxStaged)
	}
	if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
		t.Fatalf("staging residue after rejection: %d entries", len(entries))
	}
	var rows int64
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM edit_source_reservations`).Scan(&rows)
	}); err != nil {
		t.Fatalf("count reservations: %v", err)
	}
	if rows != 0 {
		t.Fatalf("%d reservation rows survived the rejection", rows)
	}
}

// TestEditUploadOverBudgetContentLengthRejected413 verifies the early path: a
// declared body that can never fit the staging budget is refused before any
// byte is staged.
func TestEditUploadOverBudgetContentLengthRejected413(t *testing.T) {
	t.Parallel()
	cfgStore, _, _, _, jobsSvc, _, editsH, _ := newP4RouterHarness(t)
	cfg := cfgStore.Load().Clone()
	cfg.MaxPendingEditSourceMB = 1
	cfgStore.Swap(cfg)
	stagingDir := jobsSvc.EditSourcesTempDir()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	writeMultipartImagePart(t, mw, "image", "big.png", "image/png", make([]byte, 2*1024*1024))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/edits", &mpBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	editsH.EditImage(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s, want 413", rec.Code, rec.Body.String())
	}
	if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
		t.Fatalf("staging residue: %d entries", len(entries))
	}
}

// TestEditUploadCancelCleansStagedFiles cancels the request mid-upload and
// verifies no staged temp file and no reservation row survive.
func TestEditUploadCancelCleansStagedFiles(t *testing.T) {
	t.Parallel()
	cfgStore, database, _, _, jobsSvc, _, editsH, _ := newP4RouterHarness(t)
	cfg := cfgStore.Load().Clone()
	cfg.MaxPendingEditSourceMB = 64 // ample: the test ends by cancellation
	cfgStore.Swap(cfg)
	stagingDir := jobsSvc.EditSourcesTempDir()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := newBlockingUploadBody(ctx)

	// First chunk: multipart headers for the image part plus some payload, so a
	// staging file exists before the stall.
	var headerBuf bytes.Buffer
	mw := multipart.NewWriter(&headerBuf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="image"; filename="canceled.png"`)
	h.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(h)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := part.Write(makeSizedTestPNGForRouters(t, 8, 8)); err != nil {
		t.Fatalf("write part: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/edits", body)
	req.ContentLength = -1
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		editsH.EditImage(rec, req)
	}()

	// Feed the headers+payload, then stall: the handler stages the partial
	// image and blocks on the next read.
	body.push(headerBuf.Bytes())
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, rerr := os.ReadDir(stagingDir)
		if rerr == nil && len(entries) > 0 {
			break
		}
		if time.Now().After(deadline) {
			body.closeWrite()
			<-done
			t.Fatal("timed out waiting for the staged partial file")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel()
	<-done
	body.closeWrite()

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
		t.Fatalf("staged residue after cancellation: %d entries", len(entries))
	}
	var rows int64
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM edit_source_reservations`).Scan(&rows)
	}); err != nil {
		t.Fatalf("count reservations: %v", err)
	}
	if rows != 0 {
		t.Fatalf("%d reservation rows survived cancellation", rows)
	}
}

// TestEditUploadStreamingOrderingAndExif posts one multipart request with
// out-of-order fields (image[] before image, mask after both) and verifies the
// image/image[] priority, the last-value-wins form priority, and the
// mask-dimension/EXIF relationship end-to-end from the persisted job units.
func TestEditUploadStreamingOrderingAndExif(t *testing.T) {
	t.Parallel()
	cfgStore, database, _, _, _, _, editsH, _ := newP4RouterHarness(t)
	_ = cfgStore

	jpeg, rawSize, uprightSize := loadExifOrientationJPEG(t, 6)
	pngSecondary := makeSizedTestPNGForRouters(t, 16, 16)
	maskUpright := makeSizedTestPNGForRouters(t, uprightSize[0], uprightSize[1])
	maskRaw := makeSizedTestPNGForRouters(t, rawSize[0], rawSize[1])
	jpegSum := sha256.Sum256(jpeg)
	jpegSHA := hex.EncodeToString(jpegSum[:])

	post := func(mask []byte) []ijstore.UnitRecord {
		t.Helper()
		var mpBuf bytes.Buffer
		mw := multipart.NewWriter(&mpBuf)
		writeMultipartImagePart(t, mw, "image[]", "second.png", "image/png", pngSecondary)
		_ = mw.WriteField("n", "1")
		_ = mw.WriteField("prompt", "first prompt")
		writeMultipartImagePart(t, mw, "image", "photo.jpg", "image/jpeg", jpeg)
		writeMultipartImagePart(t, mw, "mask", "mask.png", "image/png", mask)
		_ = mw.WriteField("prompt", "last prompt wins")
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/edits", &mpBuf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		editsH.EditImage(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d body=%s, want 202", rec.Code, rec.Body.String())
		}
		var resp struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.JobID == "" {
			t.Fatalf("202 body = %s (%v)", rec.Body.String(), err)
		}
		var units []ijstore.UnitRecord
		if err := database.Read(context.Background(), func(conn *sql.Conn) error {
			rows, qerr := conn.QueryContext(context.Background(),
				`SELECT unit_id, parent_job_id, operation, unit_index, status, edit_sources_json
				 FROM image_job_units WHERE parent_job_id = ? ORDER BY unit_index`, resp.JobID)
			if qerr != nil {
				return qerr
			}
			defer rows.Close()
			for rows.Next() {
				var u ijstore.UnitRecord
				var sourcesJSON string
				if serr := rows.Scan(&u.UnitID, &u.ParentJobID, &u.Operation, &u.UnitIndex, &u.Status, &sourcesJSON); serr != nil {
					return serr
				}
				if jerr := json.Unmarshal([]byte(sourcesJSON), &u.EditSources); jerr != nil {
					return jerr
				}
				units = append(units, u)
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("query units: %v", err)
		}
		if len(units) != 1 {
			t.Fatalf("units = %d, want 1", len(units))
		}
		return units
	}

	findSource := func(units []ijstore.UnitRecord, role, filename string) map[string]any {
		t.Helper()
		for _, m := range units[0].EditSources {
			r, _ := m["role"].(string)
			f, _ := m["filename"].(string)
			if r == role && f == filename {
				return m
			}
		}
		t.Fatalf("source %s/%s missing from %v", role, filename, units[0].EditSources)
		return nil
	}

	// Mask with the upright dimensions: the EXIF rewrite must run and the
	// staged primary keeps the upright size.
	units := post(maskUpright)
	if len(units[0].EditSources) != 3 { // image + image[] + mask
		t.Fatalf("edit sources = %d, want 3", len(units[0].EditSources))
	}
	primary := findSource(units, "image", "photo.jpg")
	secondary := findSource(units, "image", "second.png")
	if got := int(primary["width"].(float64)); got != uprightSize[0] || int(primary["height"].(float64)) != uprightSize[1] {
		t.Fatalf("primary dims %dx%d, want %v (upright after EXIF rewrite)",
			int(primary["width"].(float64)), int(primary["height"].(float64)), uprightSize)
	}
	if got := primary["raw_sha256"].(string); got != jpegSHA {
		t.Fatalf("primary raw_sha256 = %s, want the original upload digest %s", got, jpegSHA)
	}
	if got := int(secondary["width"].(float64)); got != 16 || int(secondary["height"].(float64)) != 16 {
		t.Fatalf("secondary dims %dx%d, want 16x16",
			int(secondary["width"].(float64)), int(secondary["height"].(float64)))
	}
	maskSrc := findSource(units, "mask", "mask.png")
	if maskSrc["byte_size"].(float64) <= 0 {
		t.Fatalf("mask byte_size = %v", maskSrc["byte_size"])
	}

	// Mask with the raw (pre-rotation) dimensions: the rewrite is suppressed
	// and the staged primary keeps the raw size.
	units = post(maskRaw)
	primary = findSource(units, "image", "photo.jpg")
	if got := int(primary["width"].(float64)); got != rawSize[0] || int(primary["height"].(float64)) != rawSize[1] {
		t.Fatalf("primary dims %dx%d, want %v (rewrite suppressed by mask dims)",
			int(primary["width"].(float64)), int(primary["height"].(float64)), rawSize)
	}

	// The persisted job request carries the last prompt value.
	var requestJSON string
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT request_json FROM image_job_units WHERE parent_job_id = ? LIMIT 1`, units[0].ParentJobID,
		).Scan(&requestJSON)
	}); err != nil {
		t.Fatalf("read request payload: %v", err)
	}
	var storedReq map[string]any
	if err := json.Unmarshal([]byte(requestJSON), &storedReq); err != nil {
		t.Fatalf("unmarshal request payload: %v", err)
	}
	if got, _ := storedReq["prompt"].(string); got != "last prompt wins" {
		t.Fatalf("stored prompt = %q, want the last value", got)
	}
	if got, _ := storedReq["n"].(float64); got != 1 {
		t.Fatalf("stored n = %v, want 1", storedReq["n"])
	}
}

// TestMultipartParseErrorMapping pins the response contract of the streaming
// parse: 413 for size, 408 for read timeouts, 400 for malformed/cancelled
// bodies, and admission DomainErrors passing their own status through.
func TestMultipartParseErrorMapping(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)

	post := func(err error) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		writeMultipartParseError(rec, httptest.NewRequest(http.MethodPost, "/api/edits", nil), cfgStore, err)
		return rec
	}

	if rec := post(middleware.ErrBodyTooLarge); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "Request body too large") {
		t.Fatalf("ErrBodyTooLarge -> %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(fmt.Errorf("wrap: %w", os.ErrDeadlineExceeded)); rec.Code != http.StatusRequestTimeout || !strings.Contains(rec.Body.String(), "Request body read timed out") {
		t.Fatalf("deadline -> %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(context.Canceled); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid multipart form data") {
		t.Fatalf("canceled -> %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(fmt.Errorf("not multipart")); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid multipart form data") {
		t.Fatalf("generic -> %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(domainerr.New(http.StatusUnprocessableEntity, "field - bad")); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "field - bad") {
		t.Fatalf("domain error -> %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(middleware.ErrBodyTooLarge); rec.Header().Get("Content-Type") == "" {
		t.Fatal("413 response must be written as JSON")
	}
}

// TestEditUploadContractStatuses pins the existing 400/413/422 statuses of the
// streaming edit path for single-violation requests.
func TestEditUploadContractStatuses(t *testing.T) {
	t.Parallel()
	_, _, _, _, _, _, editsH, _ := newP4RouterHarness(t)
	png := makeSizedTestPNGForRouters(t, 8, 8)

	post := func(build func(mw *multipart.Writer)) *httptest.ResponseRecorder {
		t.Helper()
		var mpBuf bytes.Buffer
		mw := multipart.NewWriter(&mpBuf)
		build(mw)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/edits", &mpBuf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		editsH.EditImage(rec, req)
		return rec
	}

	// Malformed multipart body -> 400.
	req := httptest.NewRequest(http.MethodPost, "/api/edits", bytes.NewBufferString("this is not multipart"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=does-not-exist")
	rec := httptest.NewRecorder()
	editsH.EditImage(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid multipart form data") {
		t.Fatalf("malformed -> %d %s", rec.Code, rec.Body.String())
	}

	// Values only, no sources -> 422 "Upload image is required.".
	rec = post(func(mw *multipart.Writer) { _ = mw.WriteField("prompt", "no image") })
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Upload image is required.") {
		t.Fatalf("no source -> %d %s", rec.Code, rec.Body.String())
	}

	// Invalid integer field -> 422.
	rec = post(func(mw *multipart.Writer) {
		_ = mw.WriteField("n", "not-a-number")
		writeMultipartImagePart(t, mw, "image", "a.png", "image/png", png)
	})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "n - Input should be a valid integer") {
		t.Fatalf("bad n -> %d %s", rec.Code, rec.Body.String())
	}

	// Two masks -> 400 "Only one mask is supported.".
	rec = post(func(mw *multipart.Writer) {
		_ = mw.WriteField("prompt", "test")
		writeMultipartImagePart(t, mw, "image", "a.png", "image/png", png)
		writeMultipartImagePart(t, mw, "mask", "m1.png", "image/png", png)
		writeMultipartImagePart(t, mw, "mask", "m2.png", "image/png", png)
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Only one mask is supported.") {
		t.Fatalf("two masks -> %d %s", rec.Code, rec.Body.String())
	}

	// Mask plus markup -> 422 even when the mask arrives last.
	rec = post(func(mw *multipart.Writer) {
		_ = mw.WriteField("prompt", "test")
		writeMultipartImagePart(t, mw, "image", "a.png", "image/png", png)
		writeMultipartImagePart(t, mw, "markup", "mk.png", "image/png", png)
		writeMultipartImagePart(t, mw, "mask", "m.png", "image/png", png)
	})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Mask and markup cannot be combined") {
		t.Fatalf("mask+markup -> %d %s", rec.Code, rec.Body.String())
	}

	// Junk image content -> 400 magic-byte rejection.
	rec = post(func(mw *multipart.Writer) {
		_ = mw.WriteField("prompt", "test")
		writeMultipartImagePart(t, mw, "image", "a.png", "image/png", []byte("junk"))
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "supported raster image format") {
		t.Fatalf("junk image -> %d %s", rec.Code, rec.Body.String())
	}

	// Values must win over per-file violations: bad n plus junk image -> 422.
	rec = post(func(mw *multipart.Writer) {
		_ = mw.WriteField("prompt", "test")
		_ = mw.WriteField("n", "nope")
		writeMultipartImagePart(t, mw, "image", "a.png", "image/png", []byte("junk"))
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("value-vs-file precedence -> %d %s, want 422", rec.Code, rec.Body.String())
	}
}

// TestAssistantUploadStreamingContract pins the streaming assistant upload
// statuses and the target_language precedence over image errors.
func TestAssistantUploadStreamingContract(t *testing.T) {
	t.Parallel()
	_, mux, cfgStore := newTestAssistantRouter(t)

	post := func(build func(mw *multipart.Writer)) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		build(mw)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/assistant/image/prompt", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Missing image part -> 422 "Field required".
	rec := post(func(mw *multipart.Writer) { _ = mw.WriteField("target_language", "en") })
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Field required") {
		t.Fatalf("missing image -> %d %s", rec.Code, rec.Body.String())
	}

	// Empty image part -> 400 "Uploaded image is empty".
	rec = post(func(mw *multipart.Writer) {
		writeMultipartImagePart(t, mw, "image", "empty.png", "image/png", nil)
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Uploaded image is empty") {
		t.Fatalf("empty image -> %d %s", rec.Code, rec.Body.String())
	}

	// Bad target_language wins over the image error (previous order).
	rec = post(func(mw *multipart.Writer) {
		writeMultipartImagePart(t, mw, "image", "empty.png", "image/png", nil)
		_ = mw.WriteField("target_language", "fr")
	})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "target_language must be 'en' or 'zh-CN'") {
		t.Fatalf("bad lang precedence -> %d %s", rec.Code, rec.Body.String())
	}

	// Over-limit upload (1 MiB cap via cfg) -> 413 with the previous detail.
	cfg := cfgStore.Load().Clone()
	cfg.MaxFileSizeMB = 1
	cfgStore.Swap(cfg)
	big := bytes.Repeat([]byte{0x42}, 2*1024*1024)
	rec = post(func(mw *multipart.Writer) {
		writeMultipartImagePart(t, mw, "image", "big.png", "image/png", big)
		_ = mw.WriteField("target_language", "en")
	})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "Uploaded image is too large. Max size is 1 MB") {
		t.Fatalf("oversize image -> %d %s", rec.Code, rec.Body.String())
	}
}

// TestEditUploadReadDeadlineTimeout drives a real HTTP connection that stalls
// mid-upload: the renewable read-idle deadline must fire with 408 and the
// staging area must be cleaned up.
func TestEditUploadReadDeadlineTimeout(t *testing.T) {
	cfgStore, _, _, _, jobsSvc, _, editsH, _ := newP4RouterHarness(t)
	cfg := cfgStore.Load().Clone()
	cfg.RequestBodyIdleTimeoutSeconds = 0.3
	cfg.RequestBodyTotalTimeoutSeconds = 5
	cfgStore.Swap(cfg)
	stagingDir := jobsSvc.EditSourcesTempDir()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(middleware.BodyLimit(cfgStore)(http.HandlerFunc(editsH.EditImage)))
	t.Cleanup(srv.Close)

	const boundary = "p10deadlineboundary"
	const declaredLen = 8 << 20
	head := fmt.Sprintf(
		"POST /api/edits HTTP/1.1\r\nHost: %s\r\nContent-Type: multipart/form-data; boundary=%s\r\nContent-Length: %d\r\n\r\n",
		srv.Listener.Addr(), boundary, declaredLen,
	)
	partHead := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"image\"; filename=\"slow.png\"\r\nContent-Type: image/png\r\n\r\n", boundary)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(head + partHead)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(bytes.Repeat([]byte{0x77}, 4096)); err != nil {
		t.Fatal(err)
	}

	// Stall: do not send more body bytes. The 408 response is written while
	// the connection stays open (keep-alive), so read the response head.
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	respHead := make([]byte, 0, 4096)
	respBuf := make([]byte, 1024)
	for !bytes.Contains(respHead, []byte("\r\n\r\n")) {
		n, rerr := conn.Read(respBuf)
		if n > 0 {
			respHead = append(respHead, respBuf[:n]...)
		}
		if rerr != nil {
			t.Fatalf("read response: %v (got %.120q)", rerr, string(respHead))
		}
	}
	if !strings.HasPrefix(string(respHead), "HTTP/1.1 408") {
		t.Fatalf("response = %.60s, want 408", string(respHead))
	}
	if !strings.Contains(string(respHead), "Request body read timed out") {
		t.Fatalf("response missing the timeout detail: %.200s", string(respHead))
	}
	if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
		t.Fatalf("staging residue after timeout: %d entries", len(entries))
	}
}
