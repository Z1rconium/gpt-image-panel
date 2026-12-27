import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest';
import type { AgentStreamEvent } from '$lib/api/types/agent';
import type { PendingAgentEvent } from '$lib/stores/agentState';
import { AGENT_STREAM_LIMITS } from '$lib/utils/agentLimits';

const api = vi.hoisted(() => ({ openAgentTurnEvents: vi.fn() }));
vi.mock('$lib/api/agent', () => ({ openAgentTurnEvents: api.openAgentTurnEvents }));

import { createAgentStreamController } from '$lib/stores/agentStream';

type Handlers = {
  onEvent: (event: AgentStreamEvent, id: number) => void;
  onError?: () => void;
  onNetworkError?: () => void;
};
type Stream = { turnId: string; after: number; handlers: Handlers; close: ReturnType<typeof vi.fn> };

function event(delta = 'x'): AgentStreamEvent {
  return { event: 'block.text', data: { block_id: 't1', delta } };
}

let streams: Stream[];
let controller: ReturnType<typeof createAgentStreamController>;
let onBatch: Mock<(turnId: string, batch: PendingAgentEvent[]) => void>;
let onBroken: Mock<(turnId: string) => void>;

beforeEach(() => {
  streams = [];
  onBatch = vi.fn();
  onBroken = vi.fn();
  api.openAgentTurnEvents.mockReset().mockImplementation((turnId: string, after: number, handlers: Handlers) => {
    const stream = { turnId, after, handlers, close: vi.fn() };
    streams.push(stream);
    return { close: stream.close } as unknown as EventSource;
  });
  controller = createAgentStreamController({ onBatch, onBroken });
});

afterEach(() => {
  controller.close();
  vi.unstubAllGlobals();
});

describe('Agent stream sequencing', () => {
  it('deduplicates duplicate and older IDs before reduction and resumes after the applied cursor', () => {
    controller.attach('turn-1', true);
    const handlers = streams[0].handlers;
    handlers.onEvent(event('a'), 1);
    handlers.onEvent(event('b'), 2);
    handlers.onEvent(event('duplicate'), 2);
    handlers.onEvent(event('older'), 1);

    expect(onBatch).toHaveBeenCalledTimes(2);
    expect(onBatch.mock.calls.map((call) => call[1][0].seq)).toEqual([1, 2]);
    expect(onBatch.mock.calls.flatMap((call) => call[1])).toHaveLength(2);

    controller.attach('turn-1', false);
    expect(streams[1].after).toBe(2);
  });

  it.each([0, -1, 1.5, Number.MAX_SAFE_INTEGER + 1, Number.NaN])('breaks the stream for invalid ID %s', (id) => {
    controller.attach('turn-1', true);
    expect(() => streams[0].handlers.onEvent(event(), id)).not.toThrow();
    expect(onBatch).not.toHaveBeenCalled();
    expect(onBroken).toHaveBeenCalledWith('turn-1');
    expect(controller.connected).toBe(false);
  });

  it('contains reducer exceptions and does not advance the replay cursor', () => {
    onBatch.mockImplementation(() => { throw new Error('reducer failed'); });
    controller.attach('turn-1', true);
    expect(() => streams[0].handlers.onEvent(event(), 1)).not.toThrow();
    expect(onBroken).toHaveBeenCalledWith('turn-1');

    controller.attach('turn-1', false);
    expect(streams[1].after).toBe(0);
  });

  it('bounds pending events and cancels the scheduled frame on overflow', () => {
    let nextFrame = 0;
    const callbacks = new Map<number, FrameRequestCallback>();
    vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => {
      nextFrame += 1;
      callbacks.set(nextFrame, callback);
      return nextFrame;
    });
    vi.stubGlobal('cancelAnimationFrame', (id: number) => { callbacks.delete(id); });

    controller.attach('turn-1', true);
    for (let seq = 1; seq <= AGENT_STREAM_LIMITS.pendingEvents; seq += 1) {
      streams[0].handlers.onEvent(event(), seq);
    }
    expect(onBatch).not.toHaveBeenCalled();
    expect(callbacks.size).toBe(1);

    streams[0].handlers.onEvent(event(), AGENT_STREAM_LIMITS.pendingEvents + 1);
    expect(onBroken).toHaveBeenCalledWith('turn-1');
    expect(onBatch).not.toHaveBeenCalled();
    expect(callbacks.size).toBe(0);
    expect(controller.connected).toBe(false);
  });
});
