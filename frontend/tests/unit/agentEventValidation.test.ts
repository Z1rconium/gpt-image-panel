import { afterEach, describe, expect, it, vi } from 'vitest';
import { openAgentTurnEvents } from '$lib/api/agent';
import { AgentStreamValidationError, parseAgentStreamEvent } from '$lib/api/agentEventValidation';
import { JsonEventSourceValidationError } from '$lib/api/events';
import type { AgentImageTaskBlock, AgentStreamEvent } from '$lib/api/types/agent';
import { AGENT_STREAM_LIMITS } from '$lib/utils/agentLimits';

function imageTask(): AgentImageTaskBlock {
  return {
    id: 'i1', type: 'image_task', call_id: 'c1', item_id: 'one', ref_label: 'round-1-image-1',
    round_no: 1, image_index: 1, job_id: null, prompt: 'a fox', mode: 'generate', source_refs: [],
    status: 'pending', stage: 'queued', error: null, image_id: null, filename: null
  };
}

describe('parseAgentStreamEvent', () => {
  it('reconstructs valid nested blocks and strips unsupported properties', () => {
    const event = parseAgentStreamEvent('block.upsert', {
      block: { ...imageTask(), unexpected: 'discard me' },
      extra: true
    }, 1);
    expect(event).toEqual({ event: 'block.upsert', data: { block: imageTask() } });
    expect(parseAgentStreamEvent('block.upsert', {
      block: { id: 'p1', type: 'batch_params', call_id: 'c1', status: 'ready', items: [{ id: 'one', prompt: 'a fox' }] }
    }, 2)).toMatchObject({ event: 'block.upsert', data: { block: { type: 'batch_params', items: [{ id: 'one' }] } } });
    expect(parseAgentStreamEvent('block.upsert', {
      block: { id: 'c1', type: 'sources', sources: [{ id: 's1', title: 'Source', url: 'https://example.com', text_block_id: null, start_index: null, end_index: null, excerpt: '' }] }
    }, 3)).toMatchObject({ event: 'block.upsert', data: { block: { type: 'sources' } } });
  });

  it.each([null, [], 'text', 42])('rejects malformed payload %j', (payload) => {
    expect(() => parseAgentStreamEvent('block.text', payload, 1)).toThrow(AgentStreamValidationError);
  });

  it.each([
    ['block.upsert', { block: null }],
    ['block.upsert', { block: { id: 't1', type: 'text', text: 7 } }],
    ['block.upsert', { block: { ...imageTask(), source_refs: null } }],
    ['block.upsert', { block: { id: 'p1', type: 'batch_params', call_id: 'c1', status: 'ready', items: null } }],
    ['block.upsert', { block: { id: 'c1', type: 'sources', sources: [null] } }],
    ['block.text', { block_id: 't1', delta: null }],
    ['turn.completed', { rounds_used: -1 }],
    ['turn.failed', { message: null }],
    ['turn.started', { turn_id: 't1', round_no: 1.5, model: 'm' }]
  ])('rejects invalid nested data for %s', (name, payload) => {
    expect(() => parseAgentStreamEvent(name, payload, 1)).toThrow(AgentStreamValidationError);
  });

  it.each([0, -1, 1.5, Number.MAX_SAFE_INTEGER + 1, Number.NaN])('rejects unsafe sequence ID %s', (id) => {
    expect(() => parseAgentStreamEvent('turn.cancelled', {}, id)).toThrow(AgentStreamValidationError);
  });

  it('enforces string and collection limits', () => {
    expect(() => parseAgentStreamEvent('block.upsert', {
      block: { id: 't1', type: 'text', text: 'x'.repeat(AGENT_STREAM_LIMITS.textChars + 1) }
    }, 1)).toThrow(AgentStreamValidationError);
    expect(() => parseAgentStreamEvent('block.upsert', {
      block: { id: 's1', type: 'search', call_id: 'c1', status: 'searching', action: 'search', queries: Array(AGENT_STREAM_LIMITS.arrayItems + 1).fill('q'), url: '' }
    }, 1)).toThrow(AgentStreamValidationError);
  });

  it('requires own properties instead of inherited values', () => {
    const payload = Object.create({ block: { id: 't1', type: 'text', text: 'inherited' } }) as Record<string, unknown>;
    expect(() => parseAgentStreamEvent('block.upsert', payload, 1)).toThrow(AgentStreamValidationError);
  });
});

class FakeEventSource {
  static readonly CONNECTING = 0;
  readonly close = vi.fn();
  readyState = 1;
  private listeners = new Map<string, (event: Event) => void>();

  constructor(readonly url: string) {}

  addEventListener(name: string, listener: (event: Event) => void) {
    this.listeners.set(name, listener);
  }

  emit(name: string, data: unknown, id: string) {
    this.listeners.get(name)?.({ data: JSON.stringify(data), lastEventId: id } as unknown as Event);
  }
}

afterEach(() => vi.unstubAllGlobals());

describe('openAgentTurnEvents validation boundary', () => {
  it('delivers validated events and closes on malformed null payloads', () => {
    vi.stubGlobal('EventSource', FakeEventSource);
    const onEvent = vi.fn<(event: AgentStreamEvent, id: number) => void>();
    const onError = vi.fn();
    const source = openAgentTurnEvents('turn-1', 0, { onEvent, onError }) as unknown as FakeEventSource;

    source.emit('block.text', { block_id: 't1', delta: 'hello', extra: true }, '1');
    expect(onEvent).toHaveBeenCalledWith({ event: 'block.text', data: { block_id: 't1', delta: 'hello' } }, 1);

    source.emit('block.text', null, '2');
    expect(onEvent).toHaveBeenCalledTimes(1);
    expect(onError).toHaveBeenCalledWith(expect.any(JsonEventSourceValidationError));
    expect(source.close).toHaveBeenCalled();
  });
});
