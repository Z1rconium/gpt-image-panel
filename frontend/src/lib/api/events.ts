export type JsonEvent<T> = {
  event: string;
  data: T;
  /** SSE frame id; 0 when the server did not send one. */
  lastEventId: number;
};

export type EventHandlers<T> = {
  onEvent: (event: JsonEvent<T>) => void;
  /** Optional trust-boundary validator. It must return the validated value or throw. */
  validate?: (eventName: string, data: unknown, lastEventId: number) => T;
  onError?: (error?: unknown) => void;
  onNetworkError?: (event: Event) => void;
};

export class JsonEventSourceParseError extends Error {
  readonly eventName: string;
  readonly originalError: unknown;

  constructor(eventName: string, originalError: unknown) {
    super(`Invalid JSON in ${eventName} event`);
    this.name = 'JsonEventSourceParseError';
    this.eventName = eventName;
    this.originalError = originalError;
  }
}

export class JsonEventSourceValidationError extends Error {
  readonly eventName: string;
  readonly originalError: unknown;

  constructor(eventName: string, originalError: unknown) {
    super(`Invalid payload in ${eventName} event`);
    this.name = 'JsonEventSourceValidationError';
    this.eventName = eventName;
    this.originalError = originalError;
  }
}

export class JsonEventSourceClosedError extends Error {
  readonly event: Event;

  constructor(event: Event) {
    super('EventSource connection closed');
    this.name = 'JsonEventSourceClosedError';
    this.event = event;
  }
}

export function openJsonEventSource<T>(url: string, handlers: EventHandlers<T>, eventNames = ['job', 'jobs']): EventSource {
  const source = new EventSource(url);

  function handleJsonEvent(eventName: string, event: Event) {
    let parsed: unknown;
    try {
      parsed = JSON.parse((event as MessageEvent).data) as unknown;
    } catch (error) {
      source.close();
      handlers.onError?.(new JsonEventSourceParseError(eventName, error));
      return;
    }
    const rawFrameId = Number((event as MessageEvent).lastEventId);
    const frameId = Number.isFinite(rawFrameId) ? rawFrameId : 0;
    let data: T;
    if (handlers.validate) {
      try {
        data = handlers.validate(eventName, parsed, frameId);
      } catch (error) {
        source.close();
        handlers.onError?.(new JsonEventSourceValidationError(eventName, error));
        return;
      }
    } else {
      data = parsed as T;
    }
    handlers.onEvent({ event: eventName, data, lastEventId: frameId });
  }

  for (const eventName of eventNames) {
    source.addEventListener(eventName, (event) => handleJsonEvent(eventName, event));
  }

  source.onerror = (event) => {
    if (source.readyState === EventSource.CONNECTING) {
      handlers.onNetworkError?.(event);
      return;
    }
    handlers.onError?.(new JsonEventSourceClosedError(event));
  };

  return source;
}
