package observability

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// TimingSummary mirrors Python MetricsStore._summarize_samples output.
type TimingSummary struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
	Max   float64 `json:"max"`
}

// Snapshot holds raw counters and summarized timing distributions.
type Snapshot struct {
	Counters  map[string]int64         `json:"counters"`
	TimingsMs map[string]TimingSummary `json:"timings_ms"`
}

// WorkerMetricsPayload represents one worker's snapshot payload in /api/metrics.
type WorkerMetricsPayload struct {
	Counters  map[string]int64         `json:"counters"`
	TimingsMs map[string]TimingSummary `json:"timings_ms"`
	Gauges    map[string]float64       `json:"gauges"`
	Rates     map[string]float64       `json:"rates"`
}

// WorkerSnapshot represents one worker entry in /api/metrics.workers.
type WorkerSnapshot struct {
	WorkerID   string               `json:"worker_id"`
	UpdatedAt  string               `json:"updated_at"`
	AgeSeconds *float64             `json:"age_seconds"`
	Snapshot   WorkerMetricsPayload `json:"snapshot"`
}

// BackgroundLease represents an active lease row in background_leases.
type BackgroundLease struct {
	Name           string  `json:"name"`
	Owner          string  `json:"owner"`
	LeaseExpiresAt string  `json:"lease_expires_at"`
	UpdatedAt      string  `json:"updated_at"`
	CompletedAt    *string `json:"completed_at"`
}

// FullMetricsSnapshot mirrors /api/metrics JSON payload.
type FullMetricsSnapshot struct {
	Enabled          bool                     `json:"enabled"`
	Counters         map[string]int64         `json:"counters"`
	TimingsMs        map[string]TimingSummary `json:"timings_ms"`
	Gauges           map[string]float64       `json:"gauges"`
	Rates            map[string]float64       `json:"rates"`
	WorkerID         string                   `json:"worker_id"`
	BackgroundLeases []BackgroundLease        `json:"background_leases"`
	Workers          []WorkerSnapshot         `json:"workers"`
}

// MetricsStore is a thread-safe in-memory counter and latency histogram store.
//
// Counters are per-name atomics reached through an RWMutex-guarded map, and
// timing samples live in per-name lock-free rings: the hot paths (one counter
// bump per request, per SSE event, per DB call) never queue behind one
// process-wide mutex, even when every request writes the same metric name.
type MetricsStore struct {
	countersMu sync.RWMutex
	maxSamples int
	counters   map[string]*atomic.Int64

	ringsMu sync.RWMutex
	rings   map[string]*sampleRing
}

// sampleRing is a fixed-capacity ring of float64 samples. Writers only perform
// an atomic head bump plus one atomic slot store, so concurrent observers of
// the same metric name do not serialize on a shared lock. Snapshots are
// best-effort: a sample landing while a snapshot reads the ring may be
// double-counted or missed, which is acceptable for latency summaries.
type sampleRing struct {
	buf  []atomic.Uint64 // float64 bits, one slot per sample
	cap  uint64
	head atomic.Uint64 // total add() calls; slot of the i-th write is (i-1)%cap

	// summaryMu guards the cached timing summary: consecutive snapshots
	// without new samples reuse the sorted percentiles instead of copying
	// and re-sorting the ring on every scrape (P2-2 / A4).
	summaryMu   sync.Mutex
	cachedHead  uint64
	cachedCount uint64
	cached      TimingSummary
}

func newSampleRing(capacity int) *sampleRing {
	if capacity < 1 {
		capacity = 1
	}
	return &sampleRing{
		buf: make([]atomic.Uint64, capacity),
		cap: uint64(capacity),
	}
}

func (r *sampleRing) add(v float64) {
	idx := r.head.Add(1) - 1
	r.buf[idx%r.cap].Store(math.Float64bits(v))
}

// summary returns the timing summary for the samples at the current head.
// The ring snapshot is taken under summaryMu so concurrent scrapes reuse the
// sorted result when no new sample arrived.
func (r *sampleRing) summary() TimingSummary {
	r.summaryMu.Lock()
	defer r.summaryMu.Unlock()
	total := r.head.Load()
	n := total
	if n > r.cap {
		n = r.cap
	}
	if r.cached != (TimingSummary{}) && r.cachedHead == total && r.cachedCount == n {
		return r.cached
	}
	out := make([]float64, 0, n)
	start := (total - n) % r.cap
	for i := uint64(0); i < n; i++ {
		slot := (start + i) % r.cap
		out = append(out, math.Float64frombits(r.buf[slot].Load()))
	}
	summary := summarizeSamples(out)
	r.cachedHead = total
	r.cachedCount = n
	r.cached = summary
	return summary
}

// NewMetricsStore creates a MetricsStore retaining at most maxSamples (min 100) per metric.
func NewMetricsStore(maxSamples int) *MetricsStore {
	if maxSamples <= 0 {
		maxSamples = 2048
	}
	if maxSamples < 100 {
		maxSamples = 100
	}
	m := &MetricsStore{
		maxSamples: maxSamples,
		counters:   make(map[string]*atomic.Int64),
		rings:      make(map[string]*sampleRing),
	}
	return m
}

// Increment adds value to counter name when value > 0.
func (m *MetricsStore) Increment(name string, value int64) {
	if m == nil || value <= 0 {
		return
	}
	m.countersMu.RLock()
	c := m.counters[name]
	m.countersMu.RUnlock()
	if c != nil {
		c.Add(value)
		return
	}
	m.countersMu.Lock()
	c = m.counters[name]
	if c == nil {
		c = &atomic.Int64{}
		m.counters[name] = c
	}
	m.countersMu.Unlock()
	c.Add(value)
}

// ObserveMs records one non-negative millisecond sample for name.
func (m *MetricsStore) ObserveMs(name string, elapsedMs float64) {
	if m == nil || elapsedMs < 0 || math.IsNaN(elapsedMs) || math.IsInf(elapsedMs, 0) {
		return
	}
	m.ringsMu.RLock()
	ring := m.rings[name]
	m.ringsMu.RUnlock()
	if ring != nil {
		ring.add(elapsedMs)
		return
	}
	m.ringsMu.Lock()
	ring = m.rings[name]
	if ring == nil {
		ring = newSampleRing(m.maxSamples)
		m.rings[name] = ring
	}
	m.ringsMu.Unlock()
	ring.add(elapsedMs)
}

// Snapshot returns a copy of current counters and timing summaries.
func (m *MetricsStore) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{
			Counters:  map[string]int64{},
			TimingsMs: map[string]TimingSummary{},
		}
	}
	m.countersMu.RLock()
	counters := make(map[string]int64, len(m.counters))
	for name, c := range m.counters {
		counters[name] = c.Load()
	}
	m.countersMu.RUnlock()

	m.ringsMu.RLock()
	rings := make(map[string]*sampleRing, len(m.rings))
	for name, ring := range m.rings {
		rings[name] = ring
	}
	m.ringsMu.RUnlock()

	timings := make(map[string]TimingSummary, len(rings))
	for name, ring := range rings {
		timings[name] = ring.summary()
	}
	return Snapshot{
		Counters:  counters,
		TimingsMs: timings,
	}
}

// Reset clears all counters and timing samples.
func (m *MetricsStore) Reset() {
	if m == nil {
		return
	}
	m.countersMu.Lock()
	clear(m.counters)
	m.countersMu.Unlock()
	m.ringsMu.Lock()
	clear(m.rings)
	m.ringsMu.Unlock()
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round6(v float64) float64 {
	return math.Round(v*1000000) / 1000000
}

func percentile(sortedVals []float64, p float64) float64 {
	if len(sortedVals) == 0 {
		return 0
	}
	idx := int(math.RoundToEven(float64(len(sortedVals)-1) * p))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sortedVals) {
		idx = len(sortedVals) - 1
	}
	return sortedVals[idx]
}

// summarizeSamples computes the timing summary, taking ownership of vals
// (sorting in place); callers must pass a slice they no longer need.
func summarizeSamples(vals []float64) TimingSummary {
	if len(vals) == 0 {
		return TimingSummary{}
	}
	sort.Float64s(vals)
	return TimingSummary{
		Count: len(vals),
		P50:   round2(percentile(vals, 0.50)),
		P95:   round2(percentile(vals, 0.95)),
		P99:   round2(percentile(vals, 0.99)),
		Max:   round2(vals[len(vals)-1]),
	}
}

// FailureRates computes generation and edit failure ratios matching observability.failure_rates.
func FailureRates(counters map[string]int64) map[string]float64 {
	rates := make(map[string]float64, 2)
	for _, op := range []string{"generation", "edit"} {
		failed := counters["image_jobs."+op+".failed"]
		succeeded := counters["image_jobs."+op+".succeeded"]
		total := failed + succeeded
		if total > 0 {
			rates["image_jobs."+op+".failure_ratio"] = round6(float64(failed) / float64(total))
		} else {
			rates["image_jobs."+op+".failure_ratio"] = 0
		}
	}
	return rates
}

func metricName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "metric"
	}
	return out
}

func formatMetricValue(v float64) string {
	if math.Trunc(v) == v && !math.IsInf(v, 0) && !math.IsNaN(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	s := fmt.Sprintf("%.6f", v)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" || s == "-0" {
		return "0"
	}
	return s
}

func metricLabelValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

// FormatPrometheusMetrics renders Prometheus text exposition matching backend/app/core/observability.py.
func FormatPrometheusMetrics(snapshot FullMetricsSnapshot, namespace string) string {
	if namespace == "" {
		namespace = "gpt_image_panel"
	}
	var lines []string

	counterNames := sortedMapKeys(snapshot.Counters)
	for _, name := range counterNames {
		mName := fmt.Sprintf("%s_%s_total", namespace, metricName(name))
		lines = append(lines, "# TYPE "+mName+" counter")
		lines = append(lines, fmt.Sprintf("%s %d", mName, snapshot.Counters[name]))
	}

	gaugeNames := sortedMapKeys(snapshot.Gauges)
	for _, name := range gaugeNames {
		mName := fmt.Sprintf("%s_%s", namespace, metricName(name))
		lines = append(lines, "# TYPE "+mName+" gauge")
		lines = append(lines, fmt.Sprintf("%s %s", mName, formatMetricValue(snapshot.Gauges[name])))
	}

	rateNames := sortedMapKeys(snapshot.Rates)
	for _, name := range rateNames {
		mName := fmt.Sprintf("%s_%s", namespace, metricName(name))
		lines = append(lines, "# TYPE "+mName+" gauge")
		lines = append(lines, fmt.Sprintf("%s %s", mName, formatMetricValue(snapshot.Rates[name])))
	}

	timingNames := sortedMapKeys(snapshot.TimingsMs)
	for _, name := range timingNames {
		summary := snapshot.TimingsMs[name]
		base := fmt.Sprintf("%s_%s", namespace, metricName(name))
		lines = append(lines, "# TYPE "+base+"_count gauge")
		lines = append(lines, fmt.Sprintf("%s_count %d", base, summary.Count))
		for _, pair := range []struct {
			field string
			val   float64
		}{
			{"p50", summary.P50},
			{"p95", summary.P95},
			{"p99", summary.P99},
			{"max", summary.Max},
		} {
			mName := fmt.Sprintf("%s_%s_ms", base, pair.field)
			lines = append(lines, "# TYPE "+mName+" gauge")
			lines = append(lines, fmt.Sprintf("%s %s", mName, formatMetricValue(pair.val)))
		}
	}

	for _, w := range snapshot.Workers {
		if w.WorkerID == "" {
			continue
		}
		label := fmt.Sprintf(`worker_id="%s"`, metricLabelValue(w.WorkerID))
		ageName := namespace + "_worker_snapshot_age_seconds"
		lines = append(lines, "# TYPE "+ageName+" gauge")
		ageVal := 0.0
		if w.AgeSeconds != nil {
			ageVal = *w.AgeSeconds
		}
		lines = append(lines, fmt.Sprintf("%s{%s} %s", ageName, label, formatMetricValue(ageVal)))

		for _, name := range sortedMapKeys(w.Snapshot.Counters) {
			mName := fmt.Sprintf("%s_worker_%s_total", namespace, metricName(name))
			lines = append(lines, "# TYPE "+mName+" counter")
			lines = append(lines, fmt.Sprintf("%s{%s} %d", mName, label, w.Snapshot.Counters[name]))
		}
		for _, name := range sortedMapKeys(w.Snapshot.Gauges) {
			mName := fmt.Sprintf("%s_worker_%s", namespace, metricName(name))
			lines = append(lines, "# TYPE "+mName+" gauge")
			lines = append(lines, fmt.Sprintf("%s{%s} %s", mName, label, formatMetricValue(w.Snapshot.Gauges[name])))
		}
		for _, name := range sortedMapKeys(w.Snapshot.Rates) {
			mName := fmt.Sprintf("%s_worker_%s", namespace, metricName(name))
			lines = append(lines, "# TYPE "+mName+" gauge")
			lines = append(lines, fmt.Sprintf("%s{%s} %s", mName, label, formatMetricValue(w.Snapshot.Rates[name])))
		}
	}

	if len(lines) == 0 {
		return "\n"
	}
	return strings.Join(lines, "\n") + "\n"
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// JobStageTimer records per-stage wall-clock durations (ms) for one unit or job.
type JobStageTimer struct {
	mu      sync.Mutex
	timings map[string]float64
}

// NewJobStageTimer creates a JobStageTimer.
func NewJobStageTimer() *JobStageTimer {
	return &JobStageTimer{timings: make(map[string]float64)}
}

// Record adds or accumulates durationMs under stage.
func (t *JobStageTimer) Record(stage string, durationMs float64) {
	if t == nil || stage == "" || durationMs < 0 || math.IsNaN(durationMs) || math.IsInf(durationMs, 0) {
		return
	}
	t.mu.Lock()
	t.timings[stage] += math.Round(durationMs*1000.0) / 1000.0
	t.mu.Unlock()
}

// ObserveSince records elapsed milliseconds since started under stage.
func (t *JobStageTimer) ObserveSince(stage string, started time.Time) {
	t.Record(stage, float64(time.Since(started).Nanoseconds())/1e6)
}

// Snapshot returns a copy of recorded stage timings.
func (t *JobStageTimer) Snapshot() map[string]float64 {
	if t == nil {
		return map[string]float64{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]float64, len(t.timings))
	for k, v := range t.timings {
		out[k] = v
	}
	return out
}

// UsageSink captures the latest normalized/raw usage map emitted by an upstream call.
type UsageSink struct {
	mu    sync.Mutex
	usage map[string]any
}

// NewUsageSink creates a UsageSink.
func NewUsageSink() *UsageSink {
	return &UsageSink{}
}

// Record stores raw usage if non-empty.
func (u *UsageSink) Record(raw map[string]any) {
	if u == nil || len(raw) == 0 {
		return
	}
	u.mu.Lock()
	u.usage = maps.Clone(raw)
	u.mu.Unlock()
}

// Usage returns a copy of the captured usage map, or nil if unset.
func (u *UsageSink) Usage() map[string]any {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return maps.Clone(u.usage)
}
