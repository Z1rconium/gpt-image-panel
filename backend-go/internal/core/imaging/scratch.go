package imaging

import (
	"runtime"
	"sync"
)

// stripParallelMinPixels keeps small traversals (and the goroutine spawn cost
// they would incur) single-threaded; 2048x128 matches the composite threshold.
const stripParallelMinPixels = 262144

// stripParallelWorkers bounds spawn fan-out per traversal.
const stripParallelWorkers = 8

// stripParallel runs fn over [0,total) as contiguous chunks, spread across
// min(GOMAXPROCS, 8) workers once total crosses the parallel threshold
// (the compositeRange pattern). fn returns a per-chunk partial value (0 when
// nothing to aggregate) and the summed total is returned.
func stripParallel(total int, fn func(start, end int) int) int {
	if total <= 0 {
		return 0
	}
	if total < stripParallelMinPixels {
		return fn(0, total)
	}
	workers := min(runtime.GOMAXPROCS(0), stripParallelWorkers)
	if workers <= 1 {
		return fn(0, total)
	}
	var wg sync.WaitGroup
	chunk := (total + workers - 1) / workers
	var sum int
	var mu sync.Mutex
	for start := 0; start < total; start += chunk {
		end := min(total, start+chunk)
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			partial := fn(s, e)
			if partial != 0 {
				mu.Lock()
				sum += partial
				mu.Unlock()
			}
		}(start, end)
	}
	wg.Wait()
	return sum
}

// maxPooledByteElems caps pooled scratch buffers so oversized images do not
// pin memory in the pools; 16M elems covers a 2048^2 RGBA output buffer.
const maxPooledByteElems = 16 * 1024 * 1024

// pooledByteClasses buckets pooled byte scratch by capacity so one image size
// does not get pinned behind another's buffer.
var pooledByteClasses = [...]int{
	64 * 1024,
	256 * 1024,
	1024 * 1024,
	4 * 1024 * 1024,
	16 * 1024 * 1024,
}

var pooledBytePools [len(pooledByteClasses)]sync.Pool

func pooledByteClass(n int) int {
	for i, c := range pooledByteClasses {
		if n <= c {
			return i
		}
	}
	return -1
}

// acquirePooledBytes returns a zeroed scratch buffer of n bytes. Buffers above
// the pooling cap are allocated fresh; the second return value reports whether
// the buffer must be handed back via releasePooledBytes.
func acquirePooledBytes(n int) ([]byte, bool) {
	buf, pooled := acquirePooledBytesKind(n, true)
	return buf, pooled
}

// acquirePooledBytesNoZero returns an uninitialized scratch buffer of n bytes
// for call sites that fully overwrite every byte before the first read (the
// composite output plane, the blurred mask, ...). The zeroing pass in
// acquirePooledBytes costs a full memset per borrow; at 2048^2 the composite
// output and mask together skip ~20MB of redundant stores per paste-back.
// Callers must write every byte they read; releasePooledBytes is unchanged.
func acquirePooledBytesNoZero(n int) ([]byte, bool) {
	return acquirePooledBytesKind(n, false)
}

func acquirePooledBytesKind(n int, zero bool) ([]byte, bool) {
	if n <= 0 {
		return nil, false
	}
	cls := pooledByteClass(n)
	if cls < 0 {
		return make([]byte, n), false
	}
	if pooled, ok := pooledBytePools[cls].Get().(*[]byte); ok && pooled != nil && cap(*pooled) >= n {
		buf := (*pooled)[:n]
		if zero {
			for i := range buf {
				buf[i] = 0
			}
		}
		return buf, true
	}
	return make([]byte, pooledByteClasses[cls])[:n], true
}

// releasePooledBytes hands a scratch buffer acquired from acquirePooledBytes
// back to its pool. The caller must not retain or write the buffer afterwards.
func releasePooledBytes(buf []byte, pooled bool) {
	if !pooled {
		return
	}
	if buf == nil || cap(buf) > maxPooledByteElems || cap(buf) == 0 {
		return
	}
	pooledBytePools[pooledByteClass(cap(buf))].Put(&buf)
}
