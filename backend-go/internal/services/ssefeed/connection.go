package ssefeed

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

const (
	// KeepAliveFrame matches SSE keep-alive comment frame.
	KeepAliveFrame          = ": keep-alive\n\n"
	DefaultKeepAliveSeconds = 15.0
)

// Lease identifies an acquired SQLite SSE slot.
type Lease struct {
	ClientIP     string
	ConnectionID string
}

// Limiter enforces global and per-IP SSE connection limits across processes.
type Limiter struct {
	cfgStore *config.Store
	coord    *coordination.Store
	metrics  *observability.MetricsStore
	nowFn    func() time.Time
}

// NewLimiter creates an SSE Limiter.
func NewLimiter(cfgStore *config.Store, coord *coordination.Store, m *observability.MetricsStore) *Limiter {
	return &Limiter{
		cfgStore: cfgStore,
		coord:    coord,
		metrics:  m,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

func (l *Limiter) leaseSeconds() int {
	ttl := 3600
	if cfg := l.cfgStore.Load(); cfg != nil && cfg.SSEConnectionTTLSeconds > 0 {
		ttl = cfg.SSEConnectionTTLSeconds
	}
	return max(15, min(60, ttl))
}

func (l *Limiter) refreshInterval() time.Duration {
	return time.Duration(max(5.0, float64(l.leaseSeconds())/2.0) * float64(time.Second))
}

func (l *Limiter) ttlLimit() time.Duration {
	if cfg := l.cfgStore.Load(); cfg != nil && cfg.SSEConnectionTTLSeconds > 0 {
		return time.Duration(cfg.SSEConnectionTTLSeconds) * time.Second
	}
	return 3600 * time.Second
}

// Acquire acquires a SQLite SSE slot or returns a 429 DomainError.
func (l *Limiter) Acquire(ctx context.Context, clientIP string) (*Lease, error) {
	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		ip = "unknown"
	}
	if len(ip) > 256 {
		ip = ip[:256]
	}
	connID := utils.NewCorrelationID()
	cfg := l.cfgStore.Load()
	maxGlobal := 200
	maxPerIP := 10
	if cfg != nil {
		if cfg.MaxSSESubscribersGlobal > 0 {
			maxGlobal = cfg.MaxSSESubscribersGlobal
		}
		if cfg.MaxSSESubscribersPerIP > 0 {
			maxPerIP = cfg.MaxSSESubscribersPerIP
		}
	}

	now := l.nowFn()
	exp := now.Add(time.Duration(l.leaseSeconds()) * time.Second)
	ok, reason, err := l.coord.AcquireSSESlot(ctx, ip, connID, exp, now, maxGlobal, maxPerIP)
	if err != nil {
		if l.metrics != nil {
			l.metrics.Increment("sse.acquire.sqlite_errors", 1)
		}
		return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
	}
	if !ok {
		if l.metrics != nil {
			l.metrics.Increment("sse.rejected."+reason, 1)
		}
		return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
	}
	if l.metrics != nil {
		l.metrics.Increment("sse.acquired", 1)
	}
	return &Lease{ClientIP: ip, ConnectionID: connID}, nil
}

// Release releases lease using a shielded non-cancellable context with 5s timeout so client disconnect never leaks a slot.
func (l *Limiter) Release(ctx context.Context, lease *Lease) {
	if lease == nil || lease.ConnectionID == "" {
		return
	}
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ok, err := l.coord.ReleaseSSESlot(relCtx, lease.ConnectionID, l.nowFn())
	if l.metrics != nil {
		if err != nil {
			l.metrics.Increment("sse.release.sqlite_errors", 1)
		} else if ok {
			l.metrics.Increment("sse.released", 1)
		} else {
			l.metrics.Increment("sse.release_missed", 1)
		}
	}
}

// ConnectionOption configures Connection behavior.
type ConnectionOption func(*Connection)

// WithIdleTTLOnly restricts TTL expiration checks to idle periods (for Agent SSE streams).
func WithIdleTTLOnly(enabled bool) ConnectionOption {
	return func(c *Connection) {
		c.idleTTLOnly = enabled
	}
}

// Connection manages heartbeat, keep-alive, TTL, lease refresh, and shielded Close for one SSE HTTP stream.
type Connection struct {
	limiter        *Limiter
	lease          *Lease
	keepAlive      time.Duration
	ttl            time.Duration
	idleTTLOnly    bool
	startedAt      time.Time
	lastRefresh    time.Time
	lastSentAt     time.Time
	lastActivityAt time.Time
	mu             sync.Mutex
	closed         bool
}

// OpenConnection acquires an SSE slot and returns an active Connection.
func OpenConnection(ctx context.Context, limiter *Limiter, clientIP string, opts ...ConnectionOption) (*Connection, error) {
	lease, err := limiter.Acquire(ctx, clientIP)
	if err != nil {
		return nil, err
	}
	now := limiter.nowFn()
	c := &Connection{
		limiter:        limiter,
		lease:          lease,
		keepAlive:      time.Duration(DefaultKeepAliveSeconds * float64(time.Second)),
		ttl:            limiter.ttlLimit(),
		startedAt:      now,
		lastRefresh:    now,
		lastSentAt:     now,
		lastActivityAt: now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// Now returns the limiter clock timestamp.
func (c *Connection) Now() time.Time {
	return c.limiter.nowFn()
}

// MarkSent records emission of a real SSE frame for keep-alive and idle-TTL timing.
func (c *Connection) MarkSent() {
	now := c.limiter.nowFn()
	c.mu.Lock()
	c.lastSentAt = now
	c.lastActivityAt = now
	c.mu.Unlock()
}

// WaitTimeout returns the bounded sleep duration before the next keep-alive or TTL check.
func (c *Connection) WaitTimeout(idleCheck time.Duration) time.Duration {
	c.mu.Lock()
	now := c.limiter.nowFn()
	remKA := max(100*time.Millisecond, c.keepAlive-now.Sub(c.lastSentAt))
	ttlAnchor := c.startedAt
	if c.idleTTLOnly {
		ttlAnchor = c.lastActivityAt
	}
	remTTL := max(100*time.Millisecond, c.ttl-now.Sub(ttlAnchor))
	c.mu.Unlock()
	return min(idleCheck, min(remKA, remTTL))
}

// Heartbeat checks cancellation, refreshes the SQLite slot, and checks TTL+keepalive with idle=true.
func (c *Connection) Heartbeat(ctx context.Context) string {
	return c.HeartbeatWithIdle(ctx, true)
}

// HeartbeatWithIdle performs lease refresh and cancellation checks, checking TTL/keepalive only when idle is true (or idleTTLOnly is false).
func (c *Connection) HeartbeatWithIdle(ctx context.Context, idle bool) string {
	if ctx.Err() != nil {
		return "stop"
	}
	c.mu.Lock()
	closed := c.closed
	lease := c.lease
	lastRefresh := c.lastRefresh
	c.mu.Unlock()
	if closed || lease == nil {
		return "stop"
	}

	now := c.limiter.nowFn()
	if now.Sub(lastRefresh) >= c.limiter.refreshInterval() {
		exp := now.Add(time.Duration(c.limiter.leaseSeconds()) * time.Second)
		res, err := c.limiter.coord.RefreshSSESlot(ctx, lease.ConnectionID, exp, now)
		if c.limiter.metrics != nil {
			switch {
			case err != nil:
				c.limiter.metrics.Increment("sse.refresh.sqlite_errors", 1)
			case res == coordination.SSESlotRefreshed:
				c.limiter.metrics.Increment("sse.refreshed", 1)
			case res == coordination.SSESlotMissing:
				c.limiter.metrics.Increment("sse.refresh_missed", 1)
			}
		}
		if err != nil || res == coordination.SSESlotMissing {
			return "stop"
		}
		// SSESlotRefreshBusy: the global write lock was held; leave lastRefresh
		// untouched so the next heartbeat retries within the lease window.
		if res == coordination.SSESlotRefreshed {
			c.mu.Lock()
			c.lastRefresh = now
			c.mu.Unlock()
		}
	}

	if !idle {
		return "continue"
	}
	return c.CheckIdle()
}

// CheckIdle returns "stop" if TTL expired, "keepalive" if a keep-alive ping is due, or "continue".
func (c *Connection) CheckIdle() string {
	now := c.limiter.nowFn()
	c.mu.Lock()
	defer c.mu.Unlock()
	ttlAnchor := c.startedAt
	if c.idleTTLOnly {
		ttlAnchor = c.lastActivityAt
	}
	if now.Sub(ttlAnchor) > c.ttl {
		return "stop"
	}
	if now.Sub(c.lastSentAt) >= c.keepAlive {
		c.lastSentAt = now
		return "keepalive"
	}
	return "continue"
}

// Close releases the SSE SQLite slot idempotently even if ctx was already cancelled.
func (c *Connection) Close(ctx context.Context) {
	c.mu.Lock()
	if c.closed || c.lease == nil {
		c.mu.Unlock()
		return
	}
	c.closed = true
	lease := c.lease
	c.lease = nil
	c.mu.Unlock()
	c.limiter.Release(ctx, lease)
}

// EncodeEventPayload encodes SSE data exactly as the wire frames do.
func EncodeEventPayload(data any) ([]byte, error) {
	payload, err := utils.MarshalNoEscapeHTML(data)
	if err != nil {
		return json.Marshal(data)
	}
	return payload, nil
}

// PayloadDigest returns the content digest used to deduplicate SSE frames.
func PayloadDigest(payload []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(payload)
	return h.Sum64()
}

// SerializeSSEEvent formats one SSE event block, encoding data once for this frame.
func SerializeSSEEvent(eventName string, data any, eventID *int64) ([]byte, error) {
	var payload []byte
	if data != nil {
		var err error
		if payload, err = EncodeEventPayload(data); err != nil {
			return nil, err
		}
	} else {
		payload = []byte("null")
	}
	return serializeSSEFrame(eventName, payload, eventID), nil
}

// SerializeEventFrame formats a published Event, reusing the payload the publisher encoded once.
func SerializeEventFrame(ev Event) ([]byte, error) {
	return SerializeSSEEventWithPayload(ev.Event, ev.Data, ev.Payload, nil)
}

// SerializeSSEEventWithPayload formats one SSE event block from an already encoded payload,
// encoding data only when payload is nil.
func SerializeSSEEventWithPayload(eventName string, data any, payload []byte, eventID *int64) ([]byte, error) {
	if payload == nil {
		return SerializeSSEEvent(eventName, data, eventID)
	}
	return serializeSSEFrame(eventName, payload, eventID), nil
}

// FrameDigest returns the content digest of the event's data for frame deduplication,
// encoding Data only when the publisher did not pre-encode it.
func (ev Event) FrameDigest() (uint64, error) {
	if ev.Payload != nil {
		return ev.Digest, nil
	}
	if ev.Data == nil {
		return PayloadDigest([]byte("null")), nil
	}
	payload, err := EncodeEventPayload(ev.Data)
	if err != nil {
		return 0, err
	}
	return PayloadDigest(payload), nil
}

// serializeSSEFrame appends one "event:/data:" block into a single allocation.
func serializeSSEFrame(eventName string, payload []byte, eventID *int64) []byte {
	size := len(eventName) + len(payload) + len("event: \ndata: \n\n")
	if eventID != nil {
		size += len("id: \n") + 20
	}
	frame := make([]byte, 0, size)
	if eventID != nil {
		frame = append(frame, "id: "...)
		frame = strconv.AppendInt(frame, *eventID, 10)
		frame = append(frame, '\n')
	}
	frame = append(frame, "event: "...)
	frame = append(frame, eventName...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, payload...)
	frame = append(frame, "\n\n"...)
	return frame
}
