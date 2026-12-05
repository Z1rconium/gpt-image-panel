import type { Component } from 'svelte';
import { get, writable } from 'svelte/store';

export type LazyLoadStatus = 'idle' | 'loading' | 'ready' | 'error';

export type LazyComponentState = {
  status: LazyLoadStatus;
  component: Component<any> | null;
  error: unknown;
};

type ComponentModule = { default: Component<any> };

export function createLazyComponent(loader: () => Promise<ComponentModule>) {
  const store = writable<LazyComponentState>({ status: 'idle', component: null, error: null });
  let modulePromise: Promise<ComponentModule> | null = null;
  let pendingLoad: Promise<Component<any>> | null = null;
  let loadFailures = 0;

  function fetchModule(): Promise<ComponentModule> {
    if (!modulePromise) {
      modulePromise = loader().catch((error: unknown) => {
        modulePromise = null;
        throw error;
      });
    }
    return modulePromise;
  }

  async function load() {
    const current = get(store);
    if (current.component) return current.component;
    if (pendingLoad) return pendingLoad;
    if (current.status === 'error') throw current.error;

    store.set({ status: 'loading', component: null, error: null });
    pendingLoad = fetchModule()
      .then((module) => {
        loadFailures = 0;
        store.set({ status: 'ready', component: module.default, error: null });
        return module.default;
      })
      .catch((error: unknown) => {
        loadFailures += 1;
        store.set({ status: 'error', component: null, error });
        throw error;
      })
      .finally(() => {
        pendingLoad = null;
      });
    return pendingLoad;
  }

  function prefetch() {
    const current = get(store);
    if (current.component || current.status === 'error') return Promise.resolve(undefined);
    return fetchModule().then(() => undefined, () => undefined);
  }

  function reset() {
    if (get(store).status === 'error') {
      modulePromise = null;
      store.set({ status: 'idle', component: null, error: null });
    }
  }

  return {
    subscribe: store.subscribe,
    load,
    prefetch,
    reset,
    // Browsers cache failed dynamic imports, so a reload is required before retrying the same chunk URL.
    retryRequiresReload: () => loadFailures > 0
  };
}
