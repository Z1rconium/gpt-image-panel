import { describe, expect, it, vi } from 'vitest';
import { ApiError } from '$lib/api/client';
import {
  ASSISTANT_MODELS_CACHE_MS,
  assistantModelsErrorKind,
  createAssistantModelsController,
  normalizeAssistantModels,
  type AssistantModelsConnection,
  type AssistantModelsState
} from '$lib/features/assistant/models';
import type { AssistantModelsRequest } from '$lib/api/types/assistant';

const draft = (overrides: Partial<Extract<AssistantModelsConnection, { kind: 'draft' }>> = {}): AssistantModelsConnection => ({
  kind: 'draft',
  apiUrl: 'https://relay.example/v1',
  apiKey: 'sk-secret-value',
  ...overrides
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

function tracked() {
  const states: AssistantModelsState[] = [];
  return { states, record: (state: AssistantModelsState) => states.push(state) };
}

describe('assistant models controller', () => {
  it('loads lazily, reuses the cache, and lets a forced refresh bypass it', async () => {
    let clock = 0;
    const fetcher = vi.fn(async () => ({ models: ['model-b', 'org/model-a'] }));
    const controller = createAssistantModelsController(fetcher, { now: () => clock });
    expect(fetcher).not.toHaveBeenCalled();
    expect(controller.getState().status).toBe('idle');

    await controller.load(draft());
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(controller.getState()).toMatchObject({ status: 'ready', models: ['model-b', 'org/model-a'] });

    clock += ASSISTANT_MODELS_CACHE_MS - 1;
    fetcher.mockResolvedValueOnce({ models: ['model-c'] });
    await controller.load(draft());
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(controller.getState().models).toEqual(['model-b', 'org/model-a']);

    await controller.load(draft(), { force: true });
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(controller.getState().models).toEqual(['model-c']);

    clock += ASSISTANT_MODELS_CACHE_MS + 1;
    await controller.load(draft());
    expect(fetcher).toHaveBeenCalledTimes(3);
  });

  it('merges concurrent loads for the same connection into one request', async () => {
    const pending = deferred<{ models: string[] }>();
    const fetcher = vi.fn(() => pending.promise);
    const controller = createAssistantModelsController(fetcher);

    const first = controller.load(draft());
    const second = controller.load(draft());
    expect(fetcher).toHaveBeenCalledTimes(1);
    pending.resolve({ models: ['model-a'] });
    await Promise.all([first, second]);
    expect(controller.getState().models).toEqual(['model-a']);
  });

  it('drops a late success from a superseded request', async () => {
    const slow = deferred<{ models: string[] }>();
    const fast = deferred<{ models: string[] }>();
    const fetcher = vi
      .fn()
      .mockImplementationOnce(() => slow.promise)
      .mockImplementationOnce(() => fast.promise);
    const controller = createAssistantModelsController(fetcher);

    const stale = controller.load(draft());
    const fresh = controller.load(draft({ apiUrl: 'https://other.example/v1' }));
    fast.resolve({ models: ['model-new'] });
    await fresh;
    slow.resolve({ models: ['model-old'] });
    await stale;

    expect(controller.getState().models).toEqual(['model-new']);
    expect(controller.getState().status).toBe('ready');
  });

  it('invalidate cancels in flight work, clears the cache, and ignores late errors', async () => {
    const pending = deferred<{ models: string[] }>();
    const fetcher = vi.fn(() => pending.promise);
    const controller = createAssistantModelsController(fetcher);
    const tracker = tracked();
    controller.subscribe(tracker.record);

    const load = controller.load(draft());
    controller.invalidate();
    expect(controller.getState().status).toBe('idle');
    pending.reject(new ApiError('boom', 502, { error_code: 'assistant_models_upstream_error' }));
    await load;
    expect(controller.getState().status).toBe('idle');
    expect(tracker.states.at(-1)?.status).toBe('idle');
  });

  it('surfaces a stable error code and kind for the UI to translate', async () => {
    const controller = createAssistantModelsController(async () => {
      throw new ApiError('upstream said no', 502, { error_code: 'assistant_models_unauthorized' });
    });
    await controller.load({ kind: 'saved' });
    const state = controller.getState();
    expect(state.status).toBe('error');
    expect(state.errorCode).toBe('assistant_models_unauthorized');
    expect(assistantModelsErrorKind(state.errorCode)).toBe('unauthorized');
    expect(assistantModelsErrorKind('assistant_models_not_configured')).toBe('not_configured');
    expect(assistantModelsErrorKind('something_else')).toBe('unknown');
  });

  it('sends an explicit empty key and URL for a cleared draft but an empty body for the saved connection', async () => {
    const fetcher = vi.fn(async (_body: AssistantModelsRequest) => ({ models: [] }));
    const controller = createAssistantModelsController(fetcher);

    await controller.load({ kind: 'draft', apiUrl: '', apiKey: '' });
    await controller.load({ kind: 'saved' });
    await controller.load(draft({ apiKey: null }));

    const bodies = fetcher.mock.calls.map((call) => call[0]);
    expect(bodies[0]).toEqual({ api_url: '', api_key: '' });
    expect(bodies[1]).toEqual({});
    expect(bodies[2]).toEqual({ api_url: 'https://relay.example/v1', api_key: null });
  });

  it('keeps the raw key out of the cache key and the published state', async () => {
    const fetcher = vi.fn(async (_body: AssistantModelsRequest) => ({ models: ['model-a'] }));
    const controller = createAssistantModelsController(fetcher);

    await controller.load(draft({ apiKey: 'sk-first-secret' }));
    // A different key for the same URL must not hit the previous entry: the
    // settings section invalidates on every key edit, then loads again.
    controller.invalidate();
    await controller.load(draft({ apiKey: 'sk-second-secret' }));

    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(JSON.stringify(controller.getState())).not.toContain('sk-first-secret');
    expect(JSON.stringify(controller.getState())).not.toContain('sk-second-secret');
    // The key travels only in the request body the caller asked for.
    expect(fetcher.mock.calls[1][0]).toEqual({
      api_url: 'https://relay.example/v1',
      api_key: 'sk-second-secret'
    });
  });

  it('normalizes duplicates, blanks, and non-string entries in one pass', () => {
    expect(normalizeAssistantModels([' b ', 'a', 'a', '', '   ', 7, null, 'b'])).toEqual(['b', 'a']);
    expect(normalizeAssistantModels(undefined)).toEqual([]);
  });

  it('stops publishing after dispose', async () => {
    const controller = createAssistantModelsController(async () => ({ models: ['model-a'] }));
    const listener = vi.fn();
    controller.subscribe(listener);
    controller.dispose();
    await controller.load(draft());
    expect(listener).not.toHaveBeenCalled();
    expect(controller.getState().status).toBe('idle');
  });
});
