package ssefeed

import (
	"context"
	"fmt"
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

// Lease identifies an acquired SSE slot (in-memory or SQLite).
type Lease struct {
	ClientIP     string
	ConnectionID string
	InMemory     bool
}

// Limiter enforces global and per-IP SSE connection limits using in-memory counters in
// single-instance mode and SQLite sse_slots in multi-instance or fallback mode.
type Limiter struct {
	cfgStore *config.Store
	coord    *coordination.Store
	metrics  *observability.MetricsStore
	nowFn    func() time.Time
	topology *InstanceTopology

	memMu    sync.Mutex
	memSlots map[string]string
	memByIP  map[string]int
}

// NewLimiter creates an SSE Limiter.
func NewLimiter(cfgStore *config.Store, coord *coordination.Store, m *observability.MetricsStore) *Limiter {
	return &Limiter{
		cfgStore: cfgStore,
		coord:    coord,
		metrics:  m,
		nowFn:    func() time.Time { return time.Now().UTC() },
		memSlots: make(map[string]string),
		memByIP:  make(map[string]int),
	}
}

// SetTopology attaches an InstanceTopology tracker to enable single-instance in-memory limiting.
func (l *Limiter) SetTopology(t *InstanceTopology) {
	l.memMu.Lock()
	l.topology = t
	l.memMu.Unlock()
}

// ActiveCount returns the number of currently held in-memory SSE slots.
func (l *Limiter) ActiveCount() int {
	l.memMu.Lock()
	n := len(l.memSlots)
	l.memMu.Unlock()
	return n
}

func (l *Limiter) useInMemory() bool {
	l.memMu.Lock()
	t := l.topology
	l.memMu.Unlock()
	if t == nil || !t.IsSingleInstance() {
		return false
	}
	if l.cfgStore != nil {
		if cfg := l.cfgStore.Load(); cfg != nil && !cfg.GoSSEInMemoryLimiter {
			return false
		}
	}
	return true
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

// Acquire acquires an in-memory or SQLite SSE slot or returns a 429 DomainError.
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

	if l.useInMemory() {
		l.memMu.Lock()
		if l.memSlots == nil {
			l.memSlots = make(map[string]string)
		}
		if l.memByIP == nil {
			l.memByIP = make(map[string]int)
		}
		if len(l.memSlots) >= maxGlobal {
			l.memMu.Unlock()
			if l.metrics != nil {
				l.metrics.Increment("sse.rejected.global_limit", 1)
			}
			return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
		}
		if l.memByIP[ip] >= maxPerIP {
			l.memMu.Unlock()
			if l.metrics != nil {
				l.metrics.Increment("sse.rejected.per_ip_limit", 1)
			}
			return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
		}
		l.memSlots[connID] = ip
		l.memByIP[ip]++
		l.memMu.Unlock()
		if l.metrics != nil {
			l.metrics.Increment("sse.acquired", 1)
		}
		return &Lease{ClientIP: ip, ConnectionID: connID, InMemory: true}, nil
	}

	// Account for any still-open in-memory slots from before a single->multi transition.
	l.memMu.Lock()
	memGlobal := len(l.memSlots)
	memIP := l.memByIP[ip]
	l.memMu.Unlock()
	if memGlobal >= maxGlobal {
		if l.metrics != nil {
			l.metrics.Increment("sse.rejected.global_limit", 1)
		}
		return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
	}
	if memIP >= maxPerIP {
		if l.metrics != nil {
			l.metrics.Increment("sse.rejected.per_ip_limit", 1)
		}
		return nil, &errors.DomainError{Status: 429, Detail: "Too many SSE connections"}
	}

	now := l.nowFn()
	exp := now.Add(time.Duration(l.leaseSeconds()) * time.Second)
	ok, reason, err := l.coord.AcquireSSESlot(ctx, ip, connID, exp, now, maxGlobal-memGlobal, maxPerIP-memIP)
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
	return &Lease{ClientIP: ip, ConnectionID: connID, InMemory: false}, nil
}

// Release releases lease using a shielded non-cancellable context with 5s timeout so client disconnect never leaks a slot.
func (l *Limiter) Release(ctx context.Context, lease *Lease) {
	if lease == nil || lease.ConnectionID == "" {
		return
	}
	if lease.InMemory {
		l.memMu.Lock()
		ip, ok := l.memSlots[lease.ConnectionID]
		if ok {
			delete(l.memSlots, lease.ConnectionID)
			if cnt := l.memByIP[ip]; cnt <= 1 {
				delete(l.memByIP, ip)
			} else {
				l.memByIP[ip] = cnt - 1
			}
		}
		l.memMu.Unlock()
		if l.metrics != nil {
			if ok {
				l.metrics.Increment("sse.released", 1)
			} else {
				l.metrics.Increment("sse.release_missed", 1)
			}
		}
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
		if lease.InMemory {
			c.mu.Lock()
			c.lastRefresh = now
			c.mu.Unlock()
		} else {
			exp := now.Add(time.Duration(c.limiter.leaseSeconds()) * time.Second)
			ok, err := c.limiter.coord.RefreshSSESlot(ctx, lease.ConnectionID, exp, now)
			if c.limiter.metrics != nil {
				if err != nil {
					c.limiter.metrics.Increment("sse.refresh.sqlite_errors", 1)
				} else if ok {
					c.limiter.metrics.Increment("sse.refreshed", 1)
				} else {
					c.limiter.metrics.Increment("sse.refresh_missed", 1)
				}
			}
			if err != nil || !ok {
				return "stop"
			}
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

// SerializeSSEEvent formats one SSE event block using MarshalNoEscapeHTML.
func SerializeSSEEvent(eventName string, data any, eventID *int64) ([]byte, error) {
	payload, err := utils.MarshalNoEscapeHTML(data)
	if err != nil {
		return nil, err
	}
	if eventID != nil {
		return []byte(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", *eventID, eventName, string(payload))), nil
	}
	return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", eventName, string(payload))), nil
}
