/** Resource limits for untrusted Agent stream payloads and reduced message state. */
export const AGENT_STREAM_LIMITS = {
  pendingEvents: 512,
  blocks: 1_000,
  textChars: 1_000_000,
  stringChars: 32_768,
  idChars: 512,
  arrayItems: 500
} as const;

export class AgentStreamLimitError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'AgentStreamLimitError';
  }
}
