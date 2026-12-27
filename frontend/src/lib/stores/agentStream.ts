/**
 * Owns the live connection to one running turn: the EventSource, the request
 * epoch that invalidates callbacks of a replaced connection, the replay cursor,
 * and the per-frame batching of incoming events. It knows nothing about the
 * store's state; interpretation happens in the `onBatch` callback.
 */
import { openAgentTurnEvents } from '$lib/api/agent';
import { AGENT_STREAM_LIMITS } from '$lib/utils/agentLimits';
import type { PendingAgentEvent } from './agentState';

export type AgentStreamHandlers = {
  /** Events for the attached turn, already ordered, delivered once per animation frame. */
  onBatch: (turnId: string, batch: PendingAgentEvent[]) => void;
  /** The connection failed in a way EventSource will not recover from by itself. */
  onBroken: (turnId: string) => void;
};

export function createAgentStreamController(handlers: AgentStreamHandlers) {
  let source: EventSource | null = null;
  let epoch = 0;
  let turnId: string | null = null;
  let lastSeq = 0;
  let pending: PendingAgentEvent[] = [];
  let frame: number | null = null;

  function cancelFrame() {
    if (frame !== null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(frame);
    frame = null;
  }

  /** Drop the connection; callbacks of the old one become no-ops. */
  function close() {
    epoch += 1;
    if (source) source.close();
    source = null;
    turnId = null;
    pending = [];
    cancelFrame();
  }

  function breakStream(id: string) {
    if (turnId !== id) return;
    close();
    handlers.onBroken(id);
  }

  /** Deliver everything buffered so far in one batch. */
  function flush() {
    cancelFrame();
    if (!pending.length || !turnId) {
      pending = [];
      return;
    }
    const batch = pending;
    const batchTurn = turnId;
    const batchEpoch = epoch;
    pending = [];
    try {
      handlers.onBatch(batchTurn, batch);
    } catch {
      // The batch was not reduced successfully. Keep the replay cursor unchanged
      // and use the store's bounded recovery path instead of throwing into SSE.
      if (epoch === batchEpoch && turnId === batchTurn) breakStream(batchTurn);
      return;
    }
    // A terminal handler may close the stream. A replaced/attached turn may not
    // inherit this batch's cursor, but a close still records the applied replay position.
    if (epoch === batchEpoch || turnId === null) {
      for (const entry of batch) if (entry.seq > lastSeq) lastSeq = entry.seq;
    }
  }

  function enqueue(forTurn: string, entry: PendingAgentEvent) {
    if (turnId !== forTurn) return;
    if (!Number.isSafeInteger(entry.seq) || entry.seq <= 0) {
      breakStream(forTurn);
      return;
    }
    const previousSeq = pending.length ? pending[pending.length - 1].seq : lastSeq;
    // Reconnect replays can repeat frames. Deduplicate before buffering or reduction.
    if (entry.seq <= previousSeq) return;
    if (pending.length >= AGENT_STREAM_LIMITS.pendingEvents) {
      breakStream(forTurn);
      return;
    }
    pending.push(entry);
    if (typeof requestAnimationFrame !== 'function') {
      flush();
      return;
    }
    if (frame !== null) return;
    frame = requestAnimationFrame(() => {
      frame = null;
      flush();
    });
  }

  /** Follow `id`, replaying from the last applied event unless `fresh` resets the cursor. */
  function attach(id: string, fresh: boolean) {
    flush();
    close();
    if (fresh) lastSeq = 0;
    turnId = id;
    const mine = epoch;
    source = openAgentTurnEvents(id, lastSeq, {
      onEvent: (event, eventId) => {
        if (mine === epoch) enqueue(id, { event, seq: eventId });
      },
      onError: () => {
        if (mine === epoch) handlers.onBroken(id);
      },
      // EventSource reconnects by itself and resumes through Last-Event-ID.
      onNetworkError: () => {}
    });
  }

  function dispose() {
    flush();
    close();
    cancelFrame();
    pending = [];
  }

  return {
    attach,
    close,
    flush,
    dispose,
    get connected() {
      return source !== null;
    }
  };
}
