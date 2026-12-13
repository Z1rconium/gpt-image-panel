package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
)

const (
	TextFlushChars       = 256
	TextFlushInterval    = 150 * time.Millisecond
	PersistInterval      = 1 * time.Second
	EventFlushMax        = 16
	EventFlushTick       = 250 * time.Millisecond
	DefaultEventPollTick = 400 * time.Millisecond
	StaleSweepTick       = 30 * time.Second
)

var TerminalEventTypes = map[string]bool{
	"turn.completed": true,
	"turn.failed":    true,
	"turn.cancelled": true,
}

func cloneBlockValue(v any) any {
	switch x := v.(type) {
	case nil, bool, string, float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case int16:
		return float64(x)
	case int8:
		return float64(x)
	case uint:
		return float64(x)
	case uint64:
		return float64(x)
	case uint32:
		return float64(x)
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		dst := make(map[string]any, len(x))
		for k, mv := range x {
			dst[k] = cloneBlockValue(mv)
		}
		return dst
	case map[string]string:
		dst := make(map[string]any, len(x))
		for k, mv := range x {
			dst[k] = mv
		}
		return dst
	case []any:
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = cloneBlockValue(item)
		}
		return dst
	case []string:
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = item
		}
		return dst
	case []map[string]any:
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = cloneBlockValue(item)
		}
		return dst
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return v
		}
		var dst any
		if err := json.Unmarshal(b, &dst); err != nil {
			return v
		}
		return dst
	}
}

func cloneBlock(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneBlockValue(v)
	}
	return dst
}

func cloneBlocks(src []map[string]any) []map[string]any {
	out := make([]map[string]any, len(src))
	for i, blk := range src {
		out[i] = cloneBlock(blk)
	}
	return out
}

// EventWriter owns Agent message blocks, streamed text deltas, and replayable turn events.
type EventWriter struct {
	run           *RunContext
	mu            sync.Mutex
	blocks        []map[string]any
	blockSeq      int
	textBlock     map[string]any
	// P2-2: streamed text accumulates as immutable chunks instead of
	// re-concatenating the full string on every delta (`cur + delta` copied
	// the whole text per shard: 4096 shards of a 16KiB text copied ~34MiB).
	// textChunks feeds materialization at flush/snapshot/persist points;
	// textRunes counts materialized content incrementally for citation
	// offsets. Both are guarded by mu.
	textChunks    []string
	textChunkLens int
	textRunes     int
	// awaitingFirstDelta flushes the first visible delta of a text block
	// immediately instead of waiting out TextFlushInterval.
	awaitingFirstDelta bool
	pendingChunks      []string
	pendingRunes       int
	lastTextEmit       time.Time
	lastPersist        time.Time
	revision           int
	savedRevision      int

	emitMu        sync.Mutex
	pendingEvents []agentstore.PendingTurnEvent
	nextEventSeq  int64
	hasEventSeq   bool

	persistMu sync.Mutex
}

// NewEventWriter constructs an EventWriter attached to run.
func NewEventWriter(run *RunContext) *EventWriter {
	return &EventWriter{
		run:                run,
		lastTextEmit:       time.Now(),
		awaitingFirstDelta: true,
	}
}

// materializeTextLocked writes the accumulated chunks into the active text
// block so snapshots, persistence and terminal reads see stable text. Callers
// hold w.mu.
func (w *EventWriter) materializeTextLocked() {
	if w.textBlock != nil {
		w.textBlock["text"] = w.currentTextLocked()
	}
}

func (w *EventWriter) currentTextLocked() string {
	if len(w.textChunks) == 1 {
		return w.textChunks[0]
	}
	return strings.Join(w.textChunks, "")
}

// CurrentTextRunes reports the rune count of the active text block's
// accumulated content without materializing it (citation offsets).
func (w *EventWriter) CurrentTextRunes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.textRunes
}

// CurrentTextBlockID reports the active text block's id, or "" when none.
func (w *EventWriter) CurrentTextBlockID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.textBlock == nil {
		return ""
	}
	id, _ := w.textBlock["id"].(string)
	return id
}

// BlocksSnapshot returns a deep-cloned slice of current message blocks.
func (w *EventWriter) BlocksSnapshot() []map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Materialize before cloning so streamed text is never read stale.
	w.materializeTextLocked()
	return cloneBlocks(w.blocks)
}

// NextBlockID allocates the next deterministic block ID (`t1`, `s1`, `c1`, `p1`, `i1`, `e1`).
func (w *EventWriter) NextBlockID(prefix string) string {
	w.mu.Lock()
	w.blockSeq++
	id := fmt.Sprintf("%s%d", prefix, w.blockSeq)
	w.mu.Unlock()
	return id
}

// BeginTextSegment starts a fresh text block on subsequent text deltas.
func (w *EventWriter) BeginTextSegment() {
	w.mu.Lock()
	w.textBlock = nil
	w.mu.Unlock()
}

// EnsureTextBlock creates or returns the active text block.
func (w *EventWriter) EnsureTextBlock(ctx context.Context) (map[string]any, error) {
	w.mu.Lock()
	if w.textBlock != nil {
		blk := w.textBlock
		w.mu.Unlock()
		return blk, nil
	}
	w.blockSeq++
	blk := map[string]any{
		"id":   fmt.Sprintf("t%d", w.blockSeq),
		"type": "text",
		"text": "",
	}
	w.textBlock = blk
	// A fresh block restarts chunk accumulation and the first-delta flush.
	w.textChunks = w.textChunks[:0]
	w.textChunkLens = 0
	w.textRunes = 0
	w.awaitingFirstDelta = true
	w.mu.Unlock()
	if err := w.UpsertBlock(ctx, blk); err != nil {
		return nil, err
	}
	return blk, nil
}

// Emit buffers an event and flushes immediately when batch threshold is reached.
func (w *EventWriter) Emit(ctx context.Context, eventType string, data map[string]any) error {
	w.emitMu.Lock()
	defer w.emitMu.Unlock()
	if w.run.isLeaseLost() {
		return nil
	}
	cp := maps.Clone(data)
	if cp == nil {
		cp = map[string]any{}
	}
	w.pendingEvents = append(w.pendingEvents, agentstore.PendingTurnEvent{Type: eventType, Data: cp})
	if len(w.pendingEvents) >= EventFlushMax {
		return w.flushEventsLocked(ctx)
	}
	return nil
}

// FlushEvents persists all buffered events to SQLite and wakes active SSE listeners.
func (w *EventWriter) FlushEvents(ctx context.Context) error {
	w.emitMu.Lock()
	defer w.emitMu.Unlock()
	return w.flushEventsLocked(ctx)
}

func (w *EventWriter) flushEventsLocked(ctx context.Context) error {
	if w.run.isLeaseLost() {
		w.pendingEvents = nil
		return nil
	}
	if len(w.pendingEvents) == 0 {
		return nil
	}
	if !w.hasEventSeq {
		cur, err := w.run.store.ReadEventCursor(ctx, w.run.turnID)
		if err != nil {
			return err
		}
		w.nextEventSeq = cur + 1
		w.hasEventSeq = true
	}
	batch := w.pendingEvents
	w.pendingEvents = nil

	owner := w.run.ownerForWrite()
	last, err := w.run.store.AppendTurnEvents(ctx, w.run.turnID, batch, w.nextEventSeq, owner)
	if err != nil {
		w.run.handleStoreErr(err)
		w.pendingEvents = append(batch, w.pendingEvents...)
		return err
	}
	w.nextEventSeq = last + 1
	w.run.notifyWakeup()
	return nil
}

// UpsertBlock updates or inserts blk in memory, queues `block.upsert`, and persists periodically.
func (w *EventWriter) UpsertBlock(ctx context.Context, blk map[string]any) error {
	snap := cloneBlock(blk)
	w.mu.Lock()
	w.revision++
	blkID, _ := snap["id"].(string)
	replaced := false
	for i, existing := range w.blocks {
		if eid, _ := existing["id"].(string); eid == blkID {
			w.blocks[i] = snap
			replaced = true
			break
		}
	}
	if !replaced {
		w.blocks = append(w.blocks, snap)
	}
	if w.textBlock != nil {
		if tid, _ := w.textBlock["id"].(string); tid == blkID {
			w.textBlock = snap
		}
	}
	w.mu.Unlock()

	if err := w.Emit(ctx, "block.upsert", map[string]any{"block": cloneBlock(snap)}); err != nil {
		return err
	}
	return w.MaybePersist(ctx)
}

// AddText appends visible text to the current text block and buffers incremental `block.text` deltas.
func (w *EventWriter) AddText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if _, err := w.EnsureTextBlock(ctx); err != nil {
		return err
	}
	runes := utf8.RuneCountInString(text)
	w.mu.Lock()
	// Immutable chunk append: no copy of the accumulated text per delta.
	w.textChunks = append(w.textChunks, text)
	w.textRunes += runes
	w.pendingChunks = append(w.pendingChunks, text)
	w.pendingRunes += runes
	w.revision++
	firstDelta := w.awaitingFirstDelta
	w.awaitingFirstDelta = false
	needFlush := firstDelta || w.pendingRunes >= TextFlushChars || time.Since(w.lastTextEmit) >= TextFlushInterval
	w.mu.Unlock()
	if needFlush {
		return w.FlushText(ctx)
	}
	return nil
}

// FlushText emits any buffered `block.text` delta and periodically persists message content.
func (w *EventWriter) FlushText(ctx context.Context) error {
	w.mu.Lock()
	if len(w.pendingChunks) == 0 || w.textBlock == nil {
		w.mu.Unlock()
		return nil
	}
	delta := strings.Join(w.pendingChunks, "")
	clear(w.pendingChunks)
	w.pendingChunks = w.pendingChunks[:0]
	w.pendingRunes = 0
	w.lastTextEmit = time.Now()
	// Keep the block's text in sync with everything emitted so far.
	w.materializeTextLocked()
	blkID, _ := w.textBlock["id"].(string)
	needPersist := time.Since(w.lastPersist) >= PersistInterval
	w.mu.Unlock()

	if err := w.Emit(ctx, "block.text", map[string]any{"block_id": blkID, "delta": delta}); err != nil {
		return err
	}
	if needPersist {
		return w.Persist(ctx)
	}
	return nil
}

// MaybePersist writes the current message blocks to SQLite if changed and interval elapsed.
func (w *EventWriter) MaybePersist(ctx context.Context) error {
	w.mu.Lock()
	unchanged := w.savedRevision == w.revision
	due := time.Since(w.lastPersist) >= PersistInterval
	w.mu.Unlock()
	if unchanged || w.run.isLeaseLost() || !due {
		return nil
	}
	return w.Persist(ctx)
}

// Persist writes the full text and blocks snapshot into agent_messages.
func (w *EventWriter) Persist(ctx context.Context) error {
	w.persistMu.Lock()
	defer w.persistMu.Unlock()
	if w.run.isLeaseLost() {
		return nil
	}
	w.mu.Lock()
	rev := w.revision
	// Materialize streamed text before cloning so persisted content matches
	// what the deltas emitted.
	w.materializeTextLocked()
	blocksSnap := cloneBlocks(w.blocks)
	w.mu.Unlock()

	var textParts []string
	for _, blk := range blocksSnap {
		if t, _ := blk["type"].(string); t == "text" {
			if txt, _ := blk["text"].(string); strings.TrimSpace(txt) != "" {
				textParts = append(textParts, txt)
			}
		}
	}
	owner := w.run.ownerForWrite()
	err := w.run.store.UpdateMessageContent(ctx, w.run.messageID, strings.Join(textParts, "\n\n"), blocksSnap, owner)
	if err != nil {
		w.run.handleStoreErr(err)
		return err
	}
	w.mu.Lock()
	w.savedRevision = rev
	w.lastPersist = time.Now()
	w.mu.Unlock()
	return nil
}

// AddErrorBlock flushes pending text and appends a structured `error` block.
func (w *EventWriter) AddErrorBlock(ctx context.Context, message string) error {
	if err := w.FlushText(ctx); err != nil {
		return err
	}
	return w.UpsertBlock(ctx, map[string]any{
		"id":      w.NextBlockID("e"),
		"type":    "error",
		"message": message,
	})
}
