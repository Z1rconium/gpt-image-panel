import type {
  AgentBlock,
  AgentSource,
  AgentStreamEvent,
  AgentStreamEventName
} from './types/agent';
import { AGENT_STREAM_LIMITS } from '$lib/utils/agentLimits';

type UnknownRecord = Record<string, unknown>;

export class AgentStreamValidationError extends Error {
  constructor(path: string, expectation: string) {
    super(`Invalid Agent stream payload at ${path}: ${expectation}`);
    this.name = 'AgentStreamValidationError';
  }
}

function invalid(path: string, expectation: string): never {
  throw new AgentStreamValidationError(path, expectation);
}

function objectValue(value: unknown, path: string): UnknownRecord {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    invalid(path, 'expected an object');
  }
  return value as UnknownRecord;
}

function field(object: UnknownRecord, key: string, path: string): unknown {
  if (!Object.hasOwn(object, key)) invalid(`${path}.${key}`, 'expected an own property');
  return object[key];
}

function stringValue(
  value: unknown,
  path: string,
  maxLength: number = AGENT_STREAM_LIMITS.stringChars,
  allowEmpty: boolean = true
): string {
  if (typeof value !== 'string') invalid(path, 'expected a string');
  if (value.length > maxLength) invalid(path, `expected at most ${maxLength} characters`);
  if (!allowEmpty && value.length === 0) invalid(path, 'expected a non-empty string');
  return value;
}

function requiredString(
  object: UnknownRecord,
  key: string,
  path: string,
  maxLength: number = AGENT_STREAM_LIMITS.stringChars,
  allowEmpty: boolean = true
): string {
  return stringValue(field(object, key, path), `${path}.${key}`, maxLength, allowEmpty);
}

function identifier(value: unknown, path: string): string {
  return stringValue(value, path, AGENT_STREAM_LIMITS.idChars, false);
}

function requiredIdentifier(object: UnknownRecord, key: string, path: string): string {
  return identifier(field(object, key, path), `${path}.${key}`);
}

function nullableString(object: UnknownRecord, key: string, path: string): string | null {
  const value = field(object, key, path);
  return value === null ? null : stringValue(value, `${path}.${key}`);
}

function integerValue(value: unknown, path: string, minimum = 0): number {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < minimum) {
    invalid(path, `expected a safe integer >= ${minimum}`);
  }
  return value;
}

function requiredInteger(object: UnknownRecord, key: string, path: string, minimum = 0): number {
  return integerValue(field(object, key, path), `${path}.${key}`, minimum);
}

function optionalInteger(object: UnknownRecord, key: string, path: string): number | undefined {
  if (!Object.hasOwn(object, key) || object[key] === null || object[key] === undefined) return undefined;
  return integerValue(object[key], `${path}.${key}`);
}

function nullableInteger(object: UnknownRecord, key: string, path: string): number | null {
  const value = field(object, key, path);
  return value === null ? null : integerValue(value, `${path}.${key}`);
}

function optionalBoolean(object: UnknownRecord, key: string, path: string): boolean | undefined {
  if (!Object.hasOwn(object, key)) return undefined;
  if (typeof object[key] !== 'boolean') invalid(`${path}.${key}`, 'expected a boolean');
  return object[key];
}

function enumValue<T extends string>(
  object: UnknownRecord,
  key: string,
  path: string,
  allowed: readonly T[],
  allowEmpty = false
): T {
  const value = requiredString(object, key, path, 64, allowEmpty);
  if (!(allowed as readonly string[]).includes(value)) invalid(`${path}.${key}`, `expected one of ${allowed.join(', ')}`);
  return value as T;
}

function arrayValue(value: unknown, path: string): unknown[] {
  if (!Array.isArray(value)) invalid(path, 'expected an array');
  if (value.length > AGENT_STREAM_LIMITS.arrayItems) {
    invalid(path, `expected at most ${AGENT_STREAM_LIMITS.arrayItems} items`);
  }
  return value;
}

function requiredArray(object: UnknownRecord, key: string, path: string): unknown[] {
  return arrayValue(field(object, key, path), `${path}.${key}`);
}

function stringArray(value: unknown, path: string): string[] {
  return arrayValue(value, path).map((item, index) => stringValue(item, `${path}[${index}]`, AGENT_STREAM_LIMITS.idChars));
}

function parseSource(value: unknown, path: string): AgentSource {
  const object = objectValue(value, path);
  const start = nullableInteger(object, 'start_index', path);
  const end = nullableInteger(object, 'end_index', path);
  if (start !== null && end !== null && end < start) invalid(`${path}.end_index`, 'expected end_index >= start_index');
  return {
    id: requiredIdentifier(object, 'id', path),
    title: requiredString(object, 'title', path),
    url: requiredString(object, 'url', path),
    text_block_id: nullableString(object, 'text_block_id', path),
    start_index: start,
    end_index: end,
    excerpt: requiredString(object, 'excerpt', path, AGENT_STREAM_LIMITS.textChars)
  };
}

function parseBlock(value: unknown, path: string): AgentBlock {
  const object = objectValue(value, path);
  const type = requiredString(object, 'type', path, 64, false);
  const id = requiredIdentifier(object, 'id', path);

  if (type === 'text') {
    return { id, type, text: requiredString(object, 'text', path, AGENT_STREAM_LIMITS.textChars) };
  }
  if (type === 'error') {
    return { id, type, message: requiredString(object, 'message', path) };
  }
  if (type === 'batch_params') {
    const items = requiredArray(object, 'items', path).map((item, index) => {
      const itemPath = `${path}.items[${index}]`;
      const entry = objectValue(item, itemPath);
      return {
        id: requiredIdentifier(entry, 'id', itemPath),
        prompt: requiredString(entry, 'prompt', itemPath)
      };
    });
    return {
      id,
      type,
      call_id: requiredIdentifier(object, 'call_id', path),
      status: enumValue(object, 'status', path, ['streaming', 'ready', 'invalid'] as const),
      items
    };
  }
  if (type === 'image_task') {
    const pathRoundNo = optionalInteger(object, 'path_round_no', path);
    const deleted = optionalBoolean(object, 'deleted', path);
    return {
      id,
      type,
      call_id: requiredIdentifier(object, 'call_id', path),
      item_id: requiredIdentifier(object, 'item_id', path),
      ref_label: requiredIdentifier(object, 'ref_label', path),
      round_no: requiredInteger(object, 'round_no', path),
      ...(pathRoundNo === undefined ? {} : { path_round_no: pathRoundNo }),
      image_index: requiredInteger(object, 'image_index', path),
      job_id: nullableString(object, 'job_id', path),
      prompt: requiredString(object, 'prompt', path),
      mode: enumValue(object, 'mode', path, ['generate', 'edit'] as const),
      source_refs: stringArray(field(object, 'source_refs', path), `${path}.source_refs`),
      status: enumValue(object, 'status', path, ['pending', 'succeeded', 'failed', 'cancelled'] as const),
      stage: requiredString(object, 'stage', path),
      error: nullableString(object, 'error', path),
      image_id: nullableString(object, 'image_id', path),
      filename: nullableString(object, 'filename', path),
      ...(deleted === undefined ? {} : { deleted })
    };
  }
  if (type === 'search') {
    return {
      id,
      type,
      call_id: requiredIdentifier(object, 'call_id', path),
      status: requiredString(object, 'status', path, 64),
      action: requiredString(object, 'action', path, 64),
      queries: stringArray(field(object, 'queries', path), `${path}.queries`),
      url: requiredString(object, 'url', path)
    };
  }
  if (type === 'sources') {
    return {
      id,
      type,
      sources: requiredArray(object, 'sources', path).map((source, index) => parseSource(source, `${path}.sources[${index}]`))
    };
  }
  if (type === 'asset_refs') {
    const explicitRefs = Object.hasOwn(object, 'explicit_refs')
      ? stringArray(field(object, 'explicit_refs', path), `${path}.explicit_refs`)
      : undefined;
    return {
      id,
      type,
      alias: requiredString(object, 'alias', path, AGENT_STREAM_LIMITS.idChars),
      collection_id: nullableString(object, 'collection_id', path),
      refs: stringArray(field(object, 'refs', path), `${path}.refs`),
      ...(explicitRefs === undefined ? {} : { explicit_refs: explicitRefs })
    };
  }
  return invalid(`${path}.type`, `unsupported block type ${JSON.stringify(type)}`);
}

/** Validate and reconstruct one Agent event at the EventSource trust boundary. */
export function parseAgentStreamEvent(eventName: string, value: unknown, lastEventId: number): AgentStreamEvent {
  if (!Number.isSafeInteger(lastEventId) || lastEventId <= 0) {
    invalid('id', 'expected a positive safe integer');
  }
  const data = objectValue(value, 'data');
  const name = eventName as AgentStreamEventName;

  switch (name) {
    case 'turn.started':
      return {
        event: name,
        data: {
          turn_id: requiredIdentifier(data, 'turn_id', 'data'),
          round_no: requiredInteger(data, 'round_no', 'data'),
          model: requiredString(data, 'model', 'data', AGENT_STREAM_LIMITS.idChars, false)
        }
      };
    case 'block.upsert':
      return { event: name, data: { block: parseBlock(field(data, 'block', 'data'), 'data.block') } };
    case 'block.text':
      return {
        event: name,
        data: {
          block_id: requiredIdentifier(data, 'block_id', 'data'),
          delta: requiredString(data, 'delta', 'data', AGENT_STREAM_LIMITS.textChars)
        }
      };
    case 'turn.completed':
      return { event: name, data: { rounds_used: requiredInteger(data, 'rounds_used', 'data') } };
    case 'turn.failed':
      return { event: name, data: { message: requiredString(data, 'message', 'data') } };
    case 'turn.cancelled':
      return { event: name, data: {} };
    default:
      return invalid('event', `unsupported event name ${JSON.stringify(eventName)}`);
  }
}
