import { get, writable } from 'svelte/store';
import { apiFetch } from '$lib/api/client';
import { t } from '$lib/i18n';
import { confirmStore } from '$lib/stores/confirm';
import type { DeferredGalleryActions } from '$lib/stores/galleryDeferredActions';
import {
  buildGalleryParams,
  defaultGalleryFilters,
  galleryFiltersToSelectionPayload,
  gallerySearchBody,
  galleryThumbnailPendingState,
  pendingImageMatchesFilters,
  sameGalleryEntryThumbnail,
  sameGalleryFilters,
  type GalleryFilters
} from '$lib/features/gallery/query';
import type { ToastOptions, ToastVariant } from '$lib/stores/ui';
import type { GalleryEntry, GalleryResponse, GallerySelectionTokenResponse, GalleryThumbnailState } from '$lib/api/types/gallery';
import { isAbortError } from '$lib/utils/network';

export type { GalleryFilters } from '$lib/features/gallery/query';
export { defaultGalleryFilters } from '$lib/features/gallery/query';


export type GalleryState = {
  gallery: GalleryResponse | null;
  loading: boolean;
  page: number;
  filters: GalleryFilters;
  selectionMode: boolean;
  selectedIds: Set<string>;
  selectionToken: GallerySelectionToken | null;
};

export type GalleryActivityState = {
  operationStatus: GalleryOperationStatus | null;
};

export type GalleryOperationStatus = {
  kind: 'import' | 'export' | 'download' | 'sync' | 'ai_analyze' | 'nodeimage_upload';
  label: string;
  detail: string;
  progress: number | null;
  cancel?: () => void | Promise<void>;
  cancelPending?: boolean;
};

export type GalleryNavigation = 'next' | 'prev' | 'jump';

export type GalleryLoadOptions = {
  lightweight?: boolean;
};

export type GallerySelectionToken = {
  token: string;
  count: number;
  expiresAt: string;
  filters: GalleryFilters;
};

const initialGalleryState: GalleryState = {
  gallery: null,
  loading: false,
  page: 1,
  filters: { ...defaultGalleryFilters },
  selectionMode: false,
  selectedIds: new Set(),
  selectionToken: null
};

const initialGalleryActivityState: GalleryActivityState = {
  operationStatus: null
};

const THUMBNAIL_REFRESH_DELAYS_MS = [1500, 3000, 6000, 12000, 24000];

function createGalleryActivityStore() {
  const { subscribe, update } = writable<GalleryActivityState>(initialGalleryActivityState);

  function setOperationStatus(operationStatus: GalleryOperationStatus | null) {
    update((current) => {
      if (current.operationStatus === operationStatus) return current;
      return { ...current, operationStatus };
    });
  }

  function reset() {
    update(() => ({ ...initialGalleryActivityState }));
  }

  return {
    subscribe,
    setOperationStatus,
    reset
  };
}

export const galleryActivityStore = createGalleryActivityStore();

export function batchRequestBody(state: GalleryState) {
  if (state.selectionToken) return { selection_token: state.selectionToken.token };
  return { ids: [...state.selectedIds] };
}

function createGalleryStore() {
  const { subscribe, update } = writable<GalleryState>(initialGalleryState);
  let state = initialGalleryState;
  let filterTimer: ReturnType<typeof setTimeout> | null = null;
  let requestSeq = 0;
  let abortController: AbortController | null = null;
  let thumbnailRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  let thumbnailRefreshKey = '';
  let thumbnailRefreshAttempts = 0;
  let thumbnailRefreshPendingIds: string[] = [];
  const prefetchedPages = new Map<string, GalleryResponse>();
  const prefetchRequests = new Map<string, Promise<GalleryResponse | null>>();
  let prefetchGeneration = 0;
  const pendingSingleDeletes = new Map<string, { image: GalleryEntry; timer: ReturnType<typeof setTimeout> }>();
  const activeActionControllers = new Set<AbortController>();

  subscribe((value) => {
    state = value;
  });

  function setOperationStatus(operationStatus: GalleryOperationStatus | null) {
    galleryActivityStore.setOperationStatus(operationStatus);
  }

  function registerAbortController(controller: AbortController) {
    activeActionControllers.add(controller);
    return () => {
      activeActionControllers.delete(controller);
    };
  }

  function abortActiveActions() {
    for (const controller of activeActionControllers) {
      controller.abort();
    }
    activeActionControllers.clear();
  }

  function invalidateGalleryPrefetch() {
    prefetchGeneration += 1;
    prefetchedPages.clear();
    prefetchRequests.clear();
  }

  function clearThumbnailRefresh() {
    if (thumbnailRefreshTimer) clearTimeout(thumbnailRefreshTimer);
    thumbnailRefreshTimer = null;
    thumbnailRefreshKey = '';
    thumbnailRefreshAttempts = 0;
    thumbnailRefreshPendingIds = [];
  }

  async function refreshPendingThumbnails(
    expectedKey: string,
    page: number,
    filters: GalleryFilters,
    pendingIds: string[]
  ) {
    if (!state.gallery || state.gallery.page !== page || !sameGalleryFilters(filters, state.filters)) return;
    if (expectedKey !== thumbnailRefreshKey) return;

    try {
      const refreshedEntries = await apiFetch<GalleryThumbnailState[]>(
        '/api/gallery/thumbnails/status',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ ids: pendingIds })
        },
        'refreshing gallery thumbnails'
      );
      if (!state.gallery || state.gallery.page !== page || !sameGalleryFilters(filters, state.filters)) return;
      if (expectedKey !== thumbnailRefreshKey) return;
      if (!refreshedEntries.length) return;
      const updatesById = new Map(refreshedEntries.map((entry) => [entry.id, entry]));
      update((current) => ({
        ...current,
        gallery: current.gallery
          ? {
              ...current.gallery,
              images: current.gallery.images.map((image) => {
                const refreshed = updatesById.get(image.id);
                if (!refreshed || sameGalleryEntryThumbnail(image, refreshed)) return image;
                return {
                  ...image,
                  thumbnail_filename: refreshed.thumbnail_filename,
                  thumbnail_url: refreshed.thumbnail_url,
                  thumbnail_status: refreshed.thumbnail_status
                };
              })
            }
          : current.gallery
      }));
      scheduleThumbnailRefresh(state.gallery);
    } catch {
      // A failed background thumbnail refresh should not disturb the visible gallery state.
    }
  }

  function scheduleThumbnailRefresh(gallery: GalleryResponse) {
    const pending = galleryThumbnailPendingState(gallery, state.filters);
    if (!pending) {
      clearThumbnailRefresh();
      return;
    }
    if (pending.key !== thumbnailRefreshKey) {
      clearThumbnailRefresh();
      thumbnailRefreshKey = pending.key;
      thumbnailRefreshPendingIds = pending.pendingIds;
    }
    if (thumbnailRefreshTimer || thumbnailRefreshAttempts >= THUMBNAIL_REFRESH_DELAYS_MS.length) return;

    const delay = THUMBNAIL_REFRESH_DELAYS_MS[thumbnailRefreshAttempts];
    thumbnailRefreshAttempts += 1;
    const page = gallery.page;
    const filters = { ...state.filters };
    const pendingIds = [...thumbnailRefreshPendingIds];
    if (!pendingIds.length) return;
    thumbnailRefreshTimer = setTimeout(() => {
      thumbnailRefreshTimer = null;
      void refreshPendingThumbnails(thumbnailRefreshKey, page, filters, pendingIds);
    }, delay);
  }

  function setPageAndFilters(page: number, filters: GalleryFilters) {
    invalidateGalleryPrefetch();
    clearThumbnailRefresh();
    update((current) => ({
      ...current,
      page,
      filters: { ...filters },
      selectedIds: new Set(),
      selectionToken: null,
      selectionMode: false
    }));
  }

  function filterPendingGallery(gallery: GalleryResponse, includeTotalBytes: boolean, filters: GalleryFilters) {
    if (!pendingSingleDeletes.size) return gallery;

    const pendingIds = new Set(pendingSingleDeletes.keys());
    const matchingPending = [...pendingSingleDeletes.values()].filter((pending) => pendingImageMatchesFilters(pending.image, filters));
    const hiddenBytes = matchingPending.reduce((sum, pending) => sum + (pending.image.bytes || 0), 0);

    return {
      ...gallery,
      images: gallery.images.filter((image) => !pendingIds.has(image.id)),
      total: Math.max(0, gallery.total - matchingPending.length),
      total_bytes: includeTotalBytes ? Math.max(0, gallery.total_bytes - hiddenBytes) : gallery.total_bytes
    };
  }

  async function loadGallery(
    page = state.page,
    includeTotalBytes: boolean | GalleryNavigation = false,
    navigation: GalleryNavigation = 'jump',
    options: GalleryLoadOptions = {}
  ) {
    if (typeof includeTotalBytes === 'string') {
      navigation = includeTotalBytes;
      includeTotalBytes = false;
    }
    if (navigation === 'jump') invalidateGalleryPrefetch();
    clearThumbnailRefresh();
    const filters = { ...state.filters };
    const cursor =
      navigation === 'next' ? state.gallery?.next_cursor : navigation === 'prev' ? state.gallery?.prev_cursor : null;
    const direction = navigation === 'next' || navigation === 'prev' ? navigation : undefined;
    const lightweightPage = Boolean(
      !includeTotalBytes &&
        state.gallery &&
        (options.lightweight || (cursor && direction))
    );
    const params = buildGalleryParams(
      page,
      filters,
      includeTotalBytes,
      cursor,
      direction,
      !lightweightPage,
      !lightweightPage
    );
    const requestBody = gallerySearchBody(params, filters);
    const requestKey = JSON.stringify(requestBody);
    const seq = ++requestSeq;
    function applyLoadedGalleryPage(
      gallery: GalleryResponse,
      lightweightPage: boolean,
      includeTotalBytes: boolean,
      filters: GalleryFilters
    ) {
      const mergedGallery =
        lightweightPage && state.gallery
          ? {
              ...gallery,
              total: state.gallery.total,
              total_bytes: state.gallery.total_bytes,
              total_pages: state.gallery.total_pages,
              filter_options: state.gallery.filter_options
            }
          : gallery;
      const filteredGallery = filterPendingGallery(mergedGallery, includeTotalBytes, filters);
      update((current) => ({
        ...current,
        gallery: filteredGallery,
        page: filteredGallery.page,
        loading: false
      }));
      scheduleThumbnailRefresh(filteredGallery);
    }

    const cachedGallery = prefetchedPages.get(requestKey);
    if (cachedGallery) {
      prefetchedPages.delete(requestKey);
      applyLoadedGalleryPage(cachedGallery, lightweightPage, includeTotalBytes, filters);
      return;
    }
    const pendingPrefetch = prefetchRequests.get(requestKey);
    if (pendingPrefetch) {
      update((current) => ({ ...current, loading: true, page }));
      const gallery = await pendingPrefetch;
      if (seq !== requestSeq) return;
      if (gallery) {
        applyLoadedGalleryPage(gallery, lightweightPage, includeTotalBytes, filters);
        return;
      }
    }
    abortController?.abort();
    abortController = new AbortController();
    update((current) => ({ ...current, loading: true, page }));
    try {
      const gallery = await apiFetch<GalleryResponse>(
        '/api/gallery/search',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(requestBody),
          signal: abortController.signal
        },
        'loading gallery'
      );
      if (seq !== requestSeq) return;
      applyLoadedGalleryPage(gallery, lightweightPage, includeTotalBytes, filters);
    } catch (error) {
      if (seq !== requestSeq) return;
      if (isAbortError(error)) return;
      throw error;
    } finally {
      if (seq === requestSeq) {
        abortController = null;
        update((current) => ({ ...current, loading: false }));
      }
    }
  }

  async function prefetchGalleryPage(page: number, navigation: GalleryNavigation = 'jump') {
    if (!state.gallery) return null;
    const filters = { ...state.filters };
    const cursor =
      navigation === 'next' ? state.gallery.next_cursor : navigation === 'prev' ? state.gallery.prev_cursor : null;
    const direction = navigation === 'next' || navigation === 'prev' ? navigation : undefined;
    if ((navigation === 'next' || navigation === 'prev') && !cursor) return null;

    const params = buildGalleryParams(page, filters, false, cursor, direction, !direction, !direction);
    const requestBody = gallerySearchBody(params, filters);
    const requestKey = JSON.stringify(requestBody);
    const cached = prefetchedPages.get(requestKey);
    if (cached) return cached;
    const pending = prefetchRequests.get(requestKey);
    if (pending) return pending;

    const generation = prefetchGeneration;
    let request: Promise<GalleryResponse | null>;
    request = apiFetch<GalleryResponse>(
      '/api/gallery/search',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(requestBody)
      },
      'prefetching gallery'
    ).then(
      (gallery) => {
        if (prefetchRequests.get(requestKey) === request) prefetchRequests.delete(requestKey);
        if (generation !== prefetchGeneration) return null;
        prefetchedPages.set(requestKey, gallery);
        while (prefetchedPages.size > 4) {
          const oldestKey = prefetchedPages.keys().next().value;
          if (!oldestKey) break;
          prefetchedPages.delete(oldestKey);
        }
        return gallery;
      },
      () => {
        if (prefetchRequests.get(requestKey) === request) prefetchRequests.delete(requestKey);
        return null;
      }
    );
    prefetchRequests.set(requestKey, request);
    return request;
  }

  function removeGalleryEntryFromCurrentPage(image: GalleryEntry) {
    invalidateGalleryPrefetch();
    update((current) => {
      if (!current.gallery) return current;
      if (!current.gallery.images.some((entry) => entry.id === image.id)) {
        return {
          ...current,
          selectedIds: new Set([...current.selectedIds].filter((id) => id !== image.id))
        };
      }
      return {
        ...current,
        gallery: {
          ...current.gallery,
          images: current.gallery.images.filter((entry) => entry.id !== image.id),
          total: Math.max(0, current.gallery.total - 1),
          total_bytes: Math.max(0, current.gallery.total_bytes - (image.bytes || 0))
        },
        selectedIds: new Set([...current.selectedIds].filter((id) => id !== image.id))
      };
    });
  }

  function patchPrefetchedEntries(idSet: Set<string>, updater: (image: GalleryEntry) => GalleryEntry | null) {
    // In-place prefetch patching keeps neighbouring pages warm for metadata
    // updates (favorite toggles); removals still fall back to wholesale
    // invalidation because server-side pages shift after a delete.
    if (!prefetchedPages.size) return;
    for (const [key, page] of prefetchedPages) {
      let removedCount = 0;
      let removedBytes = 0;
      let changed = false;
      const nextImages: GalleryEntry[] = [];
      for (const image of page.images) {
        if (!idSet.has(image.id)) {
          nextImages.push(image);
          continue;
        }
        const nextImage = updater(image);
        if (nextImage === null) {
          changed = true;
          removedCount += 1;
          removedBytes += image.bytes || 0;
          continue;
        }
        if (nextImage !== image) changed = true;
        nextImages.push(nextImage);
      }
      if (!changed) continue;
      prefetchedPages.set(key, {
        ...page,
        images: nextImages,
        total: Math.max(0, page.total - removedCount),
        total_bytes: Math.max(0, page.total_bytes - removedBytes)
      });
    }
  }

  function patchGalleryEntries(
    ids: Iterable<string>,
    updater: (image: GalleryEntry) => GalleryEntry | null,
    options: { pruneSelection?: boolean; prefetchUpdate?: boolean } = {}
  ) {
    const idSet = new Set(ids);
    if (!idSet.size) return;
    if (options.prefetchUpdate) patchPrefetchedEntries(idSet, updater);
    else invalidateGalleryPrefetch();
    update((current) => {
      if (!current.gallery) return current;
      let changed = false;
      const nextImages: GalleryEntry[] = [];
      let removedCount = 0;
      let removedBytes = 0;
      for (const image of current.gallery.images) {
        if (!idSet.has(image.id)) {
          nextImages.push(image);
          continue;
        }
        const nextImage = updater(image);
        if (nextImage === null) {
          changed = true;
          removedCount += 1;
          removedBytes += image.bytes || 0;
          continue;
        }
        if (nextImage !== image) changed = true;
        nextImages.push(nextImage);
      }
      if (!changed) return current;
      return {
        ...current,
        gallery: {
          ...current.gallery,
          images: nextImages,
          total: Math.max(0, current.gallery.total - removedCount),
          total_bytes: Math.max(0, current.gallery.total_bytes - removedBytes)
        },
        selectedIds: options.pruneSelection === false ? current.selectedIds : new Set([...current.selectedIds].filter((id) => !idSet.has(id)))
      };
    });
  }

  function updateFilter(key: keyof GalleryFilters, value: string | boolean) {
    invalidateGalleryPrefetch();
    clearThumbnailRefresh();
    update((current) => ({
      ...current,
      page: 1,
      filters: {
        ...current.filters,
        [key]: key === 'favorite' || key === 'maskOnly' ? Boolean(value) : String(value || '')
      },
      selectedIds: new Set(),
      selectionToken: null,
      selectionMode: false
    }));
    if (filterTimer) clearTimeout(filterTimer);
    filterTimer = setTimeout(() => {
      void loadGallery(1);
    }, key === 'prompt' ? 250 : 0);
  }

  function resetFilters() {
    invalidateGalleryPrefetch();
    clearThumbnailRefresh();
    update((current) => ({
      ...current,
      page: 1,
      filters: { ...defaultGalleryFilters },
      selectedIds: new Set(),
      selectionToken: null,
      selectionMode: false
    }));
    void loadGallery(1);
  }

  function setSelectionMode(selectionMode: boolean) {
    update((current) => ({
      ...current,
      selectionMode,
      selectedIds: selectionMode ? current.selectedIds : new Set(),
      selectionToken: selectionMode ? current.selectionToken : null
    }));
  }

  function toggleSelection(image: GalleryEntry) {
    if (state.selectionToken) return;
    const selectedIds = new Set(state.selectedIds);
    if (selectedIds.has(image.id)) selectedIds.delete(image.id);
    else selectedIds.add(image.id);
    update((current) => ({ ...current, selectionMode: true, selectedIds, selectionToken: null }));
  }

  /** Replace (or, additively, extend) the explicit selection with a drag band result. */
  function applyBandSelection(ids: string[], additive = false) {
    update((current) => {
      if (current.selectionToken) return current;
      const selectedIds = additive ? new Set(current.selectedIds) : new Set<string>();
      ids.forEach((id) => selectedIds.add(id));
      return { ...current, selectionMode: true, selectedIds, selectionToken: null };
    });
  }

  function selectPage() {
    update((current) => {
      if (current.selectionToken) return current;
      const selectedIds = new Set(current.selectedIds);
      current.gallery?.images.forEach((image) => selectedIds.add(image.id));
      return { ...current, selectedIds, selectionToken: null, selectionMode: true };
    });
  }

  async function selectFiltered() {
    const filters = { ...state.filters };
    const response = await apiFetch<GallerySelectionTokenResponse>(
      '/api/gallery/batch/selection-tokens',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ filters: galleryFiltersToSelectionPayload(filters) })
      },
      'creating gallery selection token'
    );
    if (!sameGalleryFilters(filters, state.filters)) return;
    update((current) => ({
      ...current,
      selectionMode: true,
      selectedIds: new Set(),
      selectionToken: {
        token: response.selection_token,
        count: response.count,
        expiresAt: response.expires_at,
        filters
      }
    }));
  }

  function clearSelection() {
    update((current) => ({ ...current, selectedIds: new Set(), selectionToken: null }));
  }

  function selectedBatchRequestBody() {
    return batchRequestBody(state);
  }

  async function toggleFavorite(image: GalleryEntry, onChanged?: (image: GalleryEntry) => void) {
    const nextImage = await apiFetch<GalleryEntry>(
      `/api/gallery/${encodeURIComponent(image.id)}/favorite`,
      {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ favorite: !image.favorite })
      },
      'updating favorite'
    );
    patchGalleryEntries(
      [image.id],
      (current) => (state.filters.favorite && !nextImage.favorite ? null : { ...current, favorite: nextImage.favorite }),
      { pruneSelection: false, prefetchUpdate: true }
    );
    onChanged?.(nextImage);
  }

  function cancelPendingSingleDelete(imageId: string) {
    const pending = pendingSingleDeletes.get(imageId);
    if (!pending) return false;
    clearTimeout(pending.timer);
    pendingSingleDeletes.delete(imageId);
    return true;
  }

  function clearPendingSingleDeletes() {
    pendingSingleDeletes.forEach((pending) => clearTimeout(pending.timer));
    pendingSingleDeletes.clear();
  }

  async function deleteImage(
    image: GalleryEntry,
    showToast: (message: string, variant?: ToastVariant, options?: ToastOptions) => void,
    onPendingHidden?: (image: GalleryEntry) => void,
    onDeleted?: (image: GalleryEntry) => void
  ) {
    const confirmed = await confirmStore.confirm({
      title: get(t).confirm.deleteImageTitle,
      message: get(t).confirm.deleteImageMessage(image.filename),
      details: [get(t).confirm.deleteImageDetail],
      confirmLabel: get(t).common.delete,
      cancelLabel: get(t).confirm.cancel,
      closeLabel: get(t).confirm.closeLabel,
      variant: 'danger'
    });
    if (!confirmed) return;

    cancelPendingSingleDelete(image.id);
    const deletedOnPage = state.page;
    const wasOnCurrentPage = Boolean(state.gallery?.images.some((entry) => entry.id === image.id));
    pendingSingleDeletes.set(image.id, {
      image,
      timer: setTimeout(async () => {
        try {
          await apiFetch(`/api/gallery/${encodeURIComponent(image.id)}`, { method: 'DELETE' }, 'deleting image');
          pendingSingleDeletes.delete(image.id);
          // Kill any gallery request that was still in flight across the
          // delete; its response predates the deletion and would resurrect
          // the removed entry. Requests started from now on are safe.
          abortController?.abort();
          onDeleted?.(image);
          showToast(get(t).messages.imageDeleted);
          // The entry was already hidden optimistically, so no refetch is
          // needed; only walk back when the current page just went empty.
          if (
            wasOnCurrentPage &&
            state.page === deletedOnPage &&
            state.page > 1 &&
            state.gallery &&
            !state.gallery.images.length
          ) {
            await loadGallery(state.page - 1).catch(() => undefined);
          }
        } catch (error) {
          if (isAbortError(error)) return;
          pendingSingleDeletes.delete(image.id);
          await loadGallery(state.page);
          showToast(get(t).messages.imageDeletionFailed, 'error');
        }
      }, 5000)
    });

    removeGalleryEntryFromCurrentPage(image);
    onPendingHidden?.(image);

    showToast(get(t).messages.imageDeletionPending, 'status', {
      actionLabel: get(t).common.undo,
      onAction: async () => {
        if (!cancelPendingSingleDelete(image.id)) return;
        await loadGallery(state.page);
        showToast(get(t).messages.imageDeletionUndone);
      },
      durationMs: 5000
    });
  }

  function cleanup() {
    if (filterTimer) clearTimeout(filterTimer);
    filterTimer = null;
    clearThumbnailRefresh();
    clearPendingSingleDeletes();
    requestSeq += 1;
    abortController?.abort();
    abortController = null;
    abortActiveActions();
    invalidateGalleryPrefetch();
    setOperationStatus(null);
  }

  let deferredActions: Promise<DeferredGalleryActions> | null = null;

  function loadDeferredActions() {
    deferredActions ??= import('$lib/stores/galleryDeferredActions').then(({ createDeferredGalleryActions }) =>
      createDeferredGalleryActions({
        getState: () => state,
        loadGallery,
        patchGalleryEntries,
        clearSelection,
        setOperationStatus,
        clearPendingSingleDeletes,
        registerAbortController
      })
    );
    return deferredActions;
  }

  return {
    subscribe,
    loadGallery,
    prefetchGalleryPage,
    setPageAndFilters,
    updateFilter,
    resetFilters,
    setSelectionMode,
    toggleSelection,
    applyBandSelection,
    selectPage,
    selectFiltered,
    clearSelection,
    selectedBatchRequestBody,
    async uploadToNodeImage(...args: Parameters<DeferredGalleryActions['uploadToNodeImage']>) {
      return (await loadDeferredActions()).uploadToNodeImage(...args);
    },
    async batchUploadToNodeImage(...args: Parameters<DeferredGalleryActions['batchUploadToNodeImage']>) {
      return (await loadDeferredActions()).batchUploadToNodeImage(...args);
    },
    async batchFavorite(...args: Parameters<DeferredGalleryActions['batchFavorite']>) {
      return (await loadDeferredActions()).batchFavorite(...args);
    },
    async batchDelete(...args: Parameters<DeferredGalleryActions['batchDelete']>) {
      return (await loadDeferredActions()).batchDelete(...args);
    },
    async batchDownload(...args: Parameters<DeferredGalleryActions['batchDownload']>) {
      return (await loadDeferredActions()).batchDownload(...args);
    },
    async exportCollection(...args: Parameters<DeferredGalleryActions['exportCollection']>) {
      return (await loadDeferredActions()).exportCollection(...args);
    },
    async exportArchive(...args: Parameters<DeferredGalleryActions['exportArchive']>) {
      return (await loadDeferredActions()).exportArchive(...args);
    },
    async syncGallery(...args: Parameters<DeferredGalleryActions['syncGallery']>) {
      return (await loadDeferredActions()).syncGallery(...args);
    },
    async deleteAll(...args: Parameters<DeferredGalleryActions['deleteAll']>) {
      return (await loadDeferredActions()).deleteAll(...args);
    },
    async importArchive(...args: Parameters<DeferredGalleryActions['importArchive']>) {
      return (await loadDeferredActions()).importArchive(...args);
    },
    toggleFavorite,
    deleteImage,
    cancelPendingSingleDelete,
    cleanup
  };
}

export { createGalleryStore };
export const galleryStore = createGalleryStore();
