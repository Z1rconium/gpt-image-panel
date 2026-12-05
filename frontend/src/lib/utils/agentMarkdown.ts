import { Marked } from 'marked';
import type { AgentSource } from '$lib/api/types/agent';

export function escapeHtml(value: string): string {
  return value.replace(/[&<>"']/g, (character) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[character] ?? character);
}

export function safeAgentUrl(value: string): string | null {
  if (value.length > 2048 || /[\u0000-\u0020\u007f]/.test(value)) return null;
  try {
    const url = new URL(value);
    return ['http:', 'https:'].includes(url.protocol) && !url.username && !url.password ? url.href : null;
  } catch {
    return null;
  }
}

// HTML tokens and images are always rendered as text. Only the compiler's
// fixed markup reaches {@html}; links use an explicit protocol allowlist.
const markdown = new Marked({
  gfm: true,
  breaks: true,
  async: false,
  renderer: {
    html({ text }) { return escapeHtml(text); },
    image({ text }) { return escapeHtml(text); },
    link({ href, tokens }) {
      const text = this.parser.parseInline(tokens);
      const url = safeAgentUrl(href);
      return url ? `<a href="${escapeHtml(url)}" target="_blank" rel="noopener noreferrer">${text}</a>` : text;
    }
  }
});

export function renderAgentMarkdown(text: string): string {
  try {
    return markdown.parse(text, { async: false });
  } catch {
    return `<p>${escapeHtml(text)}</p>`;
  }
}

export function withAgentCitations(text: string, blockId: string, sources: AgentSource[]): string {
  if (!sources.length || !sources.some((source) => source.text_block_id === blockId && source.end_index !== null && source.end_index >= 0)) {
    return text;
  }
  const points = Array.from(text);
  const citations = sources.map((source, index) => ({ source, number: index + 1 }))
    .filter(({ source }) => source.text_block_id === blockId && source.end_index !== null && source.end_index >= 0 && source.end_index <= points.length && safeAgentUrl(source.url))
    .sort((a, b) => (b.source.end_index ?? 0) - (a.source.end_index ?? 0));
  for (const { source, number } of citations) {
    // Positions are upstream Unicode code points, not JavaScript UTF-16 units.
    const url = source.url.replace(/\(/g, '%28').replace(/\)/g, '%29');
    points.splice(source.end_index ?? 0, 0, ` [${number}](${url})`);
  }
  return points.join('');
}

const STREAM_SPLIT_MIN_CHARS = 240;
const STREAM_TAIL_MIN_CHARS = 120;
const OPEN_FENCE_RE = /^ {0,3}(`{3,}|~{3,})(.*)$/;
const CLOSE_FENCE_RE = /^ {0,3}(`{3,}|~{3,})[ \t]*$/;
const SAFE_BLOCK_START_RE = /^(?:#{1,6}[ \t]|`{3,}|~{3,}|[^\s>*+\-0-9|`~#<\[])/;
const BLANK_LINE_RE = /^[ \t]*$/;

/**
 * Splits a growing streaming Markdown string at safe top-level block boundaries
 * outside fenced code blocks so already-settled paragraphs can be cached while
 * only the active tail re-parses.
 */
export function splitStreamingMarkdown(text: string): { settled: string[]; tail: string } {
  if (text.length < STREAM_SPLIT_MIN_CHARS) return { settled: [], tail: text };

  const settled: string[] = [];
  let fence: { char: '`' | '~'; len: number } | null = null;
  let chunkStart = 0;
  let prevBlank = false;
  let pos = 0;

  while (pos <= text.length) {
    const nl = text.indexOf('\n', pos);
    const lineEnd = nl === -1 ? text.length : nl;
    const rawLine = text.slice(pos, lineEnd);
    const line = rawLine.endsWith('\r') ? rawLine.slice(0, -1) : rawLine;

    if (fence === null) {
      if (prevBlank && text.length - pos >= STREAM_TAIL_MIN_CHARS && SAFE_BLOCK_START_RE.test(line)) {
        settled.push(text.slice(chunkStart, pos));
        chunkStart = pos;
      }
      const open = OPEN_FENCE_RE.exec(line);
      if (open && (open[1][0] === '~' || !open[2].includes('`'))) {
        fence = { char: open[1][0] as '`' | '~', len: open[1].length };
      }
    } else {
      const close = CLOSE_FENCE_RE.exec(line);
      if (close && close[1][0] === fence.char && close[1].length >= fence.len) {
        fence = null;
      }
    }

    prevBlank = BLANK_LINE_RE.test(line);
    if (nl === -1) break;
    pos = nl + 1;
  }

  return { settled, tail: text.slice(chunkStart) };
}
