<script lang="ts">
  import { promptForm } from '$lib/features/workspace/formState.svelte';
  import { language, t } from '$lib/i18n';
  import { assistantStore } from '$lib/stores/assistant';
  import type { AssistantPromptCheckResponse, AssistantPromptVariant, AssistantRecommendParamsResponse } from '$lib/api/types/assistant';
  import { requestPromptOptimize } from '$lib/utils/promptOptimizer';
  import { normalizeSubmissionQuantity } from '$lib/utils/promptForm';

  type ResultMode = 'rewrite' | 'quickOptimize' | 'check' | 'variants' | 'params';

  interface Props {
    enabled?: boolean;
    optimizerEnabled?: boolean;
    loading?: boolean;
    onApplyPrompt?: (prompt: string) => void | Promise<void>;
    onInsertPrompt?: (prompt: string) => void | Promise<void>;
    onSaveSnippet?: (prompt: string) => void | Promise<void>;
    onApplyParams?: (params: AssistantRecommendParamsResponse) => void | Promise<void>;
  }

  let {
    enabled = false,
    optimizerEnabled = false,
    loading = false,
    onApplyPrompt = () => {},
    onInsertPrompt = () => {},
    onSaveSnippet = () => {},
    onApplyParams = () => {}
  }: Props = $props();

  type ContextSnapshot = {
    prompt: string;
    instruction: string;
    apiPath: string;
    model: string;
    size: string;
    quality: string;
    outputFormat: string;
    quantity: number;
  };

  let instruction = $state('');
  let resultMode = $state<ResultMode | null>(null);
  let rewrittenPrompt = $state('');
  let checkResult = $state<AssistantPromptCheckResponse | null>(null);
  let variants = $state<AssistantPromptVariant[]>([]);
  let paramsResult = $state<AssistantRecommendParamsResponse | null>(null);
  let error = $state('');
  let quickOptimizing = $state(false);
  let resultSnapshot = $state<ContextSnapshot | null>(null);

  const unavailable = $derived(!enabled);
  const trimmedPrompt = $derived(unavailable ? '' : promptForm.prompt.trim());
  const trimmedInstruction = $derived(unavailable ? '' : instruction.trim());
  const effectivePrompt = $derived(trimmedPrompt || trimmedInstruction);
  const effectiveInstruction = $derived(trimmedPrompt ? trimmedInstruction : '');
  const panelBusy = $derived(loading || quickOptimizing);
  const actionDisabled = $derived(panelBusy || unavailable || !effectivePrompt);
  const quickOptimizeDisabled = $derived(panelBusy || unavailable || !trimmedPrompt);
  const quantity = $derived(normalizeSubmissionQuantity(promptForm.quantity));

  function currentSnapshot(): ContextSnapshot {
    return {
      prompt: effectivePrompt,
      instruction: effectiveInstruction,
      apiPath: promptForm.apiPath,
      model: promptForm.model,
      size: promptForm.size,
      quality: promptForm.quality,
      outputFormat: promptForm.outputFormat,
      quantity
    };
  }

  function sameSnapshot(left: ContextSnapshot, right: ContextSnapshot): boolean {
    return (
      left.prompt === right.prompt &&
      left.instruction === right.instruction &&
      left.apiPath === right.apiPath &&
      left.model === right.model &&
      left.size === right.size &&
      left.quality === right.quality &&
      left.outputFormat === right.outputFormat &&
      left.quantity === right.quantity
    );
  }

  // A stale result (computed against a different prompt/context) must not
  // linger once the inputs move on.
  $effect(() => {
    if (!resultSnapshot) return;
    if (!sameSnapshot(resultSnapshot, currentSnapshot())) clearResult();
  });

  function contextPayload() {
    return {
      prompt: effectivePrompt,
      instruction: effectiveInstruction || null,
      target_language: $language,
      api_path: promptForm.apiPath,
      model: promptForm.model,
      size: promptForm.size,
      quality: promptForm.quality
    };
  }

  function clearResult() {
    resultMode = null;
    rewrittenPrompt = '';
    checkResult = null;
    variants = [];
    paramsResult = null;
    resultSnapshot = null;
  }

  async function runRewrite() {
    if (actionDisabled) return;
    error = '';
    const snapshot = currentSnapshot();
    try {
      const response = await assistantStore.rewritePrompt(contextPayload());
      if (!sameSnapshot(snapshot, currentSnapshot())) return;
      resultMode = 'rewrite';
      rewrittenPrompt = response.rewritten_prompt;
      checkResult = null;
      variants = [];
      paramsResult = null;
      resultSnapshot = snapshot;
    } catch (caught) {
      showError(caught);
    }
  }

  async function runQuickOptimize() {
    const prompt = promptForm.prompt.trim();
    if (quickOptimizeDisabled || !prompt) return;
    error = '';
    quickOptimizing = true;
    const snapshot = currentSnapshot();
    try {
      const response = await requestPromptOptimize({
        prompt,
        intent: instruction.trim(),
        targetLanguage: $language,
        apiPath: promptForm.apiPath,
        model: promptForm.model,
        size: promptForm.size,
        quality: promptForm.quality
      });
      if (!sameSnapshot(snapshot, currentSnapshot())) return;
      resultMode = 'quickOptimize';
      rewrittenPrompt = response.optimized_prompt;
      checkResult = null;
      variants = [];
      paramsResult = null;
      resultSnapshot = snapshot;
    } catch (caught) {
      showError(caught, $t.messages.promptOptimizeFailed);
    } finally {
      quickOptimizing = false;
    }
  }

  async function runCheck() {
    if (actionDisabled) return;
    error = '';
    const snapshot = currentSnapshot();
    try {
      const response = await assistantStore.checkPrompt({
        prompt: effectivePrompt,
        api_path: promptForm.apiPath,
        model: promptForm.model,
        size: promptForm.size,
        quality: promptForm.quality
      });
      if (!sameSnapshot(snapshot, currentSnapshot())) return;
      resultMode = 'check';
      checkResult = response;
      rewrittenPrompt = '';
      variants = [];
      paramsResult = null;
      resultSnapshot = snapshot;
    } catch (caught) {
      showError(caught);
    }
  }

  async function runVariants() {
    if (actionDisabled) return;
    error = '';
    const snapshot = currentSnapshot();
    try {
      const response = await assistantStore.promptVariants({ ...contextPayload(), count: 3 });
      if (!sameSnapshot(snapshot, currentSnapshot())) return;
      resultMode = 'variants';
      variants = response.variants;
      rewrittenPrompt = '';
      checkResult = null;
      paramsResult = null;
      resultSnapshot = snapshot;
    } catch (caught) {
      showError(caught);
    }
  }

  async function runParams() {
    if (actionDisabled) return;
    error = '';
    const snapshot = currentSnapshot();
    try {
      const response = await assistantStore.recommendParams({
        prompt: effectivePrompt,
        api_path: promptForm.apiPath,
        current_model: promptForm.model,
        current_size: promptForm.size,
        current_quality: promptForm.quality,
        current_output_format: promptForm.outputFormat,
        current_n: quantity
      });
      if (!sameSnapshot(snapshot, currentSnapshot())) return;
      resultMode = 'params';
      paramsResult = response;
      rewrittenPrompt = '';
      checkResult = null;
      variants = [];
      resultSnapshot = snapshot;
    } catch (caught) {
      showError(caught);
    }
  }

  function showError(caught: unknown, fallback = $t.messages.requestFailed) {
    error = caught instanceof Error ? caught.message : fallback;
  }

  function severityClass(severity: string) {
    if (severity === 'error') return 'border-red-500/35 text-red-300';
    if (severity === 'warning') return 'border-amber-500/35 text-amber-300';
    return 'border-cyan-500/30 text-cyan-300';
  }
</script>

<section data-testid="ai-assistant-panel" class="app-section px-1 py-1 sm:px-0 {unavailable ? 'opacity-75' : ''}">
  <div class="mb-4 flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
    <div>
      <h2 class="text-sm font-semibold text-stone-950 dark:text-zinc-100">{$t.aiAssistant.title}</h2>
      <p class="mt-1 text-xs text-stone-500 dark:text-zinc-500">{$t.aiAssistant.subtitle}</p>
    </div>
    {#if unavailable}
      <span class="w-fit rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-1 text-xs font-medium text-amber-700 dark:text-amber-200">
        {$t.aiAssistant.unavailable}
      </span>
    {/if}
  </div>

  <div class="grid gap-3 lg:grid-cols-[minmax(0,1fr)_auto]">
    <label class="block">
      <span class="mb-1.5 block text-xs font-medium text-stone-600 dark:text-zinc-400">{$t.aiAssistant.instruction}</span>
      <input
        bind:value={instruction}
        class="control-focus w-full rounded-lg border border-stone-200 bg-stone-50 px-3 py-2.5 text-sm text-stone-900 focus:border-emerald-500 disabled:cursor-not-allowed disabled:bg-stone-100 disabled:text-stone-400 dark:border-zinc-800 dark:bg-zinc-950 dark:text-zinc-100 dark:disabled:bg-zinc-900 dark:disabled:text-zinc-500"
        placeholder={$t.aiAssistant.instructionPlaceholder}
        disabled={unavailable}
      />
    </label>
    <div class="grid grid-cols-2 gap-2 self-end sm:grid-cols-5">
      <button
        type="button"
        disabled={actionDisabled}
        title={unavailable ? $t.aiAssistant.unavailable : undefined}
        class="control-focus rounded-lg border px-3 py-2 text-xs font-semibold transition-colors {actionDisabled ? 'cursor-not-allowed border-stone-300 bg-stone-100 text-stone-400 opacity-60 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-500' : 'border-emerald-500/40 text-emerald-700 hover:bg-emerald-500/10 dark:text-emerald-200'}"
        onclick={runRewrite}
      >
        {$t.aiAssistant.rewrite}
      </button>
      <button
        type="button"
        disabled={quickOptimizeDisabled}
        title={unavailable ? $t.aiAssistant.unavailable : undefined}
        class="control-focus rounded-lg border px-3 py-2 text-xs font-semibold transition-colors {quickOptimizeDisabled ? 'cursor-not-allowed border-stone-300 bg-stone-100 text-stone-400 opacity-60 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-500' : 'border-emerald-500/40 text-emerald-700 hover:bg-emerald-500/10 dark:text-emerald-200'}"
        onclick={runQuickOptimize}
      >
        {$t.aiAssistant.quickOptimize}
      </button>
      <button
        type="button"
        disabled={actionDisabled}
        title={unavailable ? $t.aiAssistant.unavailable : undefined}
        class="control-focus rounded-lg border px-3 py-2 text-xs font-semibold transition-colors {actionDisabled ? 'cursor-not-allowed border-stone-300 bg-stone-100 text-stone-400 opacity-60 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-500' : 'border-stone-300 text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800'}"
        onclick={runCheck}
      >
        {$t.aiAssistant.check}
      </button>
      <button
        type="button"
        disabled={actionDisabled}
        title={unavailable ? $t.aiAssistant.unavailable : undefined}
        class="control-focus rounded-lg border px-3 py-2 text-xs font-semibold transition-colors {actionDisabled ? 'cursor-not-allowed border-stone-300 bg-stone-100 text-stone-400 opacity-60 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-500' : 'border-stone-300 text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800'}"
        onclick={runVariants}
      >
        {$t.aiAssistant.variants}
      </button>
      <button
        type="button"
        disabled={actionDisabled}
        title={unavailable ? $t.aiAssistant.unavailable : undefined}
        class="control-focus rounded-lg border px-3 py-2 text-xs font-semibold transition-colors {actionDisabled ? 'cursor-not-allowed border-stone-300 bg-stone-100 text-stone-400 opacity-60 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-500' : 'border-stone-300 text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800'}"
        onclick={runParams}
      >
        {$t.aiAssistant.params}
      </button>
    </div>
  </div>

  {#if panelBusy}
    <div class="mt-4 rounded-lg border border-stone-200 bg-stone-50 px-3 py-2 text-xs text-stone-600 dark:border-zinc-800 dark:bg-zinc-950/35 dark:text-zinc-400">{$t.aiAssistant.working}</div>
  {/if}

  {#if error}
    <div class="mt-4 rounded-lg border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs text-red-700 dark:text-red-200">{error}</div>
  {/if}

  {#if (resultMode === 'rewrite' || resultMode === 'quickOptimize') && rewrittenPrompt}
    <div class="mt-4 rounded-xl border border-stone-200 bg-stone-50 p-3 dark:border-zinc-800 dark:bg-zinc-950/50">
      <div class="mb-2 text-xs font-semibold text-stone-500 dark:text-zinc-400">{resultMode === 'quickOptimize' ? $t.aiAssistant.quickOptimizeResult : $t.aiAssistant.rewriteResult}</div>
      <p class="whitespace-pre-wrap text-sm leading-6 text-stone-900 dark:text-zinc-100">{rewrittenPrompt}</p>
      <div class="mt-3 flex flex-wrap justify-end gap-2">
        <button type="button" class="control-focus rounded-lg border border-stone-300 px-3 py-2 text-xs text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800" onclick={() => onInsertPrompt(rewrittenPrompt)}>{$t.aiAssistant.insert}</button>
        <button type="button" class="control-focus rounded-lg border border-stone-300 px-3 py-2 text-xs text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800" onclick={() => onSaveSnippet(rewrittenPrompt)}>{$t.aiAssistant.saveSnippet}</button>
        <button type="button" class="control-focus rounded-lg bg-emerald-600 px-3 py-2 text-xs font-semibold text-white hover:bg-emerald-500" onclick={() => onApplyPrompt(rewrittenPrompt)}>{$t.common.apply}</button>
      </div>
    </div>
  {:else if resultMode === 'check' && checkResult}
    <div class="mt-4 rounded-xl border border-stone-200 bg-stone-50 p-3 dark:border-zinc-800 dark:bg-zinc-950/50">
      <div class="flex items-center justify-between gap-3">
        <span class="text-xs font-semibold text-stone-500 dark:text-zinc-400">{$t.aiAssistant.checkResult}</span>
        <span class="rounded-md border border-zinc-700 px-2 py-0.5 font-mono text-[11px] text-zinc-300">{checkResult.score}/100</span>
      </div>
      <p class="mt-2 text-sm leading-6 text-stone-900 dark:text-zinc-100">{checkResult.summary}</p>
      {#if checkResult.issues.length}
        <div class="mt-3 space-y-2">
          {#each checkResult.issues as issue}
            <div class={`rounded-lg border px-3 py-2 text-xs ${severityClass(issue.severity)}`}>
              <div class="font-semibold">{issue.message}</div>
              {#if issue.suggestion}
                <div class="mt-1 text-zinc-400">{issue.suggestion}</div>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </div>
  {:else if resultMode === 'variants' && variants.length}
    <div class="mt-4 grid gap-3">
      {#each variants as variant}
        <article class="rounded-xl border border-stone-200 bg-stone-50 p-3 dark:border-zinc-800 dark:bg-zinc-950/50">
          <div class="mb-2 flex items-start justify-between gap-3">
            <div>
              <h3 class="text-xs font-semibold text-stone-900 dark:text-zinc-100">{variant.title}</h3>
              {#if variant.angle}
                <p class="mt-1 text-xs text-stone-500 dark:text-zinc-500">{variant.angle}</p>
              {/if}
            </div>
          </div>
          <p class="whitespace-pre-wrap text-sm leading-6 text-stone-800 dark:text-zinc-200">{variant.prompt}</p>
          <div class="mt-3 flex flex-wrap justify-end gap-2">
            <button type="button" class="control-focus rounded-lg border border-stone-300 px-3 py-2 text-xs text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800" onclick={() => onInsertPrompt(variant.prompt)}>{$t.aiAssistant.insert}</button>
            <button type="button" class="control-focus rounded-lg border border-stone-300 px-3 py-2 text-xs text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800" onclick={() => onSaveSnippet(variant.prompt)}>{$t.aiAssistant.saveSnippet}</button>
            <button type="button" class="control-focus rounded-lg bg-emerald-600 px-3 py-2 text-xs font-semibold text-white hover:bg-emerald-500" onclick={() => onApplyPrompt(variant.prompt)}>{$t.common.apply}</button>
          </div>
        </article>
      {/each}
    </div>
  {:else if resultMode === 'params' && paramsResult}
    <div class="mt-4 rounded-xl border border-stone-200 bg-stone-50 p-3 dark:border-zinc-800 dark:bg-zinc-950/50">
      <div class="mb-2 text-xs font-semibold text-stone-500 dark:text-zinc-400">{$t.aiAssistant.paramsResult}</div>
      <p class="text-sm leading-6 text-stone-900 dark:text-zinc-100">{paramsResult.rationale}</p>
      <div class="mt-3 flex flex-wrap gap-2 text-[11px] text-zinc-400">
        {#if paramsResult.model_name}<span class="rounded-sm border border-zinc-700 px-2 py-1">model: {paramsResult.model_name}</span>{/if}
        {#if paramsResult.size}<span class="rounded-sm border border-zinc-700 px-2 py-1">size: {paramsResult.size}</span>{/if}
        {#if paramsResult.quality}<span class="rounded-sm border border-zinc-700 px-2 py-1">quality: {paramsResult.quality}</span>{/if}
        {#if paramsResult.output_format}<span class="rounded-sm border border-zinc-700 px-2 py-1">format: {paramsResult.output_format}</span>{/if}
        {#if paramsResult.n}<span class="rounded-sm border border-zinc-700 px-2 py-1">n: {paramsResult.n}</span>{/if}
      </div>
      {#if paramsResult.warnings.length}
        <div class="mt-3 rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-200">{paramsResult.warnings.join(' ')}</div>
      {/if}
      <div class="mt-3 flex justify-end">
        <button type="button" class="control-focus rounded-lg bg-emerald-600 px-3 py-2 text-xs font-semibold text-white hover:bg-emerald-500" onclick={() => paramsResult && onApplyParams(paramsResult)}>{$t.aiAssistant.applyParams}</button>
      </div>
    </div>
  {/if}
</section>
