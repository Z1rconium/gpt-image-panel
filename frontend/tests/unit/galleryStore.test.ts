import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import { readGalleryUrlState, writeGalleryUrlState } from '$lib/features/gallery/query';

const api = vi.hoisted(() => ({
  apiFetch: vi.fn()
}));

vi.mock('$lib/api/client', async (original) => ({
  ...(await original<typeof import('$lib/api/client')>()),
  apiFetch: api.apiFetch
}));

describe('gallery factory stores & URL query helpers', () => {
  beforeEach(() => {
    vi.resetAllMocks();
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it('creates isolated galleryStore & galleryCollectionsStore instances', async () => {
    const { createGalleryStore } = await import('$lib/stores/gallery');
    const { createGalleryCollectionsStore } = await import('$lib/stores/galleryCollections');

    api.apiFetch.mockResolvedValue({
      items: [],
      total: 0,
      page: 1,
      page_size: 9,
      total_pages: 1,
      total_bytes: 0,
      models: [],
      presets: [],
      sizes: [],
      next_cursor: null,
      prev_cursor: null
    });

    const storeA = createGalleryStore();
    const storeB = createGalleryStore();
    storeA.updateFilter('collectionId', 'col-1');
    expect(get(storeA).filters.collectionId).toBe('col-1');
    expect(get(storeB).filters.collectionId).toBe('');

    api.apiFetch.mockResolvedValueOnce(undefined);
    const collections = createGalleryCollectionsStore(storeA);
    await collections.remove('col-1');
    expect(get(storeA).filters.collectionId).toBe('');

    storeA.cleanup();
    storeB.cleanup();
  });

  it('round-trips gallery URL filter parameters via features/gallery/query', () => {
    const parsed = readGalleryUrlState(new URLSearchParams('page=3&model=gpt-image-2.6&favorite=true&collection=c9'));
    expect(parsed.page).toBe(3);
    expect(parsed.filters.model).toBe('gpt-image-2.6');
    expect(parsed.filters.favorite).toBe(true);
    expect(parsed.filters.collectionId).toBe('c9');

    const out = new URLSearchParams();
    writeGalleryUrlState(out, parsed.page, parsed.filters);
    expect(out.get('page')).toBe('3');
    expect(out.get('model')).toBe('gpt-image-2.6');
    expect(out.get('favorite')).toBe('true');
    expect(out.get('collection')).toBe('c9');
  });
});
