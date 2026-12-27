import { describe, expect, it } from 'vitest';
import { AGENT_MARKDOWN_INPUT_LIMIT, renderAgentMarkdown, safeAgentUrl, splitStreamingMarkdown, withAgentCitations } from '$lib/utils/agentMarkdown';

describe('Agent Markdown', () => {
  it('renders lists, tables, code and links, including an unfinished fence', () => {
    const html = renderAgentMarkdown('# Heading\n\n- first\n- second\n\n| A | B |\n|---|---|\n| 1 | 2 |\n\n[Source](https://example.com)\n\n```ts\nconst value = "<script>";');
    expect(html).toContain('<h1>Heading</h1>');
    expect(html).toContain('<ul>');
    expect(html).toContain('<table>');
    expect(html).toContain('<pre><code');
    expect(html).toContain('&lt;script&gt;');
    expect(html).toContain('rel="noopener noreferrer"');
  });

  it.each(['javascript:alert(1)', 'data:text/html,hello', 'vbscript:hello', 'javascript&#58;alert(1)', 'java\nscript:alert(1)', 'https://user:secret@example.com'])('refuses dangerous or credential-bearing links: %s', (url) => {
    expect(safeAgentUrl(url)).toBeNull();
    expect(renderAgentMarkdown(`[click](${url})`)).not.toContain('<a ');
  });

  it('escapes raw HTML and never loads Markdown images', () => {
    const html = renderAgentMarkdown('<img src=x onerror=alert(1)>\n\n<script>alert(1)</script>\n\n![image](https://tracker.example.com/pixel)');
    expect(html).not.toMatch(/<(?:img|script|iframe)\b/);
    expect(html).toContain('&lt;img');
    expect(html).toContain('&lt;script');
    expect(html).not.toContain('tracker.example.com');
  });

  it('neutralizes Marked parser-differential HTML before the {@html} sink', () => {
    const html = renderAgentMarkdown('x <code><img/src="x"/onerror="window.__xss=1">');
    expect(html).not.toMatch(/<img\b/i);
    expect(html).toContain('&lt;img/src=');
  });

  it('preserves character references and renders only disabled task checkboxes', () => {
    const html = renderAgentMarkdown('AT&T and &amp; and &#60;tag&#62;\n\n- [x] done\n- [ ] todo');
    expect(html).toContain('AT&amp;T and &amp; and &lt;tag&gt;');
    expect(html.match(/<input\b/g)).toHaveLength(2);
    expect(html).not.toMatch(/<input(?![^>]*disabled)[^>]*>/);
    expect(html).not.toMatch(/<input(?![^>]*type="checkbox")[^>]*>/);
  });

  it('bounds pathological Markdown input', () => {
    const html = renderAgentMarkdown('a'.repeat(AGENT_MARKDOWN_INPUT_LIMIT + 100));
    expect(html.length).toBeLessThan(AGENT_MARKDOWN_INPUT_LIMIT + 1000);
    expect(html).toContain('[Output truncated]');
  });

  it('places typed citations at Unicode positions and excludes another text block', () => {
    const sources = [{ id: 'source-1', title: 'source', url: 'https://example.com', text_block_id: 't1', start_index: 1, end_index: 6, excerpt: 'facts' }];
    expect(withAgentCitations('🌲facts.', 't1', sources)).toBe('🌲facts [1](https://example.com/).');
    expect(withAgentCitations('🌲facts.', 'other', sources)).toBe('🌲facts.');
    expect(withAgentCitations('short', 't1', sources)).toBe('short');
  });

  it('renders a long streaming reply with an unfinished tail without truncation', () => {
    const text = '- A streamed paragraph with **emphasis**.\n'.repeat(2000) + '\n```js\nconst unfinished = "<script>";';
    const html = renderAgentMarkdown(text);
    expect(html.match(/<li>/g)).toHaveLength(2000);
    expect(html).toContain('unfinished');
    expect(html).not.toContain('<script>');
  });

  it('splits streaming markdown at safe top-level boundaries while keeping fences and loose lists intact', () => {
    const first = 'First paragraph '.repeat(12).trim();
    const second = 'Second paragraph '.repeat(12).trim();
    const multiPara = `${first}\n\n${second}`;
    const paraSplit = splitStreamingMarkdown(multiPara);
    expect(paraSplit.settled).toEqual([`${first}\n\n`]);
    expect(paraSplit.tail).toBe(second);

    const openFence = `${'Intro paragraph '.repeat(10).trim()}\n\n\`\`\`ts\nconst a = 1;\n\n${'const b = 2;\n'.repeat(20)}`;
    const openFenceSplit = splitStreamingMarkdown(openFence);
    expect(openFenceSplit.settled).toHaveLength(1);
    expect(openFenceSplit.tail.startsWith('```ts\n')).toBe(true);

    const closedFence = `${'```ts\nconst a = 1;\n\nconst b = 2;\n```\n\n'}${'After fence paragraph '.repeat(10).trim()}`;
    const closedFenceSplit = splitStreamingMarkdown(closedFence);
    expect(closedFenceSplit.settled).toEqual(['```ts\nconst a = 1;\n\nconst b = 2;\n```\n\n']);

    const looseList = `- item one ${'word '.repeat(25)}\n\n- item two ${'word '.repeat(25)}\n\nAfter list ${'tail '.repeat(30).trim()}`;
    const listSplit = splitStreamingMarkdown(looseList);
    expect(listSplit.settled).toHaveLength(1);
    expect(listSplit.settled[0]).toContain('- item one');
    expect(listSplit.settled[0]).toContain('- item two');
    expect(listSplit.tail.startsWith('After list')).toBe(true);
  });
});
