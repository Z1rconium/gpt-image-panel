import { ApiError } from '$lib/api/client';
import { listAssistantModels } from '$lib/api/settings';
import type { AssistantModelsRequest, AssistantModelsResponse } from '$lib/api/types/assistant';

/** A successful list stays reusable in memory for this long. */
export const ASSISTANT_MODELS_CACHE_MS = 60_000;

export type AssistantModelsStatus = 'idle' | 'loading' | 'ready' | 'error';

export type AssistantModelsState = {
  status: AssistantModelsStatus;
  models: string[];
  errorCode: string | null;
  errorMessage: string | null;
};

export const initialAssistantModelsState: AssistantModelsState = {
  status: 'idle',
  models: [],
  errorCode: null,
  errorMessage: null
};

/**
 * Which connection a list query uses.
 *
 * `saved` sends an empty body so the backend resolves the stored AI Assistant
 * connection. `draft` always sends both fields: the settings drawer must query
 * exactly what the user sees, including a value they just cleared.
 */
export type AssistantModelsConnection =
  | { kind: 'saved' }
  | { kind: 'draft'; apiUrl: string; apiKey: string | null };

export type AssistantModelsFetcher = (
  body: AssistantModelsRequest,
  signal: AbortSignal
) => Promise<AssistantModelsResponse>;

export type AssistantModelsControllerOptions = {
  now?: () => number;
  ttlMs?: number;
};

export type AssistantModelsController = {
  getState: () => AssistantModelsState;
  subscribe: (listener: (state: AssistantModelsState) => void) => () => void;
  load: (connection: AssistantModelsConnection, options?: { force?: boolean }) => Promise<void>;
  invalidate: () => void;
  dispose: () => void;
};

/** Error kind derived from the stable backend code, safe to translate. */
export const ASSISTANT_MODELS_ERROR_KINDS = [
  'not_configured',
  'disabled',
  'key_required',
  'invalid_target',
  'unauthorized',
  'unsupported',
  'rate_limited',
  'upstream_error',
  'timeout',
  'invalid_response',
  'response_too_large',
  'unknown'
] as const;

export type AssistantModelsErrorKind = (typeof ASSISTANT_MODELS_ERROR_KINDS)[number];

function defaultFetcher(body: AssistantModelsRequest, signal: AbortSignal): Promise<AssistantModelsResponse> {
  return listAssistantModels(body, signal);
}

export function isAssistantModelsAbort(error: unknown): boolean {
  if (typeof DOMException !== 'undefined' && error instanceof DOMException && error.name === 'AbortError') {
    return true;
  }
  return error instanceof Error && error.name === 'AbortError';
}

/** Map a backend error_code onto a translatable kind. */
export function assistantModelsErrorKind(code: string | null | undefined): AssistantModelsErrorKind {
  if (!code) return 'unknown';
  const short = code.startsWith('assistant_models_') ? code.slice('assistant_models_'.length) : code;
  return (ASSISTANT_MODELS_ERROR_KINDS as readonly string[]).includes(short)
    ? (short as AssistantModelsErrorKind)
    : 'unknown';
}

function errorCodeOf(error: unknown): string | null {
  if (error instanceof ApiError) {
    const body = error.body as { error_code?: unknown } | null;
    if (body && typeof body.error_code === 'string') return body.error_code;
  }
  return null;
}

function errorMessageOf(error: unknown): string | null {
  return error instanceof Error && error.message ? error.message : null;
}

/** Trim, drop blanks and duplicates while keeping the backend order. */
export function normalizeAssistantModels(models: unknown): string[] {
  if (!Array.isArray(models)) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const value of models) {
    if (typeof value !== 'string') continue;
    const id = value.trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  return out;
}

/** A secret-free identity for one connection, used only for the in-memory cache. */
function connectionKey(connection: AssistantModelsConnection): string {
  if (connection.kind === 'saved') return 'saved';
  const keyPresence = connection.apiKey === null ? 'inherit' : connection.apiKey.trim() ? 'provided' : 'empty';
  return `draft\u0000${connection.apiUrl.trim()}\u0000${keyPresence}`;
}

function buildRequest(connection: AssistantModelsConnection): AssistantModelsRequest {
  if (connection.kind === 'saved') return {};
  return {
    api_url: connection.apiUrl.trim(),
    api_key: connection.apiKey === null ? null : connection.apiKey.trim()
  };
}

/**
 * Shared state for the assistant model dropdowns.
 *
 * - loads lazily: callers load on first open.
 * - merges concurrent loads for the same connection into one request.
 * - keeps a success for `ttlMs` in memory only; a forced load skips the cache.
 * - every load, invalidation, or dispose bumps a sequence number, so a late
 *   success or error from a superseded request is dropped.
 *
 * Raw API keys never become cache keys and never leave this module: the cache
 * key only records the URL and whether a key was inherited or provided.
 */
export function createAssistantModelsController(
  fetcher: AssistantModelsFetcher = defaultFetcher,
  options: AssistantModelsControllerOptions = {}
): AssistantModelsController {
  const now = options.now ?? (() => Date.now());
  const ttlMs = options.ttlMs ?? ASSISTANT_MODELS_CACHE_MS;
  const listeners = new Set<(state: AssistantModelsState) => void>();

  let state: AssistantModelsState = initialAssistantModelsState;
  let cache: { key: string; models: string[]; at: number } | null = null;
  let inflight: { key: string; seq: number; promise: Promise<void> } | null = null;
  let abort: AbortController | null = null;
  let seq = 0;
  let disposed = false;

  function setState(next: AssistantModelsState) {
    state = next;
    for (const listener of listeners) listener(state);
  }

  function abortInflight() {
    if (abort) {
      abort.abort();
      abort = null;
    }
    inflight = null;
  }

  async function load(connection: AssistantModelsConnection, loadOptions: { force?: boolean } = {}): Promise<void> {
    if (disposed) return;
    const key = connectionKey(connection);
    if (inflight && inflight.key === key) return inflight.promise;
    if (!loadOptions.force && cache && cache.key === key && now() - cache.at < ttlMs) {
      setState({ status: 'ready', models: cache.models.slice(), errorCode: null, errorMessage: null });
      return;
    }

    abortInflight();
    cache = null;
    const mySeq = ++seq;
    const controller = new AbortController();
    abort = controller;
    setState({ status: 'loading', models: state.models, errorCode: null, errorMessage: null });

    const promise = (async () => {
      try {
        const response = await fetcher(buildRequest(connection), controller.signal);
        if (mySeq !== seq || disposed) return;
        const models = normalizeAssistantModels(response?.models);
        cache = { key, models, at: now() };
        setState({ status: 'ready', models, errorCode: null, errorMessage: null });
      } catch (error) {
        if (mySeq !== seq || disposed || isAssistantModelsAbort(error)) return;
        setState({
          status: 'error',
          models: [],
          errorCode: errorCodeOf(error),
          errorMessage: errorMessageOf(error)
        });
      } finally {
        if (inflight && inflight.seq === mySeq) inflight = null;
        if (abort === controller) abort = null;
      }
    })();
    inflight = { key, seq: mySeq, promise };
    return promise;
  }

  function invalidate() {
    seq += 1;
    abortInflight();
    cache = null;
    if (state.status !== 'idle' || state.models.length > 0 || state.errorCode) {
      setState(initialAssistantModelsState);
    }
  }

  function dispose() {
    if (disposed) return;
    disposed = true;
    seq += 1;
    abortInflight();
    cache = null;
    state = initialAssistantModelsState;
    listeners.clear();
  }

  return {
    getState: () => state,
    subscribe(listener) {
      if (disposed) return () => {};
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    load,
    invalidate,
    dispose
  };
}
