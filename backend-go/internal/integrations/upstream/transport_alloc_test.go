package upstream

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
)

// segmentReader delivers payload in fixed-size segments like a network body,
// with a trailing (0, io.EOF) read after the payload is exhausted.
type segmentReader struct {
	payload []byte
	pos     int
	segLen  int
}

func (r *segmentReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.payload) {
		return 0, io.EOF
	}
	limit := min(len(p), r.segLen, len(r.payload)-r.pos)
	n := copy(p[:limit], r.payload[r.pos:r.pos+limit])
	r.pos += n
	return n, nil
}

// eofWithDataReader returns the whole payload plus io.EOF in a single call,
// exercising the n>0 with err==io.EOF contract.
type eofWithDataReader struct {
	payload []byte
	pos     int
}

func (r *eofWithDataReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.payload) {
		return 0, io.EOF
	}
	n := copy(p, r.payload[r.pos:])
	r.pos += n
	return n, io.EOF
}

// cumulativeAllocBytes runs fn once (after one warmup call and a GC) and
// returns the runtime.MemStats.TotalAlloc delta: every byte allocated during
// the call, including garbage. TotalAlloc is monotonic, so GC timing cannot
// skew the measurement.
func cumulativeAllocBytes(fn func()) uint64 {
	fn()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestReadLimitedBytesKnownLengthSingleAllocation pins the P1-6 target: a
// quota-verified known-length download allocates at most 1.1x the payload.
func TestReadLimitedBytesKnownLengthSingleAllocation(t *testing.T) {
	const segLen = 64 * 1024
	for _, size := range []int{8 << 20, 24 << 20, 48 << 20} {
		t.Run(fmt.Sprintf("%dMiB", size>>20), func(t *testing.T) {
			payload := bytes.Repeat([]byte("a"), size)
			maxBytes := int64(size) * 2
			alloc := cumulativeAllocBytes(func() {
				r := &segmentReader{payload: payload, segLen: segLen}
				got, err := ReadLimitedBytes(r, int64(size), maxBytes)
				if err != nil {
					t.Errorf("ReadLimitedBytes known length: %v", err)
					return
				}
				if len(got) != size || got[0] != 'a' || got[size-1] != 'a' {
					t.Errorf("known length payload mismatch: len=%d", len(got))
				}
			})
			limit := uint64(float64(size) * 1.1)
			if alloc > limit {
				t.Fatalf("known length %d MiB allocated %d bytes (%.2fx), want <= 1.1x (%d)",
					size>>20, alloc, float64(alloc)/float64(size), limit)
			}
		})
	}
}

// TestReadLimitedBytesUnknownLengthChunkedAllocation pins the P1-6 target for
// bodies without a usable declared length: at most 2.2x cumulative allocation
// via fixed chunks plus one consolidation copy.
func TestReadLimitedBytesUnknownLengthChunkedAllocation(t *testing.T) {
	const segLen = 64 * 1024
	for _, size := range []int{8 << 20, 24 << 20, 48 << 20} {
		t.Run(fmt.Sprintf("%dMiB", size>>20), func(t *testing.T) {
			payload := bytes.Repeat([]byte("b"), size)
			maxBytes := int64(size) * 2
			alloc := cumulativeAllocBytes(func() {
				r := &segmentReader{payload: payload, segLen: segLen}
				got, err := ReadLimitedBytes(r, -1, maxBytes)
				if err != nil {
					t.Errorf("ReadLimitedBytes unknown length: %v", err)
					return
				}
				if len(got) != size || got[0] != 'b' || got[size-1] != 'b' {
					t.Errorf("unknown length payload mismatch: len=%d", len(got))
				}
			})
			limit := uint64(float64(size) * 2.2)
			if alloc > limit {
				t.Fatalf("unknown length %d MiB allocated %d bytes (%.2fx), want <= 2.2x (%d)",
					size>>20, alloc, float64(alloc)/float64(size), limit)
			}
		})
	}
}

// TestReadLimitedBytesKnownLengthAllocationCounts pins the allocation count
// for an exact-length transfer: one allocation for the single buffer (the
// bytes.Reader struct is the test harness) and no growth copies.
func TestReadLimitedBytesKnownLengthAllocationCounts(t *testing.T) {
	const size = 1 << 20
	payload := bytes.Repeat([]byte("c"), size)
	allocs := testing.AllocsPerRun(5, func() {
		if _, err := ReadLimitedBytes(bytes.NewReader(payload), int64(size), int64(size)*2); err != nil {
			t.Fatalf("ReadLimitedBytes: %v", err)
		}
	})
	if allocs != 2 {
		t.Fatalf("known length read performed %.1f allocations, want exactly 2 (reader + single buffer)", allocs)
	}
}

// TestReadLimitedBytesDeclaredLengthEdgeCases covers the declared-vs-actual
// mismatch handling: truncation, under-declared bodies, and over-length
// detection via the probe byte.
func TestReadLimitedBytesDeclaredLengthEdgeCases(t *testing.T) {
	const maxBytes = 4096

	// Exact declared length succeeds and returns exactly the payload.
	exact := bytes.Repeat([]byte("x"), maxBytes)
	if got, err := ReadLimitedBytes(&segmentReader{payload: exact, segLen: 100}, maxBytes, maxBytes); err != nil || len(got) != maxBytes {
		t.Fatalf("exact declared length: err=%v len=%d", err, len(got))
	}

	// Truncated transfer (declared 100, actual 60) returns the bytes received.
	short := bytes.Repeat([]byte("y"), 60)
	got, err := ReadLimitedBytes(&segmentReader{payload: short, segLen: 7}, 100, maxBytes)
	if err != nil || len(got) != 60 {
		t.Fatalf("short body: err=%v len=%d want 60", err, len(got))
	}

	// Under-declared Content-Length within budget still returns the full body.
	full := bytes.Repeat([]byte("z"), maxBytes)
	got, err = ReadLimitedBytes(&segmentReader{payload: full, segLen: 33}, 10, maxBytes)
	if err != nil || len(got) != maxBytes {
		t.Fatalf("under-declared length: err=%v len=%d want %d", err, len(got), maxBytes)
	}

	// Under-declared Content-Length whose real body exceeds the budget fails
	// with the too-large error instead of reading unboundedly.
	over := bytes.Repeat([]byte("o"), maxBytes+5)
	if _, err := ReadLimitedBytes(&segmentReader{payload: over, segLen: 100}, 10, maxBytes); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("under-declared over-budget body: want too large error, got %v", err)
	}

	// Declared over-budget length fails before reading a byte.
	if _, err := ReadLimitedBytes(bytes.NewReader(over), int64(len(over)), maxBytes); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("over-budget declared length: want too large error, got %v", err)
	}

	// n>0 with err==io.EOF in one call: bytes must be counted, not dropped.
	if got, err := ReadLimitedBytes(&eofWithDataReader{payload: exact}, maxBytes, maxBytes); err != nil || len(got) != maxBytes {
		t.Fatalf("n>0 with io.EOF: err=%v len=%d want %d", err, len(got), maxBytes)
	}

	// Reader errors surface wrapped as download errors.
	sentinel := errors.New("boom-read")
	rerr := &errAfterNReader{payload: []byte("abc"), n: 2, err: sentinel}
	if _, err := ReadLimitedBytes(rerr, -1, maxBytes); !errors.Is(err, sentinel) {
		t.Fatalf("reader error propagation: got %v", err)
	}
}

// errAfterNReader yields payload bytes then fails after n delivered bytes.
type errAfterNReader struct {
	payload []byte
	pos     int
	n       int
	err     error
}

func (r *errAfterNReader) Read(p []byte) (int, error) {
	if r.pos >= r.n {
		return 0, r.err
	}
	limit := min(len(p), r.n-r.pos, len(r.payload)-r.pos)
	n := copy(p[:limit], r.payload[r.pos:r.pos+limit])
	r.pos += n
	return n, nil
}

// BenchmarkReadLimitedBytesKnownLength measures cumulative allocation for the
// single-allocation known-length download branch (P1-6 baseline was 2.33x).
func BenchmarkReadLimitedBytesKnownLength(b *testing.B) {
	for _, size := range []int{8 << 20, 24 << 20, 48 << 20} {
		payload := bytes.Repeat([]byte("a"), size)
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := ReadLimitedBytes(&segmentReader{payload: payload, segLen: 64 * 1024}, int64(size), int64(size)*2); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkReadLimitedBytesUnknownLength measures cumulative allocation for
// the chunked unknown-length branch (P1-6 baseline was 3.04x).
func BenchmarkReadLimitedBytesUnknownLength(b *testing.B) {
	for _, size := range []int{8 << 20, 24 << 20, 48 << 20} {
		payload := bytes.Repeat([]byte("b"), size)
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := ReadLimitedBytes(&segmentReader{payload: payload, segLen: 64 * 1024}, -1, int64(size)*2); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
