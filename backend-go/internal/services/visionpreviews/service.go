package visionpreviews

import (
	"container/list"
	"context"
	"errors"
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
	done chan struct{}
	res  *LoadedPreview
	err  error
}

// LoadedPreview holds a cached or decoded data URL + compressed byte length.
type LoadedPreview struct {
	DataURL string
	Bytes   int
}

// Service provides shared, budgeted vision preview decoding with bounded LRU+TTL caching.
type Service struct {
	cfgStore *config.Store
	metrics  *observability.MetricsStore
	nowFn    func() time.Time

	budgetMu   sync.Mutex
	budgetCond *sync.Cond
	budgetUsed int64

	cpuMu     sync.Mutex
	cpuCond   *sync.Cond
	cpuActive int

	cacheMu     sync.Mutex
	generation  uint64
	lru         *list.List
	items       map[cacheKey]*list.Element
	cachedBytes int64
	flights     map[flightKey]*inflightCall

	directWg sync.WaitGroup
}

// NewService constructs a visionpreviews Service.
func NewService(cfgStore *config.Store, metrics *observability.MetricsStore) *Service {
	s := &Service{
		cfgStore: cfgStore,
		metrics:  metrics,
		nowFn:    func() time.Time { return time.Now().UTC() },
		lru:      list.New(),
		items:    make(map[cacheKey]*list.Element),
		flights:  make(map[flightKey]*inflightCall),
	}
	s.budgetCond = sync.NewCond(&s.budgetMu)
	s.cpuCond = sync.NewCond(&s.cpuMu)
	return s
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

	s.budgetMu.Lock()
	used := s.budgetUsed
	s.budgetMu.Unlock()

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
	waited := false

	stopWake := make(chan struct{})
	defer close(stopWake)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWake:
				return
			case <-ctx.Done():
				s.budgetMu.Lock()
				s.budgetCond.Broadcast()
				s.budgetMu.Unlock()
				return
			case <-ticker.C:
				s.budgetMu.Lock()
				s.budgetCond.Broadcast()
				s.budgetMu.Unlock()
			}
		}
	}()

	s.budgetMu.Lock()
	for {
		capBytes := s.capacityBytes()
		if weight > capBytes {
			s.budgetMu.Unlock()
			s.incMetric("vision_preview.budget_skips", 1)
			return false
		}
		if s.budgetUsed+weight <= capBytes {
			s.budgetUsed += weight
			s.budgetMu.Unlock()
			if s.metrics != nil {
				s.metrics.ObserveMs("vision_preview.budget_wait", float64(time.Since(started).Milliseconds()))
			}
			return true
		}
		if ctx.Err() != nil {
			s.budgetMu.Unlock()
			return false
		}
		if !waited {
			s.incMetric("vision_preview.budget_waits", 1)
			waited = true
		}
		s.budgetCond.Wait()
	}
}

func (s *Service) releaseBudget(weight int64) {
	s.budgetMu.Lock()
	s.budgetUsed -= weight
	if s.budgetUsed < 0 {
		s.budgetUsed = 0
	}
	s.budgetCond.Broadcast()
	s.budgetMu.Unlock()
}

func (s *Service) cpuConcurrencyLimit() int {
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil && cfg.ImageCPUConcurrency > 0 {
			return cfg.ImageCPUConcurrency
		}
	}
	return 2
}

func (s *Service) acquireCPU(ctx context.Context) bool {
	stopWake := make(chan struct{})
	defer close(stopWake)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWake:
				return
			case <-ctx.Done():
				s.cpuMu.Lock()
				s.cpuCond.Broadcast()
				s.cpuMu.Unlock()
				return
			case <-ticker.C:
				s.cpuMu.Lock()
				s.cpuCond.Broadcast()
				s.cpuMu.Unlock()
			}
		}
	}()

	s.cpuMu.Lock()
	for {
		if ctx.Err() != nil {
			s.cpuMu.Unlock()
			return false
		}
		if s.cpuActive < s.cpuConcurrencyLimit() {
			s.cpuActive++
			s.cpuMu.Unlock()
			return true
		}
		s.cpuCond.Wait()
	}
}

func (s *Service) releaseCPU() {
	s.cpuMu.Lock()
	if s.cpuActive > 0 {
		s.cpuActive--
	}
	s.cpuCond.Broadcast()
	s.cpuMu.Unlock()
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
		call = &inflightCall{done: make(chan struct{})}
		s.flights[fk] = call
		s.cacheMu.Unlock()

		s.directWg.Add(1)
		go func() {
			defer s.directWg.Done()
			defer close(call.done)

			res, decErr := s.decodeForCache(absPath, key, gen)
			call.res = res
			call.err = decErr

			s.cacheMu.Lock()
			delete(s.flights, fk)
			s.cacheMu.Unlock()
		}()
	} else {
		s.cacheMu.Unlock()
		s.incMetric("vision_preview.shared_decodes", 1)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.res, call.err
	}
}

func (s *Service) decodeForCache(absPath string, key cacheKey, gen uint64) (*LoadedPreview, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: "Gallery image could not be decoded for AI analysis", Err: err}
	}
	weight, probe, err := estimateWeight(raw, absPath, "", key.maxSide, key.maxBytes, key.maxPixels)
	if err != nil {
		msg := "Gallery image could not be decoded for AI analysis"
		if errors.Is(err, imaging.ErrAnimatedImageRejected) {
			msg = err.Error()
		}
		return nil, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: msg, Err: err}
	}
	if !s.acquireBudget(context.Background(), weight) {
		return nil, nil
	}
	defer s.releaseBudget(weight)
	if !s.acquireCPU(context.Background()) {
		return nil, nil
	}
	defer s.releaseCPU()

	s.incMetric("vision_preview.decodes", 1)
	preview, err := imaging.EncodeVisionPreviewProbed(raw, probe, key.maxSide, key.maxBytes, key.maxPixels, "Gallery image preview could not fit within the size limit")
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
	raw, err := os.ReadFile(path)
	if err != nil {
		return imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Gallery image could not be decoded for AI analysis",
			Err:    err,
		}
	}
	return s.preparePreview(ctx, raw, path, "", "Gallery image could not be decoded for AI analysis")
}

// PreparePreviewFromBytes decodes and fits uploaded or generated image bytes under the vision memory budget.
func (s *Service) PreparePreviewFromBytes(ctx context.Context, raw []byte, filename, contentType string) (imaging.VisionPreviewResult, error) {
	return s.preparePreview(ctx, raw, filename, contentType, "Image data must be a fully decodable supported raster image")
}

func (s *Service) preparePreview(ctx context.Context, raw []byte, filename, contentType, fallbackDecodeMsg string) (imaging.VisionPreviewResult, error) {
	maxSide, maxBytes, maxPixels := s.limits()
	weight, probe, err := estimateWeight(raw, filename, contentType, maxSide, maxBytes, maxPixels)
	if err != nil {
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
	if !s.acquireBudget(ctx, weight) {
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
		defer s.releaseBudget(weight)
		if !s.acquireCPU(context.Background()) {
			ch <- result{err: errors.New("vision preview cpu slot unavailable")}
			return
		}
		defer s.releaseCPU()
		res, e := imaging.EncodeVisionPreviewProbed(raw, probe, maxSide, maxBytes, maxPixels, "Image preview could not fit within the size limit")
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
