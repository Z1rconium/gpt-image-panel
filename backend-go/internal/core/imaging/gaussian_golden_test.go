package imaging

import (
	"crypto/sha256"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Fixed-sample manifest for the Gaussian blur (plan go-gaussian-purego-2026-12-17
// §4 固定样本). The manifest was generated once through the production C entry
// and is read-only from then on: normal tests recompute every input from the
// deterministic generator below, compare the input SHA-256 first, then the
// output SHA-256. Missing, duplicate, unconsumed or mismatched entries all
// fail. NEVER regenerate the manifest from candidate output.
//
// Line format (space-separated, 9 fields):
//
//	name w h radius genVersion seed kind inputSHA256 outputSHA256
//
// radius uses strconv.FormatFloat(r, 'g', -1, 64) so it round-trips exactly.
const gaussianGoldenGenVersion = "gaussian-golden-gen-v1"

var gaussianGoldenPath = filepath.Join("testdata", "gaussian_golden.sha256")

type gaussianGoldenCase struct {
	name   string
	w, h   int
	radius float64
	seed   int64
	kind   string
}

// gaussianGoldenCases is the fixed sample set. It covers the two production
// call paths (chroma radius 0.8 on binary masks, paste-back large and
// half-integer radii), degenerate shapes, and row-run patterns that exercise
// the ring dedup and group shortcut.
func gaussianGoldenCases() []gaussianGoldenCase {
	return []gaussianGoldenCase{
		{"tiny_1x1", 1, 1, 0.8, 101, "gray"},
		{"tiny_3x2", 3, 2, 0.8, 102, "gray"},
		{"single_row", 17, 1, 1.5, 103, "gray"},
		{"single_col", 1, 17, 1.5, 104, "gray"},
		{"radius_exceeds_shape", 8, 3, 4.0, 105, "gray"},
		{"wide", 129, 5, 1.0, 106, "gray"},
		{"gray_r08", 64, 48, 0.8, 107, "gray"},
		{"gray_r2", 128, 96, 2.0, 108, "gray"},
		{"gray_r2_5", 53, 37, 2.5, 109, "gray"},
		{"binary_chroma_r08", 256, 256, 0.8, 110, "binary"},
		{"binary_pasteback_r8", 512, 384, 8.0, 111, "binary"},
		{"binary_pasteback_r4_5", 300, 200, 4.5, 112, "binary"},
		{"checker_r1_2", 64, 64, 1.2, 113, "checker"},
		{"bands_r4", 128, 128, 4.0, 114, "bands"},
		{"circle_r3_5", 200, 200, 3.5, 115, "circle"},
		{"flat_runs_r4", 64, 64, 4.0, 116, "flat"},
	}
}

// gaussianGoldenInput deterministically builds the case input. math/rand's
// stream is fixed for a given seed, so inputs are identical on every platform;
// the manifest records the input hash so a generator drift fails before any
// output comparison.
func gaussianGoldenInput(tc gaussianGoldenCase) []byte {
	src := make([]byte, tc.w*tc.h)
	switch tc.kind {
	case "gray":
		rng := rand.New(rand.NewSource(tc.seed))
		for i := range src {
			src[i] = byte(rng.Intn(256))
		}
	case "binary":
		rng := rand.New(rand.NewSource(tc.seed))
		for i := range src {
			if rng.Intn(256) < 128 {
				src[i] = 255
			}
		}
	case "checker":
		for y := 0; y < tc.h; y++ {
			for x := 0; x < tc.w; x++ {
				if (x/16+y/16+int(tc.seed))%2 == 0 {
					src[y*tc.w+x] = 255
				}
			}
		}
	case "bands":
		for y := 0; y < tc.h; y++ {
			v := byte((y/16)*37 + int(tc.seed)%251)
			for x := 0; x < tc.w; x++ {
				src[y*tc.w+x] = v
			}
		}
	case "circle":
		cx, cy := float64(tc.w)/2, float64(tc.h)/2
		r := float64(min(tc.w, tc.h)) / 3
		for y := 0; y < tc.h; y++ {
			for x := 0; x < tc.w; x++ {
				dx, dy := float64(x)-cx, float64(y)-cy
				if dx*dx+dy*dy <= r*r {
					src[y*tc.w+x] = 255
				}
			}
		}
	case "flat":
		for y := 0; y < tc.h; y++ {
			var v byte
			if y >= tc.h/4 && y < 3*tc.h/4 {
				v = 255
			}
			for x := 0; x < tc.w; x++ {
				src[y*tc.w+x] = v
			}
		}
	default:
		panic("unknown golden kind " + tc.kind)
	}
	return src
}

func gaussianGoldenLine(tc gaussianGoldenCase, inputSum, outputSum [32]byte) string {
	return fmt.Sprintf("%s %d %d %s %s %d %s %x %x",
		tc.name, tc.w, tc.h, strconv.FormatFloat(tc.radius, 'g', -1, 64),
		gaussianGoldenGenVersion, tc.seed, tc.kind, inputSum, outputSum)
}

// TestGaussianGoldenWrite regenerates the manifest through the production
// entry. It runs only when GAUSSIAN_GOLDEN_WRITE=1 is set explicitly and was
// used exactly once, on the C entry, before the pure-Go switch; it is removed
// at switch time so the baseline can never be refreshed from candidate output.
func TestGaussianGoldenWrite(t *testing.T) {
	if os.Getenv("GAUSSIAN_GOLDEN_WRITE") != "1" {
		t.Skip("set GAUSSIAN_GOLDEN_WRITE=1 to regenerate the manifest (C entry only)")
	}
	var b strings.Builder
	for _, tc := range gaussianGoldenCases() {
		src := gaussianGoldenInput(tc)
		out := gaussianBlurGray(src, tc.w, tc.h, tc.radius)
		b.WriteString(gaussianGoldenLine(tc, sha256.Sum256(src), sha256.Sum256(out)))
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(gaussianGoldenPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gaussianGoldenPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s (%d cases)", gaussianGoldenPath, len(gaussianGoldenCases()))
}

// TestGaussianGoldenManifest verifies the production entry against the
// read-only fixed-sample manifest: input hashes first (cross-platform input
// drift fails here), then output hashes. Every manifest line must correspond
// to exactly one case and every case must be consumed.
func TestGaussianGoldenManifest(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(gaussianGoldenPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	type entry struct {
		tc               gaussianGoldenCase
		inputSum, outSum string
	}
	entries := map[string]entry{}
	for ln, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 9 {
			t.Fatalf("line %d: want 9 fields, got %d: %q", ln+1, len(f), line)
		}
		w, err1 := strconv.Atoi(f[1])
		h, err2 := strconv.Atoi(f[2])
		radius, err3 := strconv.ParseFloat(f[3], 64)
		seed, err4 := strconv.ParseInt(f[5], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			t.Fatalf("line %d: bad numeric fields: %q", ln+1, line)
		}
		if f[4] != gaussianGoldenGenVersion {
			t.Fatalf("line %d: generator version %q, want %q (regenerate inputs deliberately, never from candidate output)",
				ln+1, f[4], gaussianGoldenGenVersion)
		}
		if _, dup := entries[f[0]]; dup {
			t.Fatalf("line %d: duplicate case %q", ln+1, f[0])
		}
		entries[f[0]] = entry{
			tc:       gaussianGoldenCase{name: f[0], w: w, h: h, radius: radius, seed: seed, kind: f[6]},
			inputSum: f[7],
			outSum:   f[8],
		}
	}

	consumed := map[string]bool{}
	for _, tc := range gaussianGoldenCases() {
		e, ok := entries[tc.name]
		if !ok {
			t.Errorf("case %q missing from manifest", tc.name)
			continue
		}
		consumed[tc.name] = true
		if e.tc != tc {
			t.Errorf("case %q: manifest params %+v differ from code %+v", tc.name, e.tc, tc)
			continue
		}
		src := gaussianGoldenInput(tc)
		inputSum := fmt.Sprintf("%x", sha256.Sum256(src))
		if inputSum != e.inputSum {
			t.Errorf("case %q: input sha256 %s, manifest %s (input drift across platforms or generator change)",
				tc.name, inputSum, e.inputSum)
			continue
		}
		out := gaussianBlurGray(src, tc.w, tc.h, tc.radius)
		outSum := fmt.Sprintf("%x", sha256.Sum256(out))
		if outSum != e.outSum {
			t.Errorf("case %q: output sha256 %s, manifest %s", tc.name, outSum, e.outSum)
		}
	}
	for name := range entries {
		if !consumed[name] {
			t.Errorf("manifest case %q is not consumed by any coded case", name)
		}
	}
}
