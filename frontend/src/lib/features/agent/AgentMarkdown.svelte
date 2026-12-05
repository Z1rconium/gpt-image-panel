<script lang="ts">
  import { renderAgentMarkdown, splitStreamingMarkdown } from '$lib/utils/agentMarkdown';

  const MAX_CACHED_BLOCKS = 128;
  let { text, streaming = false }: { text: string; streaming?: boolean } = $props();
  const blockCache = new Map<string, string>();

  const parts = $derived.by(() => {
    if (!streaming) {
      if (blockCache.size > 0) blockCache.clear();
      return { settled: [] as string[], tail: renderAgentMarkdown(text) };
    }
    const { settled, tail } = splitStreamingMarkdown(text);
    const settledHtml = settled.map((block) => {
      let rendered = blockCache.get(block);
      if (rendered === undefined) {
        rendered = renderAgentMarkdown(block);
        if (blockCache.size >= MAX_CACHED_BLOCKS) {
          const oldest = blockCache.keys().next().value;
          if (oldest !== undefined) blockCache.delete(oldest);
        }
        blockCache.set(block, rendered);
      }
      return rendered;
    });
    return { settled: settledHtml, tail: renderAgentMarkdown(tail) };
  });
</script>

<div class="agent-markdown break-words text-sm leading-6 text-stone-900 dark:text-zinc-100" data-testid="agent-markdown">{#each parts.settled as blockHtml, index (index)}{@html blockHtml}{/each}{@html parts.tail}</div>

<style>
  .agent-markdown :global(p + p), .agent-markdown :global(ul), .agent-markdown :global(ol), .agent-markdown :global(pre), .agent-markdown :global(blockquote), .agent-markdown :global(table) { margin-block: 0.75rem; }
  .agent-markdown :global(h1), .agent-markdown :global(h2), .agent-markdown :global(h3), .agent-markdown :global(h4) { margin-block: 0.75rem 0.25rem; font-weight: 600; font-size: 1.05em; }
  .agent-markdown :global(ul) { padding-left: 1.5rem; list-style: disc; }
  .agent-markdown :global(ol) { padding-left: 1.5rem; list-style: decimal; }
  .agent-markdown :global(a) { color: var(--agent-link, #0891b2); text-decoration: underline; text-underline-offset: 3px; }
  .agent-markdown :global(a:focus-visible) { outline: 2px solid currentColor; outline-offset: 3px; }
  .agent-markdown :global(pre) { max-width: 100%; overflow-x: auto; border: 1px solid #64748b55; border-radius: 0.375rem; padding: 0.75rem; }
  .agent-markdown :global(code) { font-family: ui-monospace, monospace; font-size: 0.9em; white-space: pre-wrap; }
  .agent-markdown :global(pre code) { white-space: pre; }
  .agent-markdown :global(blockquote) { border-left: 2px solid #64748b88; padding-left: 0.75rem; }
  .agent-markdown :global(table) { display: block; max-width: 100%; overflow-x: auto; border-collapse: collapse; }
  .agent-markdown :global(th), .agent-markdown :global(td) { border: 1px solid #64748b55; padding: 0.35rem 0.65rem; text-align: left; }
</style>
