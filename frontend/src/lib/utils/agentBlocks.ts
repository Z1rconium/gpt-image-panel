import type {
  AgentBatchParamsBlock,
  AgentBlock,
  AgentErrorBlock,
  AgentImageTaskBlock,
  AgentStreamEvent,
  AgentStreamEventName,
  AgentSearchBlock,
  AgentSourcesBlock,
  AgentTextBlock
} from '$lib/api/types/agent';
import { AGENT_STREAM_LIMITS, AgentStreamLimitError } from './agentLimits';

const TERMINAL_EVENTS: ReadonlySet<AgentStreamEventName> = new Set(['turn.completed', 'turn.failed', 'turn.cancelled']);

export function isTerminalAgentEvent(name: AgentStreamEventName): boolean {
  return TERMINAL_EVENTS.has(name);
}

function checkedBlocks(blocks: AgentBlock[]): AgentBlock[] {
  if (blocks.length > AGENT_STREAM_LIMITS.blocks) {
    throw new AgentStreamLimitError(`Agent message exceeds ${AGENT_STREAM_LIMITS.blocks} blocks`);
  }
  let textChars = 0;
  for (const block of blocks) {
    if (!block || typeof block !== 'object' || typeof block.id !== 'string' || !block.id) {
      throw new Error('Invalid Agent block');
    }
    if (block.type === 'text') {
      if (typeof block.text !== 'string') throw new Error('Invalid Agent text block');
      textChars += block.text.length;
      if (textChars > AGENT_STREAM_LIMITS.textChars) {
        throw new AgentStreamLimitError(`Agent message exceeds ${AGENT_STREAM_LIMITS.textChars} text characters`);
      }
    }
  }
  return blocks;
}

export function upsertAgentBlock(blocks: AgentBlock[], block: AgentBlock): AgentBlock[] {
  const index = blocks.findIndex((existing) => existing?.id === block?.id);
  if (index === -1 && blocks.length >= AGENT_STREAM_LIMITS.blocks) {
    throw new AgentStreamLimitError(`Agent message exceeds ${AGENT_STREAM_LIMITS.blocks} blocks`);
  }
  const next = blocks.slice();
  if (index === -1) next.push(block);
  else next[index] = block;
  return checkedBlocks(next);
}

/**
 * Fold one stream event into a message's blocks. Applying the same events in
 * order always yields what the server stored, so a replay from the start
 * rebuilds the message exactly.
 */
export function applyAgentEvent(blocks: AgentBlock[], event: AgentStreamEvent): AgentBlock[] {
  if (event.event === 'block.upsert') {
    return upsertAgentBlock(blocks, event.data.block);
  }
  if (event.event === 'block.text') {
    const { block_id: blockId, delta } = event.data;
    if (typeof blockId !== 'string' || !blockId || typeof delta !== 'string') {
      throw new Error('Invalid Agent text delta');
    }
    if (delta.length > AGENT_STREAM_LIMITS.textChars) {
      throw new AgentStreamLimitError(`Agent text delta exceeds ${AGENT_STREAM_LIMITS.textChars} characters`);
    }
    const index = blocks.findIndex((block) => block?.id === blockId && block.type === 'text');
    if (index === -1) {
      return upsertAgentBlock(blocks, { id: blockId, type: 'text', text: delta });
    }
    const target = blocks[index];
    if (target.type !== 'text' || typeof target.text !== 'string') return blocks;
    const next = blocks.slice();
    next[index] = { ...target, text: target.text + delta };
    return checkedBlocks(next);
  }
  return blocks;
}

export type AgentBlockGroup =
  | { kind: 'text'; key: string; block: AgentTextBlock }
  | { kind: 'batch'; key: string; block: AgentBatchParamsBlock }
  | { kind: 'images'; key: string; blocks: AgentImageTaskBlock[] }
  | { kind: 'error'; key: string; block: AgentErrorBlock }
  | { kind: 'search'; key: string; block: AgentSearchBlock }
  | { kind: 'sources'; key: string; block: AgentSourcesBlock };

/** Consecutive image tasks render as one grid; everything else stays one block per row. */
export function groupAgentBlocks(blocks: AgentBlock[]): AgentBlockGroup[] {
  const groups: AgentBlockGroup[] = [];
  for (const block of blocks) {
    if (block.type === 'asset_refs') continue;
    if (block.type === 'image_task') {
      const last = groups[groups.length - 1];
      if (last?.kind === 'images') {
        last.blocks.push(block);
      } else {
        groups.push({ kind: 'images', key: block.id, blocks: [block] });
      }
    } else if (block.type === 'text') {
      if (block.text.trim()) groups.push({ kind: 'text', key: block.id, block });
    } else if (block.type === 'batch_params') {
      groups.push({ kind: 'batch', key: block.id, block });
    } else if (block.type === 'search') {
      groups.push({ kind: 'search', key: block.id, block });
    } else if (block.type === 'sources') {
      groups.push({ kind: 'sources', key: block.id, block });
    } else {
      groups.push({ kind: 'error', key: block.id, block });
    }
  }
  return groups;
}
