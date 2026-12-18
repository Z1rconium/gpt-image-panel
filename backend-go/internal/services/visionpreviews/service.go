package visionpreviews

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

const (
	PreviewCacheMaxEntries = 32
	PreviewCacheMaxBytes   = 24 * 1024 * 1024
	PreviewCacheTTL        = 15 * time.Minute
)

type cacheKey struct {
	absPath   string
	mtimeNs   int64
	fileSize  int64
	maxSide   int
	maxBytes  int
	maxPixels int64
}

type flightKey struct {
	generation uint64
	key        cacheKey
}

type cacheEntry struct {
	key           cacheKey
	storedAt      time.Time
	dataURL       string
	compressedLen int
	retainedBytes int64
}

type inflightCall struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	res     *LoadedPreview
	err     error
}

// LoadedPreview holds a cached or decoded data URL + compressed byte length.
type LoadedPreview struct {
	DataURL string
	Bytes   int
}

// weightSemaphore is an event-driven weighted semaphore: waiters block on a
// notification channel that every release closes, so waiting costs no extra
// goroutines or tickers and context cancellation takes effect immediately.
// Capacity is re-evaluated on every wakeup, so runtime config changes apply
// without a dedicated broadcaster.
type weightSemaphore struct {
	mu     sync.Mutex
	used   int64
	notify chan struct{}
}

type semResult int

const (
	semAcquired semResult = iota
	semCancelled
	semTooHeavy
)

// acquire reserves weight units out of the capacity reported by capacity().
// It reports whether the caller had to wait for the reservation.
func (s *weightSemaphore) acquire(ctx context.Context, weight int64, capacity func() int64) (semResult, bool) {
	waited := false
	s.mu.Lock()
	for {
		if ctx.Err() != nil {
			s.mu.Unlock()
			return semCancelled, waited
		}
		capBytes := capacity()
		if weight > capBytes {
			s.mu.Unlock()
			return semTooHeavy, waited
		}
		if s.used+weight <= capBytes {
			s.used += weight
			s.mu.Unlock()
			return semAcquired, waited
		}
		waited = true
		if s.notify == nil {
			s.notify = make(chan struct{})
		}
		wait := s.notify
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return semCancelled, waited
		case <-wait:
			s.mu.Lock()
		}
	}
}

// release returns weight units and wakes every pending waiter.
func (s *weightSemaphore) release(weight int64) {
	s.mu.Lock()
	s.used -= weight
	if s.used < 0 {
		s.used = 0
	}
	if s.notify != nil {
		close(s.notify)
		s.notify = nil
	}
	s.mu.Unlock()
}

func (s *weightSemaphore) usedNow() int64 {
	s.mu.Lock()
	used := s.used
	s.mu.Unlock()
	return used
}

// Service provides shared, budgeted vision preview decoding with bounded LRU+TTL caching.
type Service struct {
	cfgStore *config.Store
	metrics  *observability.MetricsStore
	nowFn    func() time.Time

	budget weightSemaphore
	cpu    weightSemaphore

	cacheMu     sync.Mutex
	generation  uint64
	lru         *list.List
	items       map[cacheKey]*list.Element
	cachedBytes int64
	flights     map[flightKey]*inflightCall

	directWg sync.WaitGroup

	// Test hooks (P1-10): onRawReserved fires once the raw-byte reservation is
	// held and before the file is read; onDecodeStart fires immediately before
	// a decode begins. Both receive the currently held budget units. Nil in
	// production.
	onRawReserved func(held int64)
	onDecodeStart func(held int64)
}

// NewService constructs a visionpreviews Service.
func NewService(cfgStore *config.Store, metrics *observability.MetricsStore) *Service {
	return &Service{
		cfgStore: cfgStore,
		metrics:  metrics,
		nowFn:    func() time.Time { return time.Now().UTC() },
		lru:      list.New(),
		items:    make(map[cacheKey]*list.Element),
		flights:  make(map[flightKey]*inflightCall),
	}
}

func (s *Service) incMetric(name string, delta int64) {
	if s.metrics != nil && delta > 0 {
		s.metrics.Increment(name, delta)
	}
}

func (s *Service) capacityBytes() int64 {
	mb := 256
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.VisionPreviewMemoryBudgetMB > 0 {
		mb = cfg.VisionPreviewMemoryBudgetMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) limits() (maxSide, maxBytes int, maxPixels int64) {
	maxSide = 1024
	maxBytes = 1048576
	maxPixels = 100_000_000
	if cfg := s.cfgStore.Load(); cfg != nil {
		if cfg.AIAssistantImageMaxSide > 0 {
			maxSide = cfg.AIAssistantImageMaxSide
		}
		if cfg.AIAssistantImageMaxBytes > 0 {
			maxBytes = cfg.AIAssistantImageMaxBytes
		}
		if cfg.MaxImagePixels > 0 {
			maxPixels = int64(cfg.MaxImagePixels)
		}
	}
	return maxSide, maxBytes, maxPixels
}

// ClearCache invalidates cached preview entries and bumps the generation counter.
func (s *Service) ClearCache() {
	s.cacheMu.Lock()
	s.generation++
	s.lru.Init()
	clear(s.items)
	s.cachedBytes = 0
	s.cacheMu.Unlock()
}

func (s *Service) expireLocked(now time.Time) {
	for el := s.lru.Back(); el != nil; {
		prev := el.Prev()
		ent := el.Value.(*cacheEntry)
		if now.Sub(ent.storedAt) > PreviewCacheTTL {
			s.lru.Remove(el)
			delete(s.items, ent.key)
			s.cachedBytes -= ent.retainedBytes
		}
		el = prev
	}
}

// Gauges returns runtime metrics gauges for vision preview cache and memory budget.
func (s *Service) Gauges() map[string]float64 {
	s.cacheMu.Lock()
	s.expireLocked(s.nowFn())
	size := s.cachedBytes
	count := len(s.items)
	inflight := len(s.flights)
	s.cacheMu.Unlock()

	used := s.budget.usedNow()

	return map[string]float64{
		"vision_preview.cache_bytes":           float64(size),
		"vision_preview.cache_entries":         float64(count),
		"vision_preview.decode_memory_bytes":   float64(used),
		"vision_preview.inflight":              float64(inflight),
		"vision_preview.memory_capacity_bytes": float64(s.capacityBytes()),
	}
}

func (s *Service) acquireBudget(ctx context.Context, weight int64) bool {
	started := time.Now()
	res, waited := s.budget.acquire(ctx, weight, s.capacityBytes)
	switch res {
	case semTooHeavy:
		s.incMetric("vision_preview.budget_skips", 1)
		return false
	case semCancelled:
		return false
	}
	if waited {
		s.incMetric("vision_preview.budget_waits", 1)
	}
	if s.metrics != nil {
		s.metrics.ObserveMs("vision_preview.budget_wait", float64(time.Since(started).Milliseconds()))
	}
	return true
}

func (s *Service) releaseBudget(weight int64) {
	s.budget.release(weight)
}

func (s *Service) acquireCPU(ctx context.Context) bool {
	res, _ := s.cpu.acquire(ctx, 1, s.cpuLimitBytes)
	return res == semAcquired
}

func (s *Service) releaseCPU() {
	s.cpu.release(1)
}

func (s *Service) cpuLimitBytes() int64 {
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil && cfg.ImageCPUConcurrency > 0 {
			return int64(cfg.ImageCPUConcurrency)
		}
	}
	return 2
}

// estimateWeight probes the image once and returns its decode weight plus the probe result,
// so the caller can reuse the header instead of parsing it again for the preview.
func estimateWeight(raw []byte, filename, contentType string, maxSide, maxBytes int, maxPixels int64) (int64, imaging.VisionProbeResult, error) {
	probe, err := imaging.ProbeVisionImage(raw, filename, contentType, maxSide, maxPixels)
	if err != nil {
		return 0, imaging.VisionProbeResult{}, err
	}
	if probe.IsAnimated {
		return 0, probe, imaging.ErrAnimatedImageRejected
	}
	return int64(probe.DraftWidth)*int64(probe.DraftHeight)*16 + int64(maxBytes)*3, probe, nil
}

// LoadPreviewDataURL returns a cached or singleflight-decoded vision preview data URL.
// Returns (nil, nil) if the image alone exceeds the decode memory budget.
func (s *Service) LoadPreviewDataURL(ctx context.Context, path string) (*LoadedPreview, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	st, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	maxSide, maxBytes, maxPixels := s.limits()
	key := cacheKey{
		absPath:   absPath,
		mtimeNs:   st.ModTime().UnixNano(),
		fileSize:  st.Size(),
		maxSide:   maxSide,
		maxBytes:  maxBytes,
		maxPixels: maxPixels,
	}

	s.cacheMu.Lock()
	s.expireLocked(s.nowFn())
	gen := s.generation
	if el, ok := s.items[key]; ok {
		s.lru.MoveToFront(el)
		ent := el.Value.(*cacheEntry)
		s.cacheMu.Unlock()
		s.incMetric("vision_preview.cache_hits", 1)
		return &LoadedPreview{DataURL: ent.dataURL, Bytes: ent.compressedLen}, nil
	}

	fk := flightKey{generation: gen, key: key}
	call, inflight := s.flights[fk]
	if !inflight {
		s.incMetric("vision_preview.cache_misses", 1)
		flightCtx, cancel := context.WithCancel(context.Background())
		call = &inflightCall{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  cancel,
		}
		s.flights[fk] = call
		s.cacheMu.Unlock()

		s.directWg.Add(1)
		go func() {
			defer s.directWg.Done()
			defer cancel()
			defer close(call.done)

			res, decErr := s.decodeForCache(flightCtx, absPath, key, gen)
			call.res = res
			call.err = decErr

			s.cacheMu.Lock()
			delete(s.flights, fk)
			s.cacheMu.Unlock()
		}()
	} else {
		call.waiters++
		s.cacheMu.Unlock()
		s.incMetric("vision_preview.shared_decodes", 1)
	}

	select {
	case <-ctx.Done():
		s.cacheMu.Lock()
		call.waiters--
		if call.waiters == 0 && call.cancel != nil {
			call.cancel()
		}
		s.cacheMu.Unlock()
		return nil, ctx.Err()
	case <-call.done:
		return call.res, call.err
	}
}

// rawFileRead is the outcome of a bounded preview file read (P1-10).
type rawFileRead struct {
	raw     []byte
	lease   *previewBudgetLease
	skipped bool // file alone exceeds the budget: caller returns its skip result
}

var errPreviewFileChanged = errors.New("vision preview file changed while it was being read")

// previewBudgetLease holds raw-byte or decode-weight units of the vision
// memory budget. The raw reservation is taken before the file is read
// (P1-10) and upgraded to the full decode weight before decoding, so the
// held units always cover the bytes actually resident. release is safe to
// call from the owning goroutine after handoff; held transitions are
// confined to one goroutine at a time (owner passes it to the decode
// goroutine exactly once, or releases it on error paths).
type previewBudgetLease struct {
	s    *Service
	held int64
}

func (l *previewBudgetLease) release() {
	if l == nil || l.held == 0 {
		return
	}
	l.s.releaseBudget(l.held)
	l.held = 0
}

// upgrade grows the raw reservation to the decode weight before decoding
// (P1-10). The raw units already held count toward the new total, so only the
// difference is acquired; the raw bytes are never under-accounted.
func (l *previewBudgetLease) upgrade(ctx context.Context, weight int64) bool {
	if weight <= l.held {
		return true
	}
	if !l.s.acquireBudget(ctx, weight-l.held) {
		return false
	}
	l.held = weight
	return true
}

// readPreviewFileBounded performs pre-read admission for one preview file
// read (P1-10): the file-size check and the raw-byte reservation happen
// BEFORE the file is opened, and the read is bounded at size+1 so a file
// that grew since the stat is rejected instead of being buffered in full.
// The cache-key mtime/size revalidation still drives retries for changed
// files.
func (s *Service) readPreviewFileBounded(ctx context.Context, path string, size int64) (rawFileRead, error) {
	if err := ctx.Err(); err != nil {
		return rawFileRead{}, err
	}
	// File-size check before reading: a file that can never be reserved
	// under the budget is rejected without reading it at all.
	if size > s.capacityBytes() {
		s.incMetric("vision_preview.budget_skips", 1)
		return rawFileRead{skipped: true}, nil
	}
	if !s.acquireBudget(ctx, size) {
		if ctx.Err() != nil {
			return rawFileRead{}, ctx.Err()
		}
		s.incMetric("vision_preview.budget_skips", 1)
		return rawFileRead{skipped: true}, nil
	}
	lease := &previewBudgetLease{s: s, held: size}
	if s.onRawReserved != nil {
		s.onRawReserved(s.budget.usedNow())
	}
	f, err := os.Open(path)
	if err != nil {
		lease.release()
		return rawFileRead{}, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, size+1))
	closeErr := f.Close()
	if readErr != nil {
		lease.release()
		return rawFileRead{}, readErr
	}
	if closeErr != nil {
		lease.release()
		return rawFileRead{}, closeErr
	}
	if int64(len(raw)) > size {
		// The file changed between stat and read: reject rather than buffer
		// unreserved bytes. The cache key (mtime+size) revalidation drives
		// the retry on the next call.
		lease.release()
		return rawFileRead{}, errPreviewFileChanged
	}
	return rawFileRead{raw: raw, lease: lease}, nil
}

func (s *Service) decodeForCache(ctx context.Context, absPath string, key cacheKey, gen uint64) (*LoadedPreview, error) {
	read, err := s.readPreviewFileBounded(ctx, absPath, key.fileSize)
	if err != nil {
		return nil, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: "Gallery image could not be decoded for AI analysis", Err: err}
	}
	if read.skipped {
		return nil, nil
	}
	defer read.lease.release()

	weight, probe, werr := estimateWeight(read.raw, absPath, "", key.maxSide, key.maxBytes, key.maxPixels)
	if werr != nil {
		msg := "Gallery image could not be decoded for AI analysis"
		if errors.Is(werr, imaging.ErrAnimatedImageRejected) {
			msg = werr.Error()
		}
		return nil, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: msg, Err: werr}
	}
	// Reserve the full decode weight BEFORE decoding (P1-10); the raw-byte
	// reservation is folded into it.
	if !read.lease.upgrade(ctx, weight) {
		return nil, nil
	}
	if !s.acquireCPU(ctx) {
		return nil, nil
	}
	defer s.releaseCPU()

	s.incMetric("vision_preview.decodes", 1)
	if s.onDecodeStart != nil {
		s.onDecodeStart(s.budget.usedNow())
	}
	preview, err := imaging.EncodeVisionPreviewProbed(read.raw, probe, key.maxSide, key.maxBytes, key.maxPixels, "Gallery image preview could not fit within the size limit")
	if err != nil {
		msg := "Gallery image could not be decoded for AI analysis"
		if errors.Is(err, imaging.ErrAnimatedImageRejected) {
			msg = err.Error()
		}
		return nil, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: msg, Err: err}
	}

	dataURL := "data:" + preview.MimeType + ";base64," + preview.B64
	retained := int64(len(dataURL))

	s.cacheMu.Lock()
	s.expireLocked(s.nowFn())
	if s.generation == gen && retained <= PreviewCacheMaxBytes {
		if oldEl, ok := s.items[key]; ok {
			old := oldEl.Value.(*cacheEntry)
			s.cachedBytes -= old.retainedBytes
			s.lru.Remove(oldEl)
			delete(s.items, key)
		}
		ent := &cacheEntry{
			key:           key,
			storedAt:      s.nowFn(),
			dataURL:       dataURL,
			compressedLen: preview.Bytes,
			retainedBytes: retained,
		}
		el := s.lru.PushFront(ent)
		s.items[key] = el
		s.cachedBytes += retained
		for len(s.items) > PreviewCacheMaxEntries || s.cachedBytes > PreviewCacheMaxBytes {
			back := s.lru.Back()
			if back == nil {
				break
			}
			evicted := back.Value.(*cacheEntry)
			s.lru.Remove(back)
			delete(s.items, evicted.key)
			s.cachedBytes -= evicted.retainedBytes
		}
	}
	s.cacheMu.Unlock()

	return &LoadedPreview{DataURL: dataURL, Bytes: preview.Bytes}, nil
}

// PreparePreviewFromPath decodes and fits a gallery image file under the vision memory budget.
func (s *Service) PreparePreviewFromPath(ctx context.Context, path string) (imaging.VisionPreviewResult, error) {
	const decodeFailDetail = "Gallery image could not be decoded for AI analysis"
	st, err := os.Stat(path)
	if err != nil {
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: decodeFailDetail,
			Err:    err,
		}
	}
	read, err := s.readPreviewFileBounded(ctx, path, st.Size())
	if err != nil {
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: decodeFailDetail,
			Err:    err,
		}
	}
	if read.skipped {
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Image preview exceeds the vision decode memory budget",
		}
	}
	return s.preparePreviewLeased(ctx, read.raw, path, "", decodeFailDetail, read.lease)
}

// PreparePreviewFromBytes decodes and fits uploaded or generated image bytes under the vision memory budget.
func (s *Service) PreparePreviewFromBytes(ctx context.Context, raw []byte, filename, contentType string) (imaging.VisionPreviewResult, error) {
	// Reserve the raw bytes before probing (P1-10): the bytes are resident
	// from here on, so they count against the budget for the whole call.
	held := int64(len(raw))
	if !s.acquireBudget(ctx, held) {
		if ctx.Err() != nil {
			return imaging.VisionPreviewResult{}, ctx.Err()
		}
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Image preview exceeds the vision decode memory budget",
		}
	}
	lease := &previewBudgetLease{s: s, held: held}
	if s.onRawReserved != nil {
		s.onRawReserved(s.budget.usedNow())
	}
	return s.preparePreviewLeased(ctx, raw, filename, contentType, "Image data must be a fully decodable supported raster image", lease)
}

func (s *Service) preparePreviewLeased(ctx context.Context, raw []byte, filename, contentType, fallbackDecodeMsg string, lease *previewBudgetLease) (imaging.VisionPreviewResult, error) {
	maxSide, maxBytes, maxPixels := s.limits()
	weight, probe, err := estimateWeight(raw, filename, contentType, maxSide, maxBytes, maxPixels)
	if err != nil {
		lease.release()
		msg := err.Error()
		if errors.Is(err, imaging.ErrInvalidVisionImage) {
			msg = fallbackDecodeMsg
		}
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: msg,
			Err:    err,
		}
	}
	// Reserve the full decode weight BEFORE decoding (P1-10); the raw-byte
	// reservation is folded into it.
	if !lease.upgrade(ctx, weight) {
		lease.release()
		if ctx.Err() != nil {
			return imaging.VisionPreviewResult{}, ctx.Err()
		}
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Image preview exceeds the vision decode memory budget",
		}
	}

	type result struct {
		res imaging.VisionPreviewResult
		err error
	}
	ch := make(chan result, 1)
	s.directWg.Add(1)
	go func() {
		defer s.directWg.Done()
		defer lease.release() // idempotent backstop for the ctx-cancel/panic paths
		if !s.acquireCPU(ctx) {
			lease.release()
			ch <- result{err: errors.New("vision preview cpu slot unavailable")}
			return
		}
		defer s.releaseCPU()
		if s.onDecodeStart != nil {
			s.onDecodeStart(s.budget.usedNow())
		}
		res, e := imaging.EncodeVisionPreviewProbed(raw, probe, maxSide, maxBytes, maxPixels, "Image preview could not fit within the size limit")
		// Release the budget BEFORE delivering the result. The decode working
		// set is already freed once EncodeVisionPreviewProbed returns, so the
		// units no longer correspond to resident memory; releasing here (rather
		// than in a defer that runs after the send) lets callers observe a
		// fully-drained budget the moment this call returns.
		lease.release()
		ch <- result{res: res, err: e}
	}()

	select {
	case <-ctx.Done():
		return imaging.VisionPreviewResult{}, ctx.Err()
	case out := <-ch:
		if out.err != nil {
			msg := out.err.Error()
			if errors.Is(out.err, imaging.ErrInvalidVisionImage) {
				msg = fallbackDecodeMsg
			}
			return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
				Status: http.StatusBadRequest,
				Detail: msg,
				Err:    out.err,
			}
		}
		return out.res, nil
	}
}

// Drain waits for all in-flight shielded vision preview decodes to finish on shutdown.
func (s *Service) Drain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.directWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
