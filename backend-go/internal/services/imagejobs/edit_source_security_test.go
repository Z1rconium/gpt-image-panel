package imagejobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func makeNoisyTestPNG(t *testing.T, w, h int, seed int64) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = byte(rng.Intn(256))
		img.Pix[i+1] = byte(rng.Intn(256))
		img.Pix[i+2] = byte(rng.Intn(256))
		img.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func exifJPEGFixture(t *testing.T, orientation int) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "exif_orientation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases []struct {
			Orientation int    `json:"orientation"`
			JPEGB64     string `json:"jpeg_b64"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, tc := range golden.Cases {
		if tc.Orientation == orientation {
			jpeg, err := base64.StdEncoding.DecodeString(tc.JPEGB64)
			if err != nil {
				t.Fatal(err)
			}
			return jpeg
		}
	}
	t.Fatalf("orientation %d fixture not found", orientation)
	return nil
}

func requireNormalizeMemoryRejection(t *testing.T, svc *Service, ctx context.Context, jpeg []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "oriented.jpg")
	if err := os.WriteFile(path, jpeg, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := svc.NormalizeStagedEditSource(ctx, path, "oriented.jpg", "image/jpeg", nil)
	var domErr *domainerr.DomainError
	if !errors.As(err, &domErr) || domErr.Status != http.StatusTooManyRequests {
		t.Fatalf("normalization error=%v, want HTTP 429", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != string(jpeg) {
		t.Fatal("rejected normalization changed the original file")
	}
}

func TestNormalizeStagedEditSourceRejectsInputMemoryPressure(t *testing.T) {
	svc, _, cfgStore, _ := newTestImageJobsService(t, nil)
	svc.upstream = upstream.NewService(cfgStore, svc.pool, httpx.NewMemoryBudget(1))
	requireNormalizeMemoryRejection(t, svc, context.Background(), exifJPEGFixture(t, 6))
}

func TestNormalizeStagedEditSourceRejectsDecodeMemoryPressure(t *testing.T) {
	svc, _, cfgStore, _ := newTestImageJobsService(t, nil)
	jpeg := exifJPEGFixture(t, 6)
	// Admit the complete compressed input, leaving no capacity for the decoded
	// working planes. The try-reservation must fail instead of waiting behind
	// the input; the context is only a regression guard against a blocking wait.
	svc.upstream = upstream.NewService(cfgStore, svc.pool, httpx.NewMemoryBudget(int64(len(jpeg))))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	requireNormalizeMemoryRejection(t, svc, ctx, jpeg)
}

func TestEXIFStagingReservationSettlesToNormalizedSize(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	ctx := context.Background()
	reservation, err := svc.AcquireEditUploadReservation(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	jpeg := exifJPEGFixture(t, 6)
	src, err := svc.CopyEditSourceStreamToTemp(
		ctx,
		bytes.NewReader(jpeg),
		"oriented.jpg",
		"image/jpeg",
		"empty image",
		"image too large",
		"read failed",
		svc.maxUploadBytes(),
		true,
		nil,
		"",
		reservation,
	)
	if err != nil {
		reservation.Release()
		t.Fatalf("stage EXIF image: %v", err)
	}
	defer func() {
		CleanupEditSources([]EditImageSource{src})
		reservation.Release()
	}()
	if src.ByteSize == int64(len(jpeg)) {
		t.Fatalf("fixture did not rewrite size: raw=%d normalized=%d", len(jpeg), src.ByteSize)
	}
	if reservation.ReservedBytes() != src.ByteSize {
		t.Fatalf("reservation=%d normalized size=%d; replacement was counted twice", reservation.ReservedBytes(), src.ByteSize)
	}
	var stored int64
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, reservation.ID()).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	if stored != src.ByteSize {
		t.Fatalf("stored reservation=%d normalized size=%d", stored, src.ByteSize)
	}
}

func TestGalleryStagingReservationSharedAcrossServices(t *testing.T) {
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)
	cfg := cfgStore.Load()
	cfg.MaxPendingEditSourceMB = 1
	cfgStore.Swap(cfg)

	// A second service and store instance share the same SQLite authority.
	svc2 := NewService(Dependencies{
		CfgStore:   cfgStore,
		DB:         database,
		Store:      ijstore.NewStore(database, svc.metrics),
		Gallery:    svc.gallery,
		Settings:   svc.settings,
		Coord:      svc.coord,
		ClientPool: svc.pool,
		Metrics:    svc.metrics,
	})
	ctx := context.Background()
	firstPNG := makeNoisyTestPNG(t, 512, 512, 1)
	secondPNG := makeNoisyTestPNG(t, 512, 512, 2)
	if len(firstPNG) >= 1024*1024 || len(secondPNG) >= 1024*1024 || len(firstPNG)+len(secondPNG) <= 1024*1024 {
		t.Fatalf("fixture sizes do not exercise shared budget: %d + %d", len(firstPNG), len(secondPNG))
	}
	if _, err := svc.gallery.AddToGallery(ctx, firstPNG, "reserved-first", "first", "auto", "reserved-first.png", nil); err != nil {
		t.Fatalf("add first gallery image: %v", err)
	}
	if _, err := svc.gallery.AddToGallery(ctx, secondPNG, "reserved-second", "second", "auto", "reserved-second.png", nil); err != nil {
		t.Fatalf("add second gallery image: %v", err)
	}

	firstRes, err := svc.AcquireEditUploadReservation(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer firstRes.Release()
	secondRes, err := svc2.AcquireEditUploadReservation(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer secondRes.Release()

	first, err := svc.ReadGalleryEditSource(ctx, "reserved-first", nil, firstRes)
	if err != nil {
		t.Fatalf("first individually valid staging failed: %v", err)
	}
	defer CleanupEditSources([]EditImageSource{first})
	if firstRes.ReservedBytes() != first.ByteSize {
		t.Fatalf("first reservation=%d staged=%d", firstRes.ReservedBytes(), first.ByteSize)
	}
	if _, err := svc2.ReadGalleryEditSource(ctx, "reserved-second", nil, secondRes); !isEditUploadReservationErr(err) {
		t.Fatalf("second staging error=%v, want reservation rejection", err)
	}
	if secondRes.ReservedBytes() != 0 {
		t.Fatalf("rejected staging reservation grew to %d", secondRes.ReservedBytes())
	}
	entries, err := os.ReadDir(svc.EditSourcesTempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(first.TempPath) {
		t.Fatalf("temp files after rejected copy = %v, want only first %q", entries, filepath.Base(first.TempPath))
	}
}
