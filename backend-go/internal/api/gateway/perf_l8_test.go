package gateway

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
)

func percentileFloat64(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func make2KTestPNG(w, h int, seed byte) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		off := y * img.Stride
		for x := 0; x < w; x++ {
			img.Pix[off+x*4+0] = byte((x + int(seed)) % 256)
			img.Pix[off+x*4+1] = byte((y + int(seed)*3) % 256)
			img.Pix[off+x*4+2] = byte((x ^ y) % 256)
			img.Pix[off+x*4+3] = 240
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func readProcRSSBytes(pid int) (int64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return kb * 1024, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("VmRSS not found in /proc/%d/status", pid)
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestL8PerformanceComparison(t *testing.T) {
	if os.Getenv("RUN_GO_BENCHMARKS") != "true" {
		t.Skip("set RUN_GO_BENCHMARKS=true to run L8 end-to-end Go performance suite")
	}

	if err := imaging.InitVips(); err != nil {
		t.Fatalf("InitVips: %v", err)
	}

	// 1. Cold startup & Idle RSS of standalone Go binary
	goRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Dir(goRoot)
	binPath := os.Getenv("GO_L8_BACKEND_BIN")
	if binPath == "" {
		binPath = filepath.Join(t.TempDir(), "gpt-image-panel")
		buildCmd := exec.Command("go", "build", "-tags", "sqlite_fts5", "-pgo=auto", "-o", binPath, "./cmd/gpt-image-panel")
		buildCmd.Dir = goRoot
		if out, berr := buildCmd.CombinedOutput(); berr != nil {
			t.Fatalf("go build failed: %v\n%s", berr, string(out))
		}
	}

	const startupRuns = 5
	startupMs := make([]float64, 0, startupRuns)
	var idleRSSMB float64
	client := &http.Client{Timeout: 2 * time.Second}

	for run := 0; run < startupRuns; run++ {
		tmp := t.TempDir()
		port := freeLocalPort(t)
		cmd := exec.Command(binPath, "serve")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(),
			"GRANIAN_HOST=127.0.0.1",
			fmt.Sprintf("GRANIAN_PORT=%d", port),
			"DATA_DIR="+filepath.Join(tmp, "data"),
			"DATABASE_FILE="+filepath.Join(tmp, "data", "app.sqlite3"),
			"IMAGES_DIR="+filepath.Join(tmp, "images"),
			"THUMBNAILS_DIR="+filepath.Join(tmp, "images", "thumbs"),
			"MASKS_DIR="+filepath.Join(tmp, "images", "masks"),
			"ALLOW_UNAUTHENTICATED=true",
		)
		started := time.Now()
		if err := cmd.Start(); err != nil {
			t.Fatalf("start binary: %v", err)
		}
		healthy := false
		for time.Since(started) < 10*time.Second {
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					healthy = true
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		elapsed := float64(time.Since(started).Nanoseconds()) / 1e6
		if !healthy {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("binary run %d did not become healthy", run)
		}
		startupMs = append(startupMs, elapsed)
		if run == startupRuns-1 {
			time.Sleep(200 * time.Millisecond)
			if rss, rerr := readProcRSSBytes(cmd.Process.Pid); rerr == nil {
				idleRSSMB = float64(rss) / (1024 * 1024)
			}
		}
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
	}
	slices.Sort(startupMs)
	t.Logf("L8_STARTUP_MS p50=%.2f p95=%.2f (python_baseline=1281.76)",
		percentileFloat64(startupMs, 0.50), percentileFloat64(startupMs, 0.95))
	t.Logf("L8_IDLE_RSS_MB=%.2f (python_baseline=117.93)", idleRSSMB)

	// 2. 2048x2048 RGBA PNG Thumbnail throughput (single-worker & multi-core)
	png2k := make2KTestPNG(2048, 2048, 17)
	const singleThumbRuns = 12
	thumbLat := make([]float64, 0, singleThumbRuns)
	thumbStart := time.Now()
	for i := 0; i < singleThumbRuns; i++ {
		s := time.Now()
		webp, _, _, _, err := imaging.RenderThumbnailWebP(png2k, 512, 100_000_000)
		if err != nil || len(webp) == 0 {
			t.Fatalf("RenderThumbnailWebP failed: %v", err)
		}
		thumbLat = append(thumbLat, float64(time.Since(s).Nanoseconds())/1e6)
	}
	singleRate := float64(singleThumbRuns) / time.Since(thumbStart).Seconds()
	slices.Sort(thumbLat)
	t.Logf("L8_THUMB_2K_SINGLE img_s=%.2f p50=%.2fms p95=%.2fms (python_baseline=5.32 img/s)",
		singleRate, percentileFloat64(thumbLat, 0.50), percentileFloat64(thumbLat, 0.95))

	workers := runtime.GOMAXPROCS(0)
	const perWorkerThumbs = 4
	multiStart := time.Now()
	var thumbWG sync.WaitGroup
	for w := 0; w < workers; w++ {
		thumbWG.Add(1)
		go func() {
			defer thumbWG.Done()
			for i := 0; i < perWorkerThumbs; i++ {
				if _, _, _, _, err := imaging.RenderThumbnailWebP(png2k, 512, 100_000_000); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	thumbWG.Wait()
	multiRate := float64(workers*perWorkerThumbs) / time.Since(multiStart).Seconds()
	t.Logf("L8_THUMB_2K_MULTICORE workers=%d img_s=%.2f", workers, multiRate)

	// 3. 2048x2048 Masked Edit Paste-Back latency (8 iterations)
	primary2k := make2KTestPNG(2048, 2048, 42)
	// Keep-region pixels stay aligned with primary2k while masked center [256..1792) changes.
	resImg := image.NewNRGBA(image.Rect(0, 0, 2048, 2048))
	for y := 0; y < 2048; y++ {
		off := y * resImg.Stride
		for x := 0; x < 2048; x++ {
			seed := byte(42)
			if x >= 256 && x < 1792 && y >= 256 && y < 1792 {
				seed = 99
			}
			resImg.Pix[off+x*4+0] = byte((x + int(seed)) % 256)
			resImg.Pix[off+x*4+1] = byte((y + int(seed)*3) % 256)
			resImg.Pix[off+x*4+2] = byte((x ^ y) % 256)
			resImg.Pix[off+x*4+3] = 240
		}
	}
	var resBuf bytes.Buffer
	_ = png.Encode(&resBuf, resImg)
	result2k := resBuf.Bytes()

	maskImg := image.NewNRGBA(image.Rect(0, 0, 2048, 2048))
	for y := 0; y < 2048; y++ {
		off := y * maskImg.Stride
		for x := 0; x < 2048; x++ {
			if x >= 256 && x < 1792 && y >= 256 && y < 1792 {
				maskImg.Pix[off+x*4+3] = 0
			} else {
				maskImg.Pix[off+x*4+3] = 255
			}
		}
	}
	var maskBuf bytes.Buffer
	_ = png.Encode(&maskBuf, maskImg)
	mask2k := maskBuf.Bytes()
	if corpusDir := os.Getenv("L8_CORPUS_OUT"); corpusDir != "" {
		for name, data := range map[string][]byte{
			"thumbnail.png": png2k, "primary.png": primary2k, "result.png": result2k, "mask.png": mask2k,
		} {
			if err := os.WriteFile(filepath.Join(corpusDir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	pbOpts := imaging.PasteBackOptions{OutputFormat: "png"}

	pbLat := make([]float64, 0, 8)
	for i := 0; i < 8; i++ {
		s := time.Now()
		out, status, _, err := imaging.PasteBackBytes(result2k, primary2k, mask2k, pbOpts, 50<<20, 100_000_000)
		if err != nil || len(out) == 0 || status != "applied" {
			t.Fatalf("PasteBackBytes failed: status=%q err=%v", status, err)
		}
		pbLat = append(pbLat, float64(time.Since(s).Nanoseconds())/1e6)
	}
	slices.Sort(pbLat)
	t.Logf("L8_PASTEBACK_2K p50=%.2fms p95=%.2fms (python_baseline=1524.06ms p50 / 1634.71ms p95)",
		percentileFloat64(pbLat, 0.50), percentileFloat64(pbLat, 0.95))

	// 4. Single-instance KeyedFeed SSE fanout (100 and 1,000 subscribers x 20 events)
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(128)
	topo := ssefeed.NewInstanceTopology("go-l8-1", 60*time.Second)
	topo.UpdateOtherWorkers(0)

	for _, subCount := range []int{100, 1000} {
		feed := ssefeed.NewKeyedFeed("l8", cfgStore, metrics, nil, "", 50*time.Millisecond, nil, nil)
		feed.SetTopology(topo)
		ctx, cancel := context.WithCancel(context.Background())
		subs := make([]chan ssefeed.Event, 0, subCount)
		unsubs := make([]func(), 0, subCount)
		for i := 0; i < subCount; i++ {
			ch, unsub := feed.Subscribe(ctx, "job-1")
			subs = append(subs, ch)
			unsubs = append(unsubs, unsub)
		}
		lat := make([]float64, 0, 20)
		for evIdx := 0; evIdx < 20; evIdx++ {
			s := time.Now()
			feed.Publish("job-1", ssefeed.Event{Event: "job", Data: evIdx})
			for _, ch := range subs {
				<-ch
			}
			lat = append(lat, float64(time.Since(s).Nanoseconds())/1e6)
		}
		for _, unsub := range unsubs {
			unsub()
		}
		cancel()
		feed.Wait()
		slices.Sort(lat)
		t.Logf("L8_SSE_FANOUT subs=%d p50=%.3fms p95=%.3fms",
			subCount, percentileFloat64(lat, 0.50), percentileFloat64(lat, 0.95))
	}
}
