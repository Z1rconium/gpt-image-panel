import { Marked } from 'marked';
import sanitizeHtml from 'sanitize-html';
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

export const AGENT_MARKDOWN_INPUT_LIMIT = 1_000_000;

function clipAgentMarkdownInput(text: string): string {
  if (text.length <= AGENT_MARKDOWN_INPUT_LIMIT) return text;
  return `${text.slice(0, AGENT_MARKDOWN_INPUT_LIMIT)}\n\n[Output truncated]`;
}

// Marked normally escapes text, but tokens marked as `escaped` bypass that
// step. Preserve character references without ever trusting that flag.
function escapeMarkdownText(value: string): string {
  return escapeHtml(value).replace(/&amp;((?:[A-Za-z][A-Za-z0-9]+|#[0-9]+|#[xX][0-9A-Fa-f]+);)/g, '&$1');
}

// HTML tokens and images are rendered as text. The final sanitize pass is the
// primary boundary before {@html}; renderer overrides are defense in depth.
const markdown = new Marked({
  gfm: true,
  breaks: true,
  async: false,
  renderer: {
    html({ text }) { return escapeHtml(text); },
    image({ text }) { return escapeHtml(text); },
    text(token) {
      if ('tokens' in token && token.tokens) return this.parser.parseInline(token.tokens);
      return escapeMarkdownText(token.text);
    },
    link({ href, tokens }) {
      const text = this.parser.parseInline(tokens);
      const url = safeAgentUrl(href);
      return url ? `<a href="${escapeHtml(url)}" target="_blank" rel="noopener noreferrer">${text}</a>` : text;
    }
  }
});

const AGENT_SANITIZE_OPTIONS: sanitizeHtml.IOptions = {
  allowedTags: [
    'p', 'br', 'hr', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
    'ul', 'ol', 'li', 'strong', 'em', 'del', 'blockquote', 'pre', 'code',
    'table', 'thead', 'tbody', 'tr', 'th', 'td', 'a', 'span', 'input'
  ],
  allowedAttributes: {
    a: ['href', 'target', 'rel'],
    code: ['class'],
    input: ['type', 'checked', 'disabled'],
    ol: ['start'],
    th: [{ name: 'align', values: ['left', 'right', 'center'] }],
    td: [{ name: 'align', values: ['left', 'right', 'center'] }]
  },
  allowedClasses: { code: [/^language-[A-Za-z0-9_-]+$/] },
  allowedSchemes: ['http', 'https'],
  allowProtocolRelative: false,
  disallowedTagsMode: 'recursiveEscape',
  nestingLimit: 128,
  parseStyleAttributes: false,
  transformTags: {
    a: (_name, attribs): sanitizeHtml.Tag => {
      const href = safeAgentUrl(attribs.href || '');
      if (!href) return { tagName: 'span', attribs: {} };
      return { tagName: 'a', attribs: { href, target: '_blank', rel: 'noopener noreferrer' } };
    },
    input: (_name, attribs) => ({
      tagName: 'input',
      attribs: {
        type: 'checkbox',
        disabled: 'disabled',
        ...('checked' in attribs ? { checked: 'checked' } : {})
      }
    })
  }
};

export function renderAgentMarkdown(text: string): string {
  const bounded = clipAgentMarkdownInput(text);
  try {
    const rendered = markdown.parse(bounded, { async: false });
    return sanitizeHtml(rendered, AGENT_SANITIZE_OPTIONS);
  } catch {
    return `<p>${escapeHtml(bounded)}</p>`;
  }
}

export function withAgentCitations(text: string, blockId: string, sources: AgentSource[]): string {
  if (!sources.length || !sources.some((source) => source.text_block_id === blockId && source.end_index !== null && source.end_index >= 0)) {
    return text;
  }
  const points = Array.from(text);
  const citations: { source: AgentSource; number: number; url: string }[] = [];
  sources.forEach((source, index) => {
    const url = safeAgentUrl(source.url);
    if (source.text_block_id === blockId && source.end_index !== null && source.end_index >= 0 && source.end_index <= points.length && url) {
      citations.push({ source, number: index + 1, url });
    }
  });
  citations.sort((a, b) => (b.source.end_index ?? 0) - (a.source.end_index ?? 0));
  for (const { source, number, url: normalizedUrl } of citations) {
    // Positions are upstream Unicode code points, not JavaScript UTF-16 units.
    // Insert only the normalized URL that passed validation, never the original string.
    const url = normalizedUrl.replace(/\(/g, '%28').replace(/\)/g, '%29');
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
