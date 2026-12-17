package imaging

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"testing"
)

// Coexistence tests for the pure-Go Gaussian candidate (plan
// go-gaussian-purego-2026-12-17 §4 并存). The production entry still points at
// the C kernel; every test here compares the C entry, the pure-Go candidate
// and the independent references byte-for-byte on the same platform. Any
// divergence stops the switch (plan §3.4) and must be investigated with the
// explicit-rounding diagnostic reference and both sides' assembly.
//
// At switch time the C-comparison parts are removed; the reference, golden,
// boundary and reuse coverage stays.

// requireBlurAgreement asserts that the production C entry, the pure-Go
// candidate, the independent full-plane reference and the explicit-rounding
// diagnostic reference all produce identical output, reporting case, seed,
// coordinate and all four values on the first mismatch.
func requireBlurAgreement(t *testing.T, name string, src []byte, w, h int, radius float64) {
	t.Helper()
	cOut := gaussianBlurGray(src, w, h, radius)
	goOut := gaussianBlurGrayPureGo(src, w, h, radius)
	refOut := referenceBlurGray(src, w, h, radius)
	expOut := referenceBlurGrayExplicit(src, w, h, radius)
	for i := range cOut {
		if cOut[i] != goOut[i] || cOut[i] != refOut[i] || cOut[i] != expOut[i] {
			t.Fatalf("%s: pixel %d (x=%d y=%d) input=%d radius=%v: C=%d pureGo=%d reference=%d explicitRef=%d",
				name, i, i%w, i/w, src[i], radius, cOut[i], goOut[i], refOut[i], expOut[i])
		}
	}
}

// TestGaussianPureGoThreeWay runs the nine canonical ring inputs through all
// four implementations (plan §4 并存: 复用 gaussian_ring_test.go 的九组输入).
func TestGaussianPureGoThreeWay(t *testing.T) {
	t.Parallel()
	for _, tc := range ringBlurCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := ringBlurInput(tc)
			requireBlurAgreement(t, fmt.Sprintf("case=%s seed=%d", tc.name, tc.seed), src, tc.w, tc.h, tc.radius)
		})
	}
}

// TestGaussianPureGoBypassAndFullWrite covers the bypass contract (empty
// input, zero and negative radius copy src into dst and leave src untouched)
// and full dst coverage: a dst prefilled with 0x00 or 0xff — including dirty
// pooled buffers — must end up byte-identical to a fresh allocation.
func TestGaussianPureGoBypassAndFullWrite(t *testing.T) {
	t.Parallel()

	entries := []struct {
		name string
		into func(src, dst []byte, w, h int, radius float64)
	}{
		{"C", gaussianBlurGrayInto},
		{"pureGo", gaussianBlurGrayIntoPureGo},
	}

	rng := rand.New(rand.NewSource(99))
	src := make([]byte, 8*8)
	for i := range src {
		src[i] = byte(rng.Intn(256))
	}
	srcClone := bytes.Clone(src)

	bypass := []struct {
		name   string
		src    []byte
		w, h   int
		radius float64
	}{
		{"empty", nil, 0, 0, 0.8},
		{"zero_radius", src, 8, 8, 0},
		{"negative_radius", src, 8, 8, -2.5},
	}
	for _, e := range entries {
		for _, tc := range bypass {
			for _, fill := range []byte{0x00, 0xff} {
				dst := make([]byte, len(tc.src))
				for i := range dst {
					dst[i] = fill
				}
				want := bytes.Clone(dst)
				copy(want, tc.src)
				e.into(tc.src, dst, tc.w, tc.h, tc.radius)
				if !bytes.Equal(dst, want) {
					t.Errorf("%s bypass %s fill=%#02x: dst altered beyond copy(src)", e.name, tc.name, fill)
				}
			}
		}
		if !bytes.Equal(src, srcClone) {
			t.Fatalf("%s: bypass modified src", e.name)
		}
	}

	// Full write: 1x1 and a normal shape, dst prefilled with both fill bytes
	// and with a dirty pooled buffer, must match a fresh allocation exactly.
	full := []struct {
		name   string
		w, h   int
		radius float64
	}{
		{"one_pixel", 1, 1, 0.8},
		{"normal", 64, 48, 1.2},
	}
	for _, e := range entries {
		for _, tc := range full {
			src := make([]byte, tc.w*tc.h)
			rng := rand.New(rand.NewSource(7))
			for i := range src {
				src[i] = byte(rng.Intn(256))
			}
			srcClone := bytes.Clone(src)
			fresh := make([]byte, len(src))
			e.into(src, fresh, tc.w, tc.h, tc.radius)
			for _, fill := range []byte{0x00, 0xff, 0xab} {
				dst := make([]byte, len(src))
				for i := range dst {
					dst[i] = fill
				}
				e.into(src, dst, tc.w, tc.h, tc.radius)
				if !bytes.Equal(dst, fresh) {
					t.Errorf("%s %s fill=%#02x: dirty dst not fully overwritten", e.name, tc.name, fill)
				}
			}
			// Dirty pooled buffer: the NoZero pool hands back whatever the
			// previous borrower left behind.
			pooled, wasPooled := acquirePooledBytesNoZero(len(src))
			for i := range pooled {
				pooled[i] = 0xcd
			}
			releasePooledBytes(pooled, wasPooled)
			dst, pooled2 := acquirePooledBytesNoZero(len(src))
			e.into(src, dst, tc.w, tc.h, tc.radius)
			if !bytes.Equal(dst, fresh) {
				t.Errorf("%s %s: pooled dirty dst not fully overwritten", e.name, tc.name)
			}
			releasePooledBytes(dst, pooled2)
			if !bytes.Equal(src, srcClone) {
				t.Errorf("%s %s: blur modified src", e.name, tc.name)
			}
		}
	}
}

// TestGaussianPureGoClampWrap exercises edge clamping and ring wraparound:
// width and height each take 1, r, 2r, 2r+1, 2r+2 (including r exceeding both
// dimensions), with corner pulses and first/last-row discontinuities.
func TestGaussianPureGoClampWrap(t *testing.T) {
	t.Parallel()

	patterns := []struct {
		name string
		gen  func(w, h int, seed int64) []byte
	}{
		{"corner_pulse", func(w, h int, seed int64) []byte {
			src := make([]byte, w*h)
			src[0] = 255
			return src
		}},
		{"row_discontinuity", func(w, h int, seed int64) []byte {
			src := make([]byte, w*h)
			for x := 0; x < w; x++ {
				src[x] = 255
				src[(h-1)*w+x] = 255
			}
			return src
		}},
		{"random", func(w, h int, seed int64) []byte {
			src := make([]byte, w*h)
			rng := rand.New(rand.NewSource(seed))
			for i := range src {
				src[i] = byte(rng.Intn(256))
			}
			return src
		}},
	}

	for _, radius := range []float64{2.0, 5.0} {
		r := int(math.Ceil(radius * 3))
		sizes := []int{1, r, 2 * r, 2*r + 1, 2*r + 2}
		for _, w := range sizes {
			for _, h := range sizes {
				for pi, p := range patterns {
					src := p.gen(w, h, int64(1000+pi))
					name := fmt.Sprintf("r=%v %dx%d %s", radius, w, h, p.name)
					requireBlurAgreement(t, name, src, w, h, radius)
				}
			}
		}
	}
}

// legacyRowGroups simulates the C kernel's row_groups array: row 0 starts
// group 0, a row equal to its predecessor inherits the previous group number,
// any other row starts a new group numbered by its own row index. eq[y]
// reports whether input row y equals row y-1 (y >= 1).
func legacyRowGroups(h int, eq []bool) []int {
	rowGroups := make([]int, h)
	for y := 1; y < h; y++ {
		if eq[y] {
			rowGroups[y] = rowGroups[y-1]
		} else {
			rowGroups[y] = y
		}
	}
	return rowGroups
}

// legacyGroupDecision is the C kernel's per-output-row grouping: the window
// ends' group numbers must match.
func legacyGroupDecision(rowGroups []int, h, r, vy int) int {
	first := rowGroups[max(0, vy-r)]
	last := rowGroups[min(vy+r, h-1)]
	if first == last {
		return first
	}
	return -1
}

// runStartGroupDecisions simulates the pure-Go core's runStart-based grouping
// and returns the group decision for every output row.
func runStartGroupDecisions(h, r int, eq []bool) []int {
	decisions := make([]int, h)
	runStart := 0
	for y := 0; y < h+r; y++ {
		if y < h && y > 0 && !eq[y] {
			runStart = y
		}
		vy := y - r
		if vy < 0 {
			continue
		}
		group := -1
		if runStart <= max(0, vy-r) {
			group = runStart
		}
		decisions[vy] = group
	}
	return decisions
}

// TestGaussianGroupDecisionEquivalence proves the runStart replacement for
// the row_groups array decides identically on every output window: exhaustive
// over heights 1..12, radii 1..6 and all 2^(h-1) row-equality patterns,
// including the drain phase (y >= h) where runStart stays frozen.
func TestGaussianGroupDecisionEquivalence(t *testing.T) {
	t.Parallel()
	for h := 1; h <= 12; h++ {
		for r := 1; r <= 6; r++ {
			for mask := 0; mask < 1<<uint(h-1); mask++ {
				eq := make([]bool, h)
				for y := 1; y < h; y++ {
					eq[y] = mask&(1<<uint(y-1)) != 0
				}
				rowGroups := legacyRowGroups(h, eq)
				got := runStartGroupDecisions(h, r, eq)
				for vy := 0; vy < h; vy++ {
					want := legacyGroupDecision(rowGroups, h, r, vy)
					if got[vy] != want {
						t.Fatalf("h=%d r=%d mask=%b vy=%d: runStart decision %d, legacy %d",
							h, r, mask, vy, got[vy], want)
					}
				}
			}
		}
	}
}

// TestGaussianPureGoGroupingRuns compares full outputs on crafted contiguous
// run patterns: run lengths 2r, 2r+1, 2r+2 and beyond two rings, A/B/A (same
// values in distinct runs), a single-pixel change, long flat head/tail
// segments, and an all-identical image whose height is exactly 2r+1 (drain
// phase with a single group).
func TestGaussianPureGoGroupingRuns(t *testing.T) {
	t.Parallel()

	constantRows := func(w, h int, value func(y int) byte) []byte {
		src := make([]byte, w*h)
		for y := 0; y < h; y++ {
			v := value(y)
			for x := 0; x < w; x++ {
				src[y*w+x] = v
			}
		}
		return src
	}

	for _, radius := range []float64{0.8, 2.0} {
		r := int(math.Ceil(radius * 3))
		w := 16
		for _, runLen := range []int{2 * r, 2*r + 1, 2*r + 2, 4*r + 3} {
			h := 3*runLen + 1
			src := constantRows(w, h, func(y int) byte {
				if (y/runLen)%2 == 0 {
					return 255
				}
				return 0
			})
			requireBlurAgreement(t, fmt.Sprintf("r=%v run=%d", radius, runLen), src, w, h, radius)
		}

		// A/B/A: rows 0-2 and 4-6 hold the same value but belong to distinct
		// runs; the group decision must treat windows spanning the B row as
		// mixed even though every row in them may share a value.
		h := 20
		src := constantRows(w, h, func(y int) byte {
			switch {
			case y < 3:
				return 100
			case y < 4:
				return 200
			case y < 7:
				return 100
			default:
				return 50
			}
		})
		requireBlurAgreement(t, fmt.Sprintf("r=%v aba", radius), src, w, h, radius)

		// Single-pixel change breaks one row out of an otherwise flat run.
		src = constantRows(w, h, func(y int) byte { return 77 })
		src[5*w+3] = 200
		requireBlurAgreement(t, fmt.Sprintf("r=%v single_pixel", radius), src, w, h, radius)

		// Long flat head and tail segments around varying middle rows.
		src = constantRows(w, h, func(y int) byte {
			switch {
			case y < 10:
				return 0
			case y >= h-10:
				return 255
			default:
				return byte(y * 9)
			}
		})
		requireBlurAgreement(t, fmt.Sprintf("r=%v flat_head_tail", radius), src, w, h, radius)

		// All-identical image with h == 2r+1: one group for the whole drain.
		h = 2*r + 1
		src = constantRows(w, h, func(y int) byte { return 133 })
		requireBlurAgreement(t, fmt.Sprintf("r=%v all_same_drain", radius), src, w, h, radius)
	}
}

// referencePreRound mirrors referenceBlurGrayExplicit but returns the vertical
// accumulation before the +0.5 rounding, so the rounding test can locate
// pixels sitting near a .5 boundary.
func referencePreRound(src []byte, w, h int, radius float64) []float32 {
	kRadius := max(1, int(math.Ceil(radius*3)))
	kernel := make([]float32, 2*kRadius+1)
	var sum float64
	inv2s2 := 1 / (2 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		weight := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = float32(weight)
		sum += weight
	}
	for i := range kernel {
		kernel[i] = float32(float64(kernel[i]) / sum)
	}
	horizontal := make([]float32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var acc float32
			for k := -kRadius; k <= kRadius; k++ {
				sx := min(w-1, max(0, x+k))
				acc += float32(float32(src[y*w+sx]) * kernel[k+kRadius])
			}
			horizontal[y*w+x] = acc
		}
	}
	pre := make([]float32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var acc float32
			for k := -kRadius; k <= kRadius; k++ {
				sy := min(h-1, max(0, y+k))
				acc += float32(horizontal[sy*w+x] * kernel[k+kRadius])
			}
			pre[y*w+x] = acc
		}
	}
	return pre
}

// TestGaussianPureGoRounding covers radii 0.8, 2, 2.5 and 8 on grayscale
// random and binary mask inputs with fixed seeds, and pins the samples whose
// pre-round accumulation sits near a half-integer threshold: all
// implementations must agree on those pixels (plan §4 舍入).
func TestGaussianPureGoRounding(t *testing.T) {
	t.Parallel()

	nearHalf := 0
	for _, radius := range []float64{0.8, 2, 2.5, 8} {
		for _, kind := range []string{"gray", "binary"} {
			const w, h = 96, 80
			src := make([]byte, w*h)
			rng := rand.New(rand.NewSource(2026))
			for i := range src {
				v := byte(rng.Intn(256))
				if kind == "binary" {
					if v < 128 {
						v = 0
					} else {
						v = 255
					}
				}
				src[i] = v
			}
			name := fmt.Sprintf("radius=%v kind=%s", radius, kind)
			requireBlurAgreement(t, name, src, w, h, radius)

			pre := referencePreRound(src, w, h, radius)
			cOut := gaussianBlurGray(src, w, h, radius)
			goOut := gaussianBlurGrayPureGo(src, w, h, radius)
			refOut := referenceBlurGray(src, w, h, radius)
			for i, v := range pre {
				frac := float64(v) - math.Floor(float64(v))
				if math.Abs(frac-0.5) > 0.02 {
					continue
				}
				nearHalf++
				if cOut[i] != goOut[i] || cOut[i] != refOut[i] {
					t.Fatalf("%s: near-half pixel %d (x=%d y=%d) pre=%v: C=%d pureGo=%d reference=%d",
						name, i, i%w, i/w, v, cOut[i], goOut[i], refOut[i])
				}
			}
		}
	}
	if nearHalf == 0 {
		t.Fatal("no near-half-threshold samples found; rounding boundary is not exercised")
	}
	t.Logf("near-half-threshold pixels verified: %d", nearHalf)
}

// TestBlurGrayRingClearsScratch feeds the core ring and row buffers filled
// with NaN directly, proving every slot and the accumulator row are cleared or
// fully overwritten before use instead of relying on sync.Pool necessarily
// returning zeroed memory (plan §4 残留).
func TestBlurGrayRingClearsScratch(t *testing.T) {
	t.Parallel()
	for _, tc := range ringBlurCases() {
		src := ringBlurInput(tc)
		kernel := gaussianKernel(tc.radius)
		ringRows := len(kernel)
		w, h := tc.w, tc.h

		clean := gaussianBlurGrayPureGo(src, w, h, tc.radius)

		ring := make([]float32, ringRows*w)
		row := make([]float32, w)
		for i := range ring {
			ring[i] = float32(math.NaN())
		}
		for i := range row {
			row[i] = float32(math.NaN())
		}
		dst := make([]byte, w*h)
		for i := range dst {
			dst[i] = 0xab
		}
		blurGrayRing(src, dst, w, h, kernel, ring, row)
		if !bytes.Equal(dst, clean) {
			for i := range dst {
				if dst[i] != clean[i] {
					t.Fatalf("%s: NaN scratch pixel %d (x=%d y=%d): got %d want %d",
						tc.name, i, i%w, i/w, dst[i], clean[i])
				}
			}
		}
	}
}

// TestGaussianPureGoConcurrent hammers both entries with different shapes
// concurrently and compares every result against the reference (plan §4 残留
// 和并发). Run with -race in the final verification.
func TestGaussianPureGoConcurrent(t *testing.T) {
	t.Parallel()

	shapes := [][3]float64{
		{64, 48, 1.2},
		{17, 129, 2.0},
		{128, 96, 0.8},
		{53, 37, 2.5},
		{8, 3, 4.0},
		{200, 200, 3.5},
	}
	type job struct {
		name string
		src  []byte
		w, h int
		rad  float64
		want []byte
	}
	jobs := make([]job, 0, len(shapes))
	for i, s := range shapes {
		w, h, radius := int(s[0]), int(s[1]), s[2]
		src := make([]byte, w*h)
		rng := rand.New(rand.NewSource(int64(300 + i)))
		for j := range src {
			src[j] = byte(rng.Intn(256))
		}
		jobs = append(jobs, job{
			name: fmt.Sprintf("%dx%d r=%v", w, h, radius),
			src:  src, w: w, h: h, rad: radius,
			want: referenceBlurGray(src, w, h, radius),
		})
	}

	errs := make(chan string, 64)
	var wg sync.WaitGroup
	for iter := 0; iter < 4; iter++ {
		for _, j := range jobs {
			wg.Add(1)
			go func(j job) {
				defer wg.Done()
				cOut := gaussianBlurGray(j.src, j.w, j.h, j.rad)
				goOut := gaussianBlurGrayPureGo(j.src, j.w, j.h, j.rad)
				if !bytes.Equal(cOut, j.want) {
					errs <- fmt.Sprintf("%s: C output differs from reference", j.name)
				}
				if !bytes.Equal(goOut, j.want) {
					errs <- fmt.Sprintf("%s: pureGo output differs from reference", j.name)
				}
			}(j)
		}
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
