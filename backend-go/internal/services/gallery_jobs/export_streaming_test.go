package galleryjobs

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// seedGalleryImagesBulk writes count synthetic images (files + rows) in one
// transaction and returns the IDs in insertion order.
func seedGalleryImagesBulk(t *testing.T, database *db.DB, cfg *config.Config, prefix string, count int) []string {
	t.Helper()
	ids := make([]string, 0, count)
	err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("%s-%05d", prefix, i)
			fn := id + ".png"
			if err := os.WriteFile(filepath.Join(cfg.ImagesDir, fn), testPNGBytes, 0o644); err != nil {
				return err
			}
			if _, err := conn.ExecContext(
				context.Background(),
				`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, favorite, sort_seq)
				 VALUES (?, ?, '1024x1024', ?, ?, ?, 0, (SELECT COALESCE(MAX(sort_seq), 0) + 1 FROM gallery_entries))`,
				id, "bulk prompt "+prefix, fn, utils.UTCNow(time.Now().UTC()), len(testPNGBytes),
			); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedGalleryImagesBulk: %v", err)
	}
	return ids
}

type exportMetadataDoc struct {
	SchemaVersion int              `json:"schema_version"`
	ExportedAt    string           `json:"exported_at"`
	App           map[string]any   `json:"app"`
	Images        []map[string]any `json:"images"`
	Collections   []map[string]any `json:"collections"`
	Skipped       []map[string]any `json:"skipped"`
}

func openZipBytes(t *testing.T, raw []byte) *zip.Reader {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	return zr
}

func readZipEntryBytes(t *testing.T, zr *zip.Reader, name string) []byte {
	t.Helper()
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", name, err)
		}
		return b
	}
	t.Fatalf("zip entry %s not found", name)
	return nil
}

func parseExportMetadata(t *testing.T, raw []byte) exportMetadataDoc {
	t.Helper()
	var doc exportMetadataDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("metadata.json unmarshal: %v; head=%s", err, raw[:min(len(raw), 512)])
	}
	return doc
}

func zipImageNames(zr *zip.Reader) []string {
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "images/") {
			names = append(names, f.Name)
		}
	}
	return names
}

// runBackgroundExport reserves, claims, and runs one background export job,
// returning the finished job.
func runBackgroundExport(t *testing.T, svc *Service, coord *coordination.Store, ctx context.Context, requestedCount int, payload map[string]any) *coordination.GalleryJob {
	t.Helper()
	job, err := svc.ReserveExportJob(ctx, "gpt-images-test", requestedCount, payload)
	if err != nil {
		t.Fatalf("ReserveExportJob: %v", err)
	}
	claimed, err := coord.ClaimNextGalleryJob(
		ctx, KindExport, "w-test",
		time.Now().UTC().Add(time.Minute), time.Now().UTC(),
		MaxActiveExportJobs, JobKinds[KindExport].CountedKinds,
	)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextGalleryJob: job=%+v err=%v", claimed, err)
	}
	if err := svc.RunExportJob(ctx, claimed, "w-test"); err != nil {
		t.Fatalf("RunExportJob: %v", err)
	}
	finished, err := svc.GetJob(ctx, KindExport, job.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if finished.Status != "success" {
		t.Fatalf("export job not successful: %+v", finished)
	}
	return finished
}

// TestBackgroundExportStreamsBatchesAndMatchesSliceWriter exports >2 iterator
// batches (500 rows each) through the streaming background path and through the
// slice-based writer, then requires identical ZIP entries, metadata images and
// collections (documented format equivalence).
func TestBackgroundExportStreamsBatchesAndMatchesSliceWriter(t *testing.T) {
	svc, cfgStore, database, coord, gal, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	const total = 1500 // 3 full 500-row iterator batches
	ids := seedGalleryImagesBulk(t, database, cfg, "bg", total)

	col, err := gal.CreateGalleryCollection(ctx, "BatchCol", nil)
	if err != nil {
		t.Fatalf("CreateGalleryCollection: %v", err)
	}
	if _, _, err := gal.AddGalleryCollectionItems(ctx, col.ID, ids[:25]); err != nil {
		t.Fatalf("AddGalleryCollectionItems: %v", err)
	}

	// Reference: the slice-based writer over the same rows and options.
	cols, err := gal.ExportGalleryCollections(ctx)
	if err != nil {
		t.Fatalf("ExportGalleryCollections: %v", err)
	}
	var rows []gallerystore.ExportRow
	if err := gal.IterGalleryExportRows(ctx, nil, func(row gallerystore.ExportRow) error {
		rows = append(rows, row)
		return nil
	}); err != nil {
		t.Fatalf("IterGalleryExportRows: %v", err)
	}
	if len(rows) != total {
		t.Fatalf("expected %d rows, got %d", total, len(rows))
	}
	refPath := filepath.Join(cfg.DataDir, "reference-export.zip")
	if _, err := galleryarchive.WriteGalleryZipFile(ctx, cfg, cols, rows, refPath, galleryarchive.ExportOptions{
		RequestedCount:          total,
		IncludeEmptyCollections: true,
	}); err != nil {
		t.Fatalf("WriteGalleryZipFile: %v", err)
	}

	// Streaming path: the background job consumes the store batch iterator.
	finished := runBackgroundExport(t, svc, coord, ctx, total, map[string]any{
		"ids":             nil,
		"filename_prefix": "gpt-images-test",
	})
	if finished.ExportedCount != total || finished.MissingCount != 0 {
		t.Fatalf("unexpected counts: %+v", finished)
	}
	if finished.Path == nil {
		t.Fatalf("expected export path set")
	}

	rawStream, err := os.ReadFile(*finished.Path)
	if err != nil {
		t.Fatalf("read streamed zip: %v", err)
	}
	rawRef, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read reference zip: %v", err)
	}
	zrStream := openZipBytes(t, rawStream)
	zrRef := openZipBytes(t, rawRef)

	streamNames := zipImageNames(zrStream)
	if len(streamNames) != total {
		t.Fatalf("expected %d image entries, got %d", total, len(streamNames))
	}
	if !reflect.DeepEqual(streamNames, zipImageNames(zrRef)) {
		t.Fatalf("streamed zip image entries differ from the slice writer")
	}

	metaStream := parseExportMetadata(t, readZipEntryBytes(t, zrStream, "metadata.json"))
	metaRef := parseExportMetadata(t, readZipEntryBytes(t, zrRef, "metadata.json"))
	if metaStream.SchemaVersion != 1 || metaStream.ExportedAt == "" || metaStream.App == nil {
		t.Fatalf("missing documented metadata header: %+v", metaStream)
	}
	if len(metaStream.Images) != total {
		t.Fatalf("expected %d metadata images, got %d", total, len(metaStream.Images))
	}
	if !reflect.DeepEqual(metaStream.Images, metaRef.Images) {
		t.Fatalf("metadata images differ between streaming and slice writer")
	}
	if !reflect.DeepEqual(metaStream.Collections, metaRef.Collections) {
		t.Fatalf("metadata collections differ between streaming and slice writer")
	}
	if metaStream.Skipped != nil {
		t.Fatalf("expected no skipped section without missing files, got %v", metaStream.Skipped)
	}
	// Newest first: the last inserted row leads.
	if first := metaStream.Images[0]["id"]; first != ids[total-1] {
		t.Fatalf("expected newest id %s first, got %v", ids[total-1], first)
	}
	foundCol := false
	for _, c := range metaStream.Collections {
		if c["id"] == col.ID {
			foundCol = true
			if gotIDs, ok := c["image_ids"].([]any); !ok || len(gotIDs) != 25 {
				t.Fatalf("expected collection with 25 exported members, got %v", c)
			}
		}
	}
	if !foundCol {
		t.Fatalf("expected collection %s in metadata", col.ID)
	}
	// metadata.ndjson: header + one line per image + one per collection.
	ndLines := strings.Split(strings.TrimSpace(string(readZipEntryBytes(t, zrStream, "metadata.ndjson"))), "\n")
	if len(ndLines) != 1+total+1 {
		t.Fatalf("expected %d ndjson lines, got %d", 1+total+1, len(ndLines))
	}
}

// TestBackgroundExportExplicitIDsKeepsOrderDedupeAndMissing pins the explicit-ID
// export semantics across the streaming path: requested input order preserved,
// duplicate requested IDs each produce an entry (second one renamed _1 by the
// archive-name dedupe), and IDs requested but not found are reported exactly once.
func TestBackgroundExportExplicitIDsKeepsOrderDedupeAndMissing(t *testing.T) {
	svc, cfgStore, database, coord, _, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "g1", "one", "g1.png")
	seedGalleryImage(t, database, cfg, "g2", "two", "g2.png")

	requested := []string{"g2", "g1", "g2", "gone-1", "gone-2", "gone-1"}
	finished := runBackgroundExport(t, svc, coord, ctx, len(requested), map[string]any{
		"ids":             requested,
		"filename_prefix": "gpt-images-selected",
	})
	if finished.ExportedCount != 3 || finished.MissingCount != 2 {
		t.Fatalf("unexpected counts: %+v", finished)
	}
	if finished.Path == nil {
		t.Fatalf("expected export path set")
	}
	raw, err := os.ReadFile(*finished.Path)
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	zr := openZipBytes(t, raw)
	meta := parseExportMetadata(t, readZipEntryBytes(t, zr, "metadata.json"))

	gotOrder := make([]string, 0, len(meta.Images))
	for _, img := range meta.Images {
		id, ok := img["id"].(string)
		if !ok {
			t.Fatalf("metadata image without id: %v", img)
		}
		gotOrder = append(gotOrder, id)
	}
	if want := []string{"g2", "g1", "g2"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("export order mismatch: got %v want %v", gotOrder, want)
	}
	if want := []string{"images/g2.png", "images/g1.png", "images/g2_1.png"}; !reflect.DeepEqual(zipImageNames(zr), want) {
		t.Fatalf("zip entries mismatch: %v", zipImageNames(zr))
	}
	if len(meta.Skipped) != 2 {
		t.Fatalf("expected 2 skipped entries, got %v", meta.Skipped)
	}
	seen := map[string]bool{}
	for _, sk := range meta.Skipped {
		id, _ := sk["id"].(string)
		if sk["reason"] != "gallery_entry_missing" {
			t.Fatalf("unexpected skip reason %v", sk)
		}
		if seen[id] {
			t.Fatalf("missing id reported twice: %s", id)
		}
		seen[id] = true
	}
	if !seen["gone-1"] || !seen["gone-2"] {
		t.Fatalf("missing IDs not fully reported: %v", meta.Skipped)
	}
}

// TestDirectExportManifestStreamEquivalence walks the direct (synchronous)
// download flow: claim, preflight manifest, header counts from real stat
// results, ZIP content equal to the background export, and no manifest temp
// file left behind.
func TestDirectExportManifestStreamEquivalence(t *testing.T) {
	svc, cfgStore, database, coord, gal, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	const total = 1200 // crosses 3 preflight manifest batches
	ids := seedGalleryImagesBulk(t, database, cfg, "dir", total)
	col, err := gal.CreateGalleryCollection(ctx, "DirectCol", nil)
	if err != nil {
		t.Fatalf("CreateGalleryCollection: %v", err)
	}
	if _, _, err := gal.AddGalleryCollectionItems(ctx, col.ID, ids[:10]); err != nil {
		t.Fatalf("AddGalleryCollectionItems: %v", err)
	}

	// Background reference export for metadata equivalence.
	finished := runBackgroundExport(t, svc, coord, ctx, total, map[string]any{
		"ids":             nil,
		"filename_prefix": "gpt-images-test",
	})
	rawRef, err := os.ReadFile(*finished.Path)
	if err != nil {
		t.Fatalf("read reference zip: %v", err)
	}
	metaRef := parseExportMetadata(t, readZipEntryBytes(t, openZipBytes(t, rawRef), "metadata.json"))

	slot, err := svc.StartDirectExport(ctx)
	if err != nil {
		t.Fatalf("StartDirectExport: %v", err)
	}
	manifest, galleryCount, claimedJob, err := svc.PrepareDirectDownload(ctx, slot.JobID)
	if err != nil {
		t.Fatalf("PrepareDirectDownload: %v", err)
	}
	if galleryCount != total {
		t.Fatalf("expected galleryCount %d, got %d", total, galleryCount)
	}
	if manifest.MatchedCount != total || manifest.ExportableCount != total || manifest.SkippedCount != 0 {
		t.Fatalf("unexpected preflight counts: %+v", manifest)
	}

	rec := httptest.NewRecorder()
	svc.StreamDirectExportZip(ctx, rec, manifest, "gpt-images", galleryarchive.ExportOptions{
		RequestedCount:          int64(galleryCount),
		IncludeEmptyCollections: true,
	}, claimedJob, false)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	for _, check := range []struct{ header, want string }{
		{"X-Gallery-Requested-Count", strconv.Itoa(total)},
		{"X-Gallery-Exported-Count", strconv.Itoa(total)},
		{"X-Gallery-Missing-Count", "0"},
	} {
		if got := rec.Header().Get(check.header); got != check.want {
			t.Fatalf("header %s = %q, want %q", check.header, got, check.want)
		}
	}

	zr := openZipBytes(t, rec.Body.Bytes())
	if got := len(zipImageNames(zr)); got != total {
		t.Fatalf("expected %d streamed image entries, got %d", total, got)
	}
	meta := parseExportMetadata(t, readZipEntryBytes(t, zr, "metadata.json"))
	if !reflect.DeepEqual(meta.Images, metaRef.Images) {
		t.Fatalf("direct metadata images differ from the background export")
	}
	if !reflect.DeepEqual(meta.Collections, metaRef.Collections) {
		t.Fatalf("direct metadata collections differ from the background export")
	}

	// The manifest temp file must be discarded after streaming.
	exportsDir := TrustedJobDir(cfg, KindExport)
	entries, err := os.ReadDir(exportsDir)
	if err != nil {
		t.Fatalf("read exports dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gallery-manifest-") {
			t.Fatalf("manifest temp file left behind: %s", e.Name())
		}
	}
	if manifest.Path != "" {
		t.Fatalf("manifest not discarded: %s", manifest.Path)
	}
	fin, err := svc.GetJob(ctx, KindExportDirect, slot.JobID)
	if err != nil || fin.Status != "success" || fin.ExportedCount != total {
		t.Fatalf("unexpected finished direct job: %+v err=%v", fin, err)
	}
}

// TestPrepareDirectDownloadClaimRace: two concurrent claims of one direct-export
// slot must start exactly one download; the loser sees a 409 conflict.
func TestPrepareDirectDownloadClaimRace(t *testing.T) {
	svc, cfgStore, database, _, _, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "race-1", "one", "race-1.png")

	slot, err := svc.StartDirectExport(ctx)
	if err != nil {
		t.Fatalf("StartDirectExport: %v", err)
	}

	const racers = 2
	type claimResult struct {
		manifest *galleryarchive.DirectExportManifest
		count    int
		err      error
	}
	start := make(chan struct{})
	results := make(chan claimResult, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			manifest, count, _, perr := svc.PrepareDirectDownload(ctx, slot.JobID)
			results <- claimResult{manifest: manifest, count: count, err: perr}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	wins := 0
	for res := range results {
		if res.err != nil {
			var de *domainerr.DomainError
			if !errors.As(res.err, &de) || de.Status != http.StatusConflict {
				t.Fatalf("loser error must be a 409 conflict, got %v", res.err)
			}
			continue
		}
		wins++
		if res.manifest == nil || res.manifest.Path == "" {
			t.Fatalf("winner returned no manifest")
		}
		if res.count != 1 {
			t.Fatalf("winner galleryCount=1 expected, got %d", res.count)
		}
		res.manifest.Discard()
	}
	if wins != 1 {
		t.Fatalf("expected exactly 1 claim winner, got %d", wins)
	}
}

// TestCancelledDirectExportLeavesNoTempFiles covers both a pre-cancelled request
// and a mid-stream cancellation: the manifest temp file, the archive metadata
// temp files, and any export .tmp file are gone, and the job fails cleanly.
func TestCancelledDirectExportLeavesNoTempFiles(t *testing.T) {
	svc, cfgStore, database, _, _, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "cx-1", "one", "cx-1.png")
	seedGalleryImage(t, database, cfg, "cx-2", "two", "cx-2.png")

	// Route the archive's metadata temp files into a directory we can inspect.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	assertNoTempFiles := func(stage string) {
		t.Helper()
		entries, err := os.ReadDir(TrustedJobDir(cfg, KindExport))
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read exports dir: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "gallery-manifest-") || strings.HasSuffix(e.Name(), ".tmp") {
				t.Fatalf("%s: leftover temp file in exports dir: %s", stage, e.Name())
			}
		}
		tmpEntries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("read tmp dir: %v", err)
		}
		for _, e := range tmpEntries {
			if strings.HasPrefix(e.Name(), "gallery-metadata-") || strings.HasPrefix(e.Name(), "gallery-skipped-") {
				t.Fatalf("%s: leftover archive temp file: %s", stage, e.Name())
			}
		}
	}

	// (a) Pre-cancelled request context.
	slot, err := svc.StartDirectExport(ctx)
	if err != nil {
		t.Fatalf("StartDirectExport: %v", err)
	}
	manifest, _, claimedJob, err := svc.PrepareDirectDownload(ctx, slot.JobID)
	if err != nil {
		t.Fatalf("PrepareDirectDownload: %v", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	rec := httptest.NewRecorder()
	svc.StreamDirectExportZip(cancelledCtx, rec, manifest, "gpt-images", galleryarchive.ExportOptions{RequestedCount: 2}, claimedJob, false)
	fin, err := svc.GetJob(ctx, KindExportDirect, slot.JobID)
	if err != nil || fin.Status != "error" {
		t.Fatalf("expected failed direct job, got %+v err=%v", fin, err)
	}
	assertNoTempFiles("pre-cancelled")

	// (b) Cancel between streamed rows: the per-row progress emit cancels the
	// context after the first exported row, so the second row must abort
	// mid-stream. (The archive writer buffers small outputs internally, so a
	// write-triggered cancel would only fire at the final flush; the per-row
	// ctx check is the abort mechanism under cancellation.)
	slot2, err := svc.StartDirectExport(ctx)
	if err != nil {
		t.Fatalf("StartDirectExport #2: %v", err)
	}
	manifest2, _, claimedJob2, err := svc.PrepareDirectDownload(ctx, slot2.JobID)
	if err != nil {
		t.Fatalf("PrepareDirectDownload #2: %v", err)
	}
	midCtx, midCancel := context.WithCancel(ctx)
	progressEmits := 0
	rec2 := httptest.NewRecorder()
	svc.StreamDirectExportZip(midCtx, rec2, manifest2, "gpt-images", galleryarchive.ExportOptions{
		RequestedCount: 2,
		Progress: func(map[string]any) {
			progressEmits++
			// Emit 1 is the initial preparing event; emit 2 is row one.
			if progressEmits == 2 {
				midCancel()
			}
		},
	}, claimedJob2, false)
	midCancel()
	fin2, err := svc.GetJob(ctx, KindExportDirect, slot2.JobID)
	if err != nil || fin2.Status != "error" {
		t.Fatalf("expected failed direct job after mid-stream cancel, got %+v err=%v", fin2, err)
	}
	// emits == 2 (initial preparing + row one) proves exactly one row was
	// exported before row two hit the cancelled-context check.
	if progressEmits != 2 {
		t.Fatalf("expected 2 progress emits (initial + first row), got %d", progressEmits)
	}
	assertNoTempFiles("mid-stream-cancel")
}

// TestPrepareBatchDownloadManifestAndStream covers both direct batch-download
// modes end to end: selection-token (file missing at preflight) and explicit IDs
// (gallery row missing), including header counts, metadata skipped[] order, and
// slot deletion on finish.
func TestPrepareBatchDownloadManifestAndStream(t *testing.T) {
	svc, cfgStore, database, _, _, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "b1", "one", "b1.png")
	seedGalleryImage(t, database, cfg, "b2", "two", "b2.png")
	seedGalleryImage(t, database, cfg, "b3", "three", "b3.png")
	if err := os.Remove(filepath.Join(cfg.ImagesDir, "b3.png")); err != nil {
		t.Fatalf("remove b3.png: %v", err)
	}

	// Selection-token mode over the whole gallery.
	tok, err := svc.CreateSelectionToken(ctx, galleryschema.GallerySelectionTokenRequest{})
	if err != nil {
		t.Fatalf("CreateSelectionToken: %v", err)
	}
	plan, err := svc.PrepareBatchDownload(ctx, galleryschema.GalleryBatchRequest{SelectionToken: &tok.SelectionToken})
	if err != nil {
		t.Fatalf("PrepareBatchDownload: %v", err)
	}
	if plan.RequestedCount != 3 {
		t.Fatalf("expected requestedCount 3, got %d", plan.RequestedCount)
	}
	if plan.Manifest == nil || plan.Manifest.MatchedCount != 3 || plan.Manifest.ExportableCount != 2 || plan.Manifest.SkippedCount != 1 {
		t.Fatalf("unexpected preflight: %+v", plan.Manifest)
	}

	rec := httptest.NewRecorder()
	svc.StreamDirectExportZip(ctx, rec, plan.Manifest, "gpt-images-selected", galleryarchive.ExportOptions{
		RequestedCount: plan.RequestedCount,
		InitialSkipped: plan.Skipped,
	}, plan.Slot, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Gallery-Exported-Count"); got != "2" {
		t.Fatalf("exported count header = %q, want 2", got)
	}
	if got := rec.Header().Get("X-Gallery-Missing-Count"); got != "1" {
		t.Fatalf("missing count header = %q, want 1", got)
	}
	zr := openZipBytes(t, rec.Body.Bytes())
	if want := []string{"images/b2.png", "images/b1.png"}; !reflect.DeepEqual(zipImageNames(zr), want) {
		t.Fatalf("zip entries mismatch: %v", zipImageNames(zr))
	}
	meta := parseExportMetadata(t, readZipEntryBytes(t, zr, "metadata.json"))
	if len(meta.Skipped) != 1 || meta.Skipped[0]["id"] != "b3" || meta.Skipped[0]["reason"] != "image_file_missing" {
		t.Fatalf("unexpected skipped section: %v", meta.Skipped)
	}
	if _, err := svc.GetJob(ctx, KindExportDirect, plan.Slot.JobID); err == nil {
		t.Fatalf("expected direct slot deleted after streaming")
	}
	if plan.Manifest.Path != "" {
		t.Fatalf("manifest not discarded after streaming")
	}

	// Explicit-ID mode with a missing gallery row.
	ids := []string{"b1", "gone"}
	plan2, err := svc.PrepareBatchDownload(ctx, galleryschema.GalleryBatchRequest{IDs: ids})
	if err != nil {
		t.Fatalf("PrepareBatchDownload ids: %v", err)
	}
	if plan2.RequestedCount != 2 {
		t.Fatalf("expected requestedCount 2, got %d", plan2.RequestedCount)
	}
	if len(plan2.Skipped) != 1 || plan2.Skipped[0].ID == nil || *plan2.Skipped[0].ID != "gone" {
		t.Fatalf("unexpected initial skipped: %v", plan2.Skipped)
	}
	rec2 := httptest.NewRecorder()
	svc.StreamDirectExportZip(ctx, rec2, plan2.Manifest, "gpt-images-selected", galleryarchive.ExportOptions{
		RequestedCount: plan2.RequestedCount,
		InitialSkipped: plan2.Skipped,
	}, plan2.Slot, true)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if got := rec2.Header().Get("X-Gallery-Exported-Count"); got != "1" {
		t.Fatalf("exported count header = %q, want 1", got)
	}
	if got := rec2.Header().Get("X-Gallery-Missing-Count"); got != "1" {
		t.Fatalf("missing count header = %q, want 1", got)
	}
	meta2 := parseExportMetadata(t, readZipEntryBytes(t, openZipBytes(t, rec2.Body.Bytes()), "metadata.json"))
	if len(meta2.Skipped) != 1 || meta2.Skipped[0]["id"] != "gone" || meta2.Skipped[0]["reason"] != "gallery_entry_missing" {
		t.Fatalf("unexpected skipped section: %v", meta2.Skipped)
	}
	if len(meta2.Images) != 1 || meta2.Images[0]["id"] != "b1" {
		t.Fatalf("unexpected images: %v", meta2.Images)
	}
}
