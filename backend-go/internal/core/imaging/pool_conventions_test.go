package imaging

import "testing"

// TestPooledBytesConventions pins the scratch-pool contract the paste-back and
// chroma paths rely on (P0-2): acquire returns zeroed memory, buffers are
// reused only after release, and non-pooled oversized buffers are never pooled.
func TestPooledBytesConventions(t *testing.T) {
	t.Parallel()

	const n = 1024 * 1024 // pooled class (1MiB)

	buf, pooled := acquirePooledBytes(n)
	if !pooled {
		t.Fatal("in-class buffer must be pooled")
	}
	if len(buf) != n {
		t.Fatalf("acquire returned len=%d, want %d", len(buf), n)
	}
	for i := range buf {
		if buf[i] != 0 {
			t.Fatal("acquired buffer must be zeroed")
		}
	}

	// Overwrite and release: the next borrower must see zeroed memory, which
	// is exactly what the paste-back feather loop previously raced against.
	for i := range buf {
		buf[i] = 0xAB
	}
	releasePooledBytes(buf, pooled)

	reused, pooled2 := acquirePooledBytes(n)
	if !pooled2 {
		t.Fatal("in-class buffer must be pooled")
	}
	for i := range reused {
		if reused[i] != 0 {
			t.Fatal("released buffer must be zeroed before reuse")
		}
	}
	releasePooledBytes(reused, pooled2)

	// Above the pooling cap: fresh allocation, release must be a no-op and
	// never return the buffer to a pool.
	big, bigPooled := acquirePooledBytes(maxPooledByteElems + 1)
	if bigPooled {
		t.Fatal("oversized buffer must not be pooled")
	}
	releasePooledBytes(big, bigPooled)

	// Zero-length acquire is not pooled and returns nil.
	empty, emptyPooled := acquirePooledBytes(0)
	if emptyPooled || empty != nil {
		t.Fatalf("empty acquire must be non-pooled nil, got pooled=%v buf=%v", emptyPooled, empty)
	}

	// Releasing a non-pooled buffer twice is a safe no-op.
	small := make([]byte, 64)
	releasePooledBytes(small, false)
	releasePooledBytes(small, false)
}
