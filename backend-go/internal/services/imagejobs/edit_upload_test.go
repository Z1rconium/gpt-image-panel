package imagejobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func makeSizedTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 5), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func countEditSourceReservationRows(t *testing.T, database *db.DB, where string, args ...any) int64 {
	t.Helper()
	var n int64
	err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM edit_source_reservations WHERE `+where, args...).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count reservation rows: %v", err)
	}
	return n
}

func TestEditUploadReservationAdmission(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)

	// 1 MiB staging budget, one in-flight validation slot.
	cfg := cfgStore.Load()
	cfg.MaxPendingEditSourceMB = 1
	cfg.MaxActiveGenerateJobs = 1
	cfg.MaxQueuedGenerateJobs = 0
	cfgStore.Swap(cfg)

	if got := svc.EditUploadBudgetBytes(); got != 1024*1024 {
		t.Fatalf("budget = %d, want 1 MiB", got)
	}

	res, err := svc.AcquireEditUploadReservation(context.Background(), 512*1024)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if !strings.HasPrefix(res.ID(), ijstore.EditUploadReservationPrefix) {
		t.Fatalf("reservation id %q lacks the upload prefix", res.ID())
	}
	if got := countEditSourceReservationRows(t, database, `job_id = ?`, res.ID()); got != 1 {
		t.Fatalf("reservation rows = %d, want 1", got)
	}

	// A request that can never fit alone is rejected as too large (413).
	if _, err := svc.AcquireEditUploadReservation(context.Background(), 2*1024*1024); !isEditUploadReservationErr(err) || err.Error() != "Request body too large" {
		t.Fatalf("over-budget estimate: want too-large, got %v", err)
	}

	// Contention with the in-flight reservation is transient (429).
	if _, err := svc.AcquireEditUploadReservation(context.Background(), 600*1024); !errors.Is(err, errEditUploadStagingFull) {
		t.Fatalf("over-committed budget: want staging-full, got %v", err)
	}

	// The in-flight count participates in the limit: the second validating
	// request is rejected even though its bytes would fit.
	small, err := svc.AcquireEditUploadReservation(context.Background(), 1)
	if !errors.Is(err, errEditUploadTooMany) {
		t.Fatalf("second in-flight validation: want too-many, got %v", err)
	}
	if small != nil {
		t.Fatal("rejected acquire must not return a reservation")
	}

	// Growth re-verifies the budget; shrinking to actual is unconditional.
	if err := res.ensureCapacity(context.Background(), 768*1024); err != nil {
		t.Fatalf("grow: %v", err)
	}
	if res.ReservedBytes() != 768*1024 {
		t.Fatalf("reserved = %d, want 786432", res.ReservedBytes())
	}
	if err := res.ensureCapacity(context.Background(), 1536*1024); !isEditUploadReservationErr(err) || err.Error() != "Request body too large" {
		t.Fatalf("grow past budget: want too-large, got %v", err)
	}
	if err := res.settle(context.Background(), 256*1024); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if res.ReservedBytes() != 256*1024 {
		t.Fatalf("settled = %d, want 262144", res.ReservedBytes())
	}

	res.Release()
	if got := countEditSourceReservationRows(t, database, `job_id = ?`, res.ID()); got != 0 {
		t.Fatalf("rows after release = %d, want 0", got)
	}
	// Release is idempotent.
	res.Release()

	// A fresh acquire succeeds after the release freed both slot and bytes.
	again, err := svc.AcquireEditUploadReservation(context.Background(), 0)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	again.Release()
}

func TestEditUploadReservationQueueBytesCountedInLimit(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)
	cfg := cfgStore.Load()
	cfg.MaxPendingEditSourceMB = 3
	cfg.MaxActiveGenerateJobs = 10
	cfg.MaxQueuedGenerateJobs = 10
	cfgStore.Swap(cfg)

	// A formal queue reservation of 2 MiB (a queued job) occupies the budget.
	if _, _, err := svc.store.EnqueueImageJob(context.Background(),
		&ijstore.JobRecord{JobID: "queued-edit", Status: "queued"}, "edit",
		map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits",
		[]map[string]any{{"temp_path": "/tmp/x", "role": "image", "byte_size": 2 * 1024 * 1024}},
		2*1024*1024, 10, 10, 3*1024*1024); err != nil {
		t.Fatalf("seed queued job: %v", err)
	}

	// The in-flight validation sees the queued bytes: only 1 MiB is left.
	res, err := svc.AcquireEditUploadReservation(context.Background(), 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := res.ensureCapacity(context.Background(), 1536*1024); !errors.Is(err, errEditUploadStagingFull) {
		t.Fatalf("grow into queued bytes: want staging-full, got %v", err)
	}
	res.Release()

	// The enqueue handoff moves the reservation bytes into the formal row
	// atomically: no upload row remains and the budget is freed for others.
	handoff, err := svc.AcquireEditUploadReservation(context.Background(), 1024*1024)
	if err != nil {
		t.Fatalf("acquire for handoff: %v", err)
	}
	if _, _, err := svc.store.EnqueueImageJob(context.Background(),
		&ijstore.JobRecord{JobID: "handoff-edit", Status: "queued"}, "edit",
		map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits",
		[]map[string]any{{"temp_path": "/tmp/y", "role": "image", "byte_size": 1024 * 1024}},
		1024*1024, 10, 10, 3*1024*1024,
		ijstore.WithEditUploadHandoff(handoff.ID())); err != nil {
		t.Fatalf("enqueue with handoff: %v", err)
	}
	if got := countEditSourceReservationRows(t, database, `job_id = ?`, handoff.ID()); got != 0 {
		t.Fatalf("upload reservation rows after handoff = %d, want 0", got)
	}
	var formal int64
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT byte_count FROM edit_source_reservations WHERE job_id = 'handoff-edit'`).Scan(&formal)
	}); err != nil {
		t.Fatalf("formal reservation missing: %v", err)
	}
	if formal != 1024*1024 {
		t.Fatalf("formal reservation = %d, want 1 MiB", formal)
	}

	// With both formal reservations (2 MiB + 1 MiB) at the 3 MiB budget, the
	// next upload cannot reserve any bytes.
	if _, err := svc.AcquireEditUploadReservation(context.Background(), 1); !errors.Is(err, errEditUploadStagingFull) {
		t.Fatalf("acquire against full queue: want staging-full, got %v", err)
	}
}

func TestEditUploadReservationStaleSweep(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)
	cfg := cfgStore.Load()
	cfg.MaxPendingEditSourceMB = 1
	cfgStore.Swap(cfg)

	res, err := svc.AcquireEditUploadReservation(context.Background(), 512*1024)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	// Backdate the row past the TTL and sweep; formal rows survive.
	err = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, uerr := conn.ExecContext(context.Background(),
			`UPDATE edit_source_reservations SET created_at = '2020-01-01T00:00:00.000000+00:00' WHERE job_id = ?`, res.ID())
		return uerr
	})
	if err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if _, _, err := svc.store.EnqueueImageJob(context.Background(),
		&ijstore.JobRecord{JobID: "live-edit", Status: "queued"}, "edit",
		map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits",
		[]map[string]any{{"temp_path": "/tmp/live", "role": "image", "byte_size": 2048}},
		2048, 2, 10, 1024*1024); err != nil {
		t.Fatalf("seed formal reservation: %v", err)
	}

	removed, err := svc.store.CleanupStaleEditUploadReservations(context.Background(), ijstore.EditUploadReservationTTL, time.Now().UTC())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if got := countEditSourceReservationRows(t, database, `job_id = ?`, res.ID()); got != 0 {
		t.Fatal("stale upload reservation survived the sweep")
	}
	if got := countEditSourceReservationRows(t, database, `job_id = 'live-edit'`); got != 1 {
		t.Fatalf("formal reservation rows = %d, want 1", got)
	}
	res.Release()
}

func TestEditUploadStagingSpoolOnceAndCleanup(t *testing.T) {
	t.Parallel()
	svc, _, _, _ := newTestImageJobsService(t, nil)

	src := makeSizedTestPNG(t, 8, 8)
	stagingDir := svc.EditSourcesTempDir()

	// Out-of-order arrival: image[] first, then the image, mask last. Each
	// part is spooled exactly once into its own staging file.
	staging := svc.NewEditUploadStaging(nil)
	if err := staging.StageFilePart(context.Background(), "image[]", "second.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage image[]: %v", err)
	}
	if err := staging.StageFilePart(context.Background(), "image", "first.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage image: %v", err)
	}
	if err := staging.StageFilePart(context.Background(), "mask", "m.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage mask: %v", err)
	}
	if len(staging.imageParts) != 1 || len(staging.imageArrParts) != 1 || len(staging.maskParts) != 1 {
		t.Fatalf("buckets: image=%d image[]=%d mask=%d", len(staging.imageParts), len(staging.imageArrParts), len(staging.maskParts))
	}
	entries, err := os.ReadDir(stagingDir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("staging dir entries = %d (err=%v), want 3", len(entries), err)
	}
	for _, part := range append(append(append([]stagedUploadPart{}, staging.imageParts...), staging.imageArrParts...), staging.maskParts...) {
		info, ierr := os.Stat(part.src.TempPath)
		if ierr != nil || info.Size() != int64(len(src)) {
			t.Fatalf("staged %q size stat err=%v, want %d bytes", part.src.TempPath, ierr, len(src))
		}
	}

	// Finish validates in dependency order and hands the files off.
	inputs, err := staging.Finish(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if len(inputs.Sources) != 2 || inputs.Sources[0].Filename != "first.png" || inputs.Sources[1].Filename != "second.png" {
		t.Fatalf("source order: %+v", inputs.Sources)
	}
	if inputs.Sources[0].Width != 8 || inputs.Sources[0].Height != 8 {
		t.Fatalf("first source dims %dx%d, want 8x8", inputs.Sources[0].Width, inputs.Sources[0].Height)
	}
	if inputs.Mask == nil || inputs.Mask.Role != "mask" {
		t.Fatalf("mask missing or unmarked: %+v", inputs.Mask)
	}
	CleanupEditSources(inputs.AllSources())

	// Cleanup after an unfinished staging removes the spooled files.
	staging2 := svc.NewEditUploadStaging(nil)
	if err := staging2.StageFilePart(context.Background(), "image", "x.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage: %v", err)
	}
	staging2.Cleanup()
	if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
		t.Fatalf("staging residue after cleanup: %d entries", len(entries))
	}
}

func TestEditUploadStagingValidationPrecedence(t *testing.T) {
	t.Parallel()
	svc, _, _, _ := newTestImageJobsService(t, nil)
	src := makeSizedTestPNG(t, 4, 4)

	// The mask/markup conflict (422) dominates per-part violations and is
	// detected regardless of field arrival order.
	staging := svc.NewEditUploadStaging(nil)
	if err := staging.StageFilePart(context.Background(), "mask", "m.gif", "image/gif", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage bad mask: %v", err)
	}
	if err := staging.StageFilePart(context.Background(), "markup", "mk.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage markup: %v", err)
	}
	if staging.conflictErr == nil {
		t.Fatal("mask+markup conflict not detected on out-of-order arrival")
	}
	if _, err := staging.Finish(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "Mask and markup cannot be combined") {
		t.Fatalf("conflict error = %v", err)
	}

	// A mask part with a non-image extension is rejected by classification;
	// a PNG-named part with junk content fails the magic-byte check at spool
	// time; both leave no staged file behind.
	staging2 := svc.NewEditUploadStaging(nil)
	if err := staging2.StageFilePart(context.Background(), "mask", "m.gif", "image/gif", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage mis-typed mask: %v", err)
	}
	if staging2.maskErr == nil || !strings.Contains(staging2.maskErr.Error(), "Mask must be a PNG file.") {
		t.Fatalf("expected mask classification error, got %v", staging2.maskErr)
	}
	if _, err := staging2.Finish(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "Mask must be a PNG file.") {
		t.Fatalf("mask classification error = %v", err)
	}

	staging2b := svc.NewEditUploadStaging(nil)
	if err := staging2b.StageFilePart(context.Background(), "mask", "m.png", "image/png", strings.NewReader("junk")); err != nil {
		t.Fatalf("stage junk mask: %v", err)
	}
	if staging2b.maskErr == nil || !strings.Contains(staging2b.maskErr.Error(), "supported raster image format") {
		t.Fatalf("expected junk-content mask to fail the header check, got %v", staging2b.maskErr)
	}
	if _, err := staging2b.Finish(context.Background(), "", nil); err == nil {
		t.Fatal("junk-content mask must fail Finish")
	}
	if entries, _ := os.ReadDir(svc.EditSourcesTempDir()); len(entries) != 0 {
		t.Fatalf("staging residue: %d entries", len(entries))
	}

	// Value-part overflow is recorded for the handler's 413 report.
	staging3 := svc.NewEditUploadStaging(nil)
	staging3.SetValueTooLarge()
	if !staging3.ValueTooLarge() {
		t.Fatal("value overflow flag not recorded")
	}

	// A mask without any source image is rejected with no residue.
	staging4 := svc.NewEditUploadStaging(nil)
	if err := staging4.StageFilePart(context.Background(), "mask", "m.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage mask only: %v", err)
	}
	if _, err := staging4.Finish(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "Upload image is required.") {
		t.Fatalf("zero-source error = %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(svc.EditSourcesTempDir())); len(entries) != 0 {
		t.Fatalf("staging residue: %d entries", len(entries))
	}
}

func makeNoiseTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	state := uint32(0x12345678)
	for i := 0; i < len(img.Pix); i += 4 {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		img.Pix[i] = byte(state)
		img.Pix[i+1] = byte(state >> 8)
		img.Pix[i+2] = byte(state >> 16)
		img.Pix[i+3] = 0xff
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func editSourceReservationBytes(t *testing.T, database *db.DB, jobID string) int64 {
	t.Helper()
	var byteCount int64
	err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, jobID).Scan(&byteCount)
	})
	if err != nil {
		t.Fatalf("read reservation bytes for %q: %v", jobID, err)
	}
	return byteCount
}

func TestEditUploadStagingStreamedBytesCountedOnce(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)
	cfg := cfgStore.Load()
	cfg.MaxPendingEditSourceMB = 1
	cfg.MaxActiveGenerateJobs = 10
	cfg.MaxQueuedGenerateJobs = 10
	cfgStore.Swap(cfg)

	const budget int64 = 1024 * 1024
	src := makeNoiseTestPNG(t, 360, 360)
	chunkBytes := int64(len(src))
	actualTotal := 2 * chunkBytes
	// Each part arrives as one streamed chunk. The real total must fit, while
	// counting the first chunk twice would reject the second chunk's growth.
	if actualTotal > budget || 3*chunkBytes <= budget {
		t.Fatalf("chunk size %d does not exercise the double-count boundary (actual=%d budget=%d)", chunkBytes, actualTotal, budget)
	}

	ctx := context.Background()
	res, err := svc.AcquireEditUploadReservation(ctx, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer res.Release()
	staging := svc.NewEditUploadStaging(res)
	defer staging.Cleanup()

	if err := staging.StageFilePart(ctx, "image", "first.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage first chunk: %v", err)
	}
	if err := staging.StageFilePart(ctx, "image[]", "second.png", "image/png", bytes.NewReader(src)); err != nil {
		t.Fatalf("stage second chunk within actual budget: %v", err)
	}
	if got := staging.StagedBytes(); got != actualTotal {
		t.Fatalf("staged bytes = %d, want exact streamed total %d", got, actualTotal)
	}
	if got := res.ReservedBytes(); got != actualTotal {
		t.Fatalf("reserved bytes = %d, want exact streamed total %d", got, actualTotal)
	}
	if got := editSourceReservationBytes(t, database, res.ID()); got != actualTotal {
		t.Fatalf("stored upload reservation = %d, want %d", got, actualTotal)
	}

	inputs, err := staging.Finish(ctx, "", nil)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	defer CleanupEditSources(inputs.AllSources())
	if got := staging.StagedBytes(); got != actualTotal {
		t.Fatalf("staged bytes after final settlement = %d, want %d", got, actualTotal)
	}
	if got := res.ReservedBytes(); got != actualTotal {
		t.Fatalf("reserved bytes after final settlement = %d, want %d", got, actualTotal)
	}
	if got := editSourceReservationBytes(t, database, res.ID()); got != actualTotal {
		t.Fatalf("stored upload reservation after settlement = %d, want %d", got, actualTotal)
	}

	allSources := inputs.AllSources()
	payload := make([]map[string]any, 0, len(allSources))
	var formalTotal int64
	for _, source := range allSources {
		payload = append(payload, source.ToPayload())
		formalTotal += source.ByteSize
	}
	if formalTotal != actualTotal {
		t.Fatalf("formal source bytes = %d, want %d", formalTotal, actualTotal)
	}
	const jobID = "streamed-edit"
	if _, _, err := svc.store.EnqueueImageJob(ctx,
		&ijstore.JobRecord{JobID: jobID, Status: "queued"}, "edit",
		map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits",
		payload, formalTotal, 10, 10, budget,
		ijstore.WithEditUploadHandoff(res.ID())); err != nil {
		t.Fatalf("enqueue with handoff: %v", err)
	}
	if got := countEditSourceReservationRows(t, database, `job_id = ?`, res.ID()); got != 0 {
		t.Fatalf("upload reservation rows after handoff = %d, want 0", got)
	}
	if got := editSourceReservationBytes(t, database, jobID); got != actualTotal {
		t.Fatalf("formal reservation = %d, want exact actual total %d", got, actualTotal)
	}
}
