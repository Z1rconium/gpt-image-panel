<script lang="ts">
  import { tick } from 'svelte';
  import { t } from '$lib/i18n';
  import {
    assistantModelsErrorKind,
    type AssistantModelsErrorKind,
    type AssistantModelsState
  } from '$lib/features/assistant/models';

  /**
   * The dropdown that sits beside one model input.
   *
   * It is presentational: the parent owns the shared list controller, so all
   * three settings fields share one request and one cache entry. Opening,
   * refreshing, searching, and failing never touch the bound input value; only
   * selecting an option does.
   */
  let {
    buttonId,
    label,
    listLabel = label,
    disabled = false,
    modelsState,
    onOpen,
    onRefresh,
    onSelect
  }: {
    buttonId: string;
    label: string;
    listLabel?: string;
    disabled?: boolean;
    modelsState: AssistantModelsState;
    onOpen: () => void;
    onRefresh: () => void;
    onSelect: (model: string) => void;
  } = $props();

  const ERROR_LABEL_KEYS = {
    not_configured: 'notConfigured',
    disabled: 'disabled',
    key_required: 'keyRequired',
    invalid_target: 'invalidTarget',
    unauthorized: 'unauthorized',
    unsupported: 'unsupported',
    rate_limited: 'rateLimited',
    upstream_error: 'upstreamError',
    timeout: 'timeout',
    invalid_response: 'invalidResponse',
    response_too_large: 'responseTooLarge',
    unknown: 'unknown'
  } as const satisfies Record<AssistantModelsErrorKind, string>;

  let open = $state(false);
  let query = $state('');
  let activeIndex = $state(0);
  let trigger: HTMLButtonElement | undefined = $state();
  let search: HTMLInputElement | undefined = $state();
  let root: HTMLDivElement | undefined = $state();
  let listEl: HTMLUListElement | undefined = $state();

  const listId = $derived(`${buttonId}-list`);
  const optionIdBase = $derived(`${buttonId}-option`);
  const trimmedQuery = $derived(query.trim().toLowerCase());
  const models = $derived(modelsState.models);
  const filtered = $derived(
    trimmedQuery ? models.filter((model) => model.toLowerCase().includes(trimmedQuery)) : models
  );
  const errorText = $derived(
    $t.settings.assistantModelErrors[ERROR_LABEL_KEYS[assistantModelsErrorKind(modelsState.errorCode)]]
  );
  const activeOptionId = $derived(
    open && filtered.length > 0 ? `${optionIdBase}-${Math.min(activeIndex, filtered.length - 1)}` : undefined
  );

  $effect(() => {
    if (activeIndex > filtered.length - 1) activeIndex = Math.max(0, filtered.length - 1);
  });

  // Keep the highlighted option inside the scrolling list.
  $effect(() => {
    const index = activeIndex;
    if (!open || !listEl) return;
    const option = listEl.children[index];
    if (option instanceof HTMLElement) option.scrollIntoView({ block: 'nearest' });
  });

  // A click anywhere outside closes the menu without stealing the focus back.
  // Escape is captured on the window so it closes only this menu: the settings
  // drawer's dialog action listens on the document in the capture phase, and a
  // listener below it would never see the key first.
  $effect(() => {
    if (!open) return;
    const onPointerDown = (event: PointerEvent) => {
      if (root && event.target instanceof Node && root.contains(event.target)) return;
      close(false);
    };
    const onKeydown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.preventDefault();
      event.stopPropagation();
      close();
    };
    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('keydown', onKeydown, true);
    return () => {
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('keydown', onKeydown, true);
    };
  });

  async function openMenu() {
    if (disabled || open) return;
    open = true;
    query = '';
    activeIndex = 0;
    onOpen();
    await tick();
    search?.focus();
  }

  function close(restoreFocus = true) {
    if (!open) return;
    open = false;
    query = '';
    if (restoreFocus) trigger?.focus();
  }

  function choose(model: string) {
    onSelect(model);
    close();
  }

  function move(delta: number) {
    if (filtered.length === 0) return;
    activeIndex = (activeIndex + delta + filtered.length) % filtered.length;
  }

  function onSearchKeydown(event: KeyboardEvent) {
    if (event.isComposing) return;
    switch (event.key) {
      case 'ArrowDown':
        event.preventDefault();
        move(1);
        return;
      case 'ArrowUp':
        event.preventDefault();
        move(-1);
        return;
      case 'Home':
        event.preventDefault();
        activeIndex = 0;
        return;
      case 'End':
        event.preventDefault();
        activeIndex = Math.max(0, filtered.length - 1);
        return;
      case 'Enter':
        event.preventDefault();
        if (filtered[activeIndex]) choose(filtered[activeIndex]);
        return;
      case 'Tab':
        close(false);
        return;
      default:
    }
  }
</script>

<div bind:this={root} class="relative shrink-0">
  <button
    bind:this={trigger}
    id={buttonId}
    type="button"
    class="control-focus flex h-full items-center gap-1 rounded-md border border-stone-300 bg-stone-50 px-2.5 text-xs font-semibold text-stone-700 hover:bg-stone-100 disabled:cursor-not-allowed disabled:border-stone-200 disabled:bg-stone-100 disabled:text-stone-400 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-200 dark:hover:bg-zinc-800 dark:disabled:border-zinc-800 dark:disabled:bg-zinc-900 dark:disabled:text-zinc-600"
    aria-label={label}
    aria-haspopup="listbox"
    aria-expanded={open}
    aria-controls={open ? listId : undefined}
    data-testid={buttonId}
    {disabled}
    onclick={() => (open ? close() : void openMenu())}
  >
    <span aria-hidden="true">▾</span>
  </button>

  {#if open}
    <div
      class="app-surface absolute right-0 z-40 mt-1 flex w-[min(20rem,calc(100vw-3rem))] flex-col gap-2 p-2 shadow-lg"
      data-testid={`${buttonId}-panel`}
    >
      <div class="flex items-center gap-2">
        <input
          bind:this={search}
          bind:value={query}
          type="text"
          class="control-focus min-w-0 flex-1 rounded-md border border-stone-300 bg-white px-2 py-1.5 text-xs text-stone-900 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-100"
          placeholder={$t.settings.assistantModelsSearch}
          aria-label={$t.settings.assistantModelsSearch}
          aria-controls={listId}
          aria-activedescendant={activeOptionId}
          role="combobox"
          aria-expanded={open}
          aria-autocomplete="list"
          oninput={() => (activeIndex = 0)}
          onkeydown={onSearchKeydown}
        />
        <button
          type="button"
          class="control-focus shrink-0 rounded-md border border-stone-300 px-2 py-1.5 text-xs font-semibold text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-200 dark:hover:bg-zinc-800"
          title={$t.settings.assistantModelsRefresh}
          aria-label={$t.settings.assistantModelsRefresh}
          data-testid={`${buttonId}-refresh`}
          onclick={onRefresh}
        >
          <span aria-hidden="true">⟳</span>
        </button>
      </div>

      {#if modelsState.status === 'loading' && models.length === 0}
        <p class="px-1 py-2 text-xs text-stone-500 dark:text-zinc-400" role="status">
          {$t.settings.assistantModelsLoading}
        </p>
      {:else if modelsState.status === 'error'}
        <div class="space-y-2 px-1 py-1" role="alert">
          <p class="text-xs text-red-700 dark:text-red-300">{errorText}</p>
          {#if modelsState.errorMessage}
            <p class="break-words text-[11px] text-stone-500 dark:text-zinc-500">{modelsState.errorMessage}</p>
          {/if}
          <button
            type="button"
            class="control-focus rounded-md border border-stone-300 px-2 py-1 text-xs font-semibold text-stone-700 hover:bg-stone-100 dark:border-zinc-700 dark:text-zinc-200 dark:hover:bg-zinc-800"
            data-testid={`${buttonId}-retry`}
            onclick={onRefresh}
          >
            {$t.settings.assistantModelsRetry}
          </button>
        </div>
      {:else if models.length === 0}
        <p class="px-1 py-2 text-xs text-stone-500 dark:text-zinc-400" role="status">
          {$t.settings.assistantModelsEmpty}
        </p>
      {:else if filtered.length === 0}
        <p class="px-1 py-2 text-xs text-stone-500 dark:text-zinc-400" role="status">
          {$t.settings.assistantModelsNoMatch}
        </p>
      {:else}
        <ul
          bind:this={listEl}
          id={listId}
          role="listbox"
          aria-label={listLabel}
          class="max-h-56 overflow-y-auto overscroll-contain p-0.5"
        >
          {#each filtered as model, index (model)}
            <li
              id="{optionIdBase}-{index}"
              role="option"
              aria-selected={index === activeIndex}
              data-active={index === activeIndex ? 'true' : undefined}
              class="cursor-pointer rounded-md px-2 py-1.5 font-mono text-xs break-all {index === activeIndex
                ? 'bg-stone-100 text-stone-900 dark:bg-zinc-800 dark:text-zinc-100'
                : 'text-stone-700 dark:text-zinc-300'}"
              onmousedown={(event) => {
                event.preventDefault();
                choose(model);
              }}
            >
              {model}
            </li>
          {/each}
        </ul>
      {/if}
    </div>
  {/if}
</div>
