import type { Component } from 'svelte';
import { get } from 'svelte/store';
import { describe, expect, it, vi } from 'vitest';
import { createLazyComponent } from '$lib/utils/lazyComponent';

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('createLazyComponent', () => {
  it('prefetches the module once without mounting it until load()', async () => {
    const FakeComponent = (() => {}) as unknown as Component<any>;
    const gate = deferred<{ default: Component<any> }>();
    const loader = vi.fn(() => gate.promise);
    const panel = createLazyComponent(loader);

    const prefetchPromise = panel.prefetch();
    expect(loader).toHaveBeenCalledTimes(1);
    expect(get(panel)).toEqual({ status: 'idle', component: null, error: null });

    gate.resolve({ default: FakeComponent });
    await prefetchPromise;
    expect(get(panel)).toEqual({ status: 'idle', component: null, error: null });

    const loaded = await panel.load();
    expect(loaded).toBe(FakeComponent);
    expect(loader).toHaveBeenCalledTimes(1);
    expect(get(panel)).toEqual({ status: 'ready', component: FakeComponent, error: null });
  });

  it('clears failed module promise on rejection and reset() so load can retry', async () => {
    const FakeComponent = (() => {}) as unknown as Component<any>;
    const loader = vi
      .fn<() => Promise<{ default: Component<any> }>>()
      .mockRejectedValueOnce(new Error('network blip'))
      .mockResolvedValueOnce({ default: FakeComponent });
    const panel = createLazyComponent(loader);

    await panel.prefetch();
    expect(get(panel)).toEqual({ status: 'idle', component: null, error: null });

    const loaded = await panel.load();
    expect(loaded).toBe(FakeComponent);
    expect(loader).toHaveBeenCalledTimes(2);

    const failing = vi
      .fn<() => Promise<{ default: Component<any> }>>()
      .mockRejectedValueOnce(new Error('load failed'))
      .mockResolvedValueOnce({ default: FakeComponent });
    const retryPanel = createLazyComponent(failing);

    await expect(retryPanel.load()).rejects.toThrow('load failed');
    expect(get(retryPanel).status).toBe('error');
    expect(retryPanel.retryRequiresReload()).toBe(true);

    retryPanel.reset();
    expect(get(retryPanel)).toEqual({ status: 'idle', component: null, error: null });
    expect(await retryPanel.load()).toBe(FakeComponent);
    expect(failing).toHaveBeenCalledTimes(2);
  });
});
