import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import type { GenerateJobStatus, GeneratePreviewEvent } from '$lib/api/types/jobs';
import type { EventHandlers } from '$lib/api/events';
import { ApiError } from '$lib/api/client';

const api = vi.hoisted(() => ({ apiFetch: vi.fn(), openJsonEventSource: vi.fn(), observeJobStatusChange: vi.fn() }));
vi.mock('$lib/api/client', async (original) => ({ ...await original<typeof import('$lib/api/client')>(), apiFetch: api.apiFetch }));
vi.mock('$lib/api/events', () => ({ openJsonEventSource: api.openJsonEventSource }));
vi.mock('$lib/utils/completionNotifications', () => ({ observeJobStatusChange: api.observeJobStatusChange }));

type Stream = {
  url: string;
  handlers: EventHandlers<GenerateJobStatus[] | GenerateJobStatus | GeneratePreviewEvent>;
  close: ReturnType<typeof vi.fn>;
  onopen: (() => void) | null;
};
class Page extends EventTarget {
  visibilityState = 'visible';
  show(visibility: string) {
    this.visibilityState = visibility;
    this.dispatchEvent(new Event('visibilitychange'));
  }
}
let page: Page;
let streams: Stream[];
let jobsStore: typeof import('$lib/stores/jobs')['jobsStore'];
function job(id: string, extra: Partial<GenerateJobStatus> = {}): GenerateJobStatus {
  return { job_id: id, status: 'running', updated_at: '2026-10-13T00:00:00', ...extra };
}
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}
function emit(stream: Stream, event: string, data: GenerateJobStatus[] | GenerateJobStatus | GeneratePreviewEvent) {
  stream.handlers.onEvent({ event, data, lastEventId: 0 });
}

beforeEach(async () => {
  vi.resetModules();
  vi.useFakeTimers();
  page = new Page();
  vi.stubGlobal('document', page);
  streams = [];
  for (const mock of Object.values(api)) mock.mockReset();
  api.apiFetch.mockResolvedValue([]);
  api.openJsonEventSource.mockImplementation((url: string, handlers: Stream['handlers']) => {
    const stream: Stream = { url, handlers, close: vi.fn(), onopen: null };
    streams.push(stream);
    return stream as unknown as EventSource;
  });
  ({ jobsStore } = await import('$lib/stores/jobs'));
});
afterEach(() => {
  jobsStore.cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('global jobs feed lifecycle', () => {
  it('ignores a list response after cleanup, including notification observations', async () => {
    const slow = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(slow.promise);
    const loading = jobsStore.loadJobs();
    jobsStore.cleanup();
    slow.resolve([job('late')]);
    await loading;
    expect(get(jobsStore).jobs).toEqual([]);
    expect(api.observeJobStatusChange).not.toHaveBeenCalled();
  });

  it('ignores a list response from the lifecycle before a replacement source', async () => {
    const slow = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(slow.promise);
    const loading = jobsStore.loadJobs();
    jobsStore.startJobsEvents();
    slow.resolve([job('old-list')]);
    await loading;
    expect(get(jobsStore).jobs).toEqual([]);
  });

  it('keeps the newer of two list requests regardless of their completion order', async () => {
    const slow = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(slow.promise).mockResolvedValueOnce([job('new')]);
    const older = jobsStore.loadJobs();
    await jobsStore.loadJobs();
    slow.resolve([job('old')]);
    await older;
    expect(get(jobsStore).jobs.map((value) => value.job_id)).toEqual(['new']);
  });

  it('does not let an HTTP snapshot replace an SSE snapshot accepted while it was loading', async () => {
    jobsStore.startJobsEvents();
    const slow = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(slow.promise);
    const loading = jobsStore.loadJobs();
    emit(streams[0], 'jobs', [job('live')]);
    slow.resolve([job('old-list')]);
    await loading;
    expect(get(jobsStore).jobs.map((value) => value.job_id)).toEqual(['live']);
  });

  it('does not replay a late list status after a current single-job terminal event', async () => {
    const update = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('tracked', update, vi.fn(), undefined, { streaming: true, status: 'running' });
    const slow = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(slow.promise);
    const loading = jobsStore.loadJobs();
    const completed = job('tracked', { status: 'success' });
    emit(streams[0], 'job', completed);
    await vi.advanceTimersByTimeAsync(0);
    slow.resolve([job('tracked')]);
    await loading;
    expect(update).toHaveBeenCalledExactlyOnceWith(completed);
    expect(api.observeJobStatusChange).not.toHaveBeenCalledWith(job('tracked'));
    expect(streams[1].close).toHaveBeenCalledTimes(1);
    expect(get(jobsStore).jobs).toEqual([]);
  });

  it('drops every callback from a replaced source without marking it healthy or polling', async () => {
    jobsStore.startJobsEvents();
    const stale = streams[0];
    jobsStore.startJobsEvents();
    stale.onopen?.();
    await jobsStore.refreshIfFeedUnhealthy();
    expect(api.apiFetch).toHaveBeenCalledTimes(1);
    api.apiFetch.mockClear();
    emit(stale, 'jobs', [job('stale')]);
    emit(stale, 'job', job('stale-completion', { status: 'success' }));
    expect(get(jobsStore).jobs).toEqual([]);
    expect(api.observeJobStatusChange).not.toHaveBeenCalled();
    stale.handlers.onNetworkError?.(new Event('error'));
    stale.handlers.onError?.();
    await vi.advanceTimersByTimeAsync(10000);
    expect(api.apiFetch).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
    emit(streams[1], 'jobs', [job('current')]);
    expect(get(jobsStore).jobs[0].job_id).toBe('current');
    await jobsStore.refreshIfFeedUnhealthy();
    expect(api.apiFetch).not.toHaveBeenCalled();
  });

  it('drops every callback after cleanup without restarting resources', async () => {
    jobsStore.startJobsEvents();
    const stale = streams[0];
    jobsStore.cleanup();
    jobsStore.cleanup();
    stale.onopen?.();
    emit(stale, 'jobs', [job('stale')]);
    emit(stale, 'job', job('stale', { status: 'success' }));
    stale.handlers.onNetworkError?.(new Event('error'));
    stale.handlers.onError?.();
    page.show('visible');
    await vi.advanceTimersByTimeAsync(10000);
    expect(stale.close).toHaveBeenCalledTimes(1);
    expect(get(jobsStore).jobs).toEqual([]);
    expect(api.observeJobStatusChange).not.toHaveBeenCalled();
    expect(api.apiFetch).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('restores one visibility listener after cleanup and load/start reuse', async () => {
    jobsStore.startJobsEvents();
    jobsStore.cleanup();
    await jobsStore.loadJobs();
    jobsStore.startJobsEvents();
    jobsStore.startJobsEvents();
    api.apiFetch.mockClear();
    page.show('hidden');
    page.show('visible');
    await vi.advanceTimersByTimeAsync(0);
    expect(api.apiFetch).toHaveBeenCalledTimes(1);
  });

  it('polls only while visible and unhealthy, then stops on current-source open/events', async () => {
    jobsStore.startJobsEvents();
    page.show('hidden');
    streams[0].handlers.onNetworkError?.(new Event('error'));
    streams[0].handlers.onError?.();
    await vi.advanceTimersByTimeAsync(10000);
    expect(api.apiFetch).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(1);
    page.show('visible');
    await vi.advanceTimersByTimeAsync(5000);
    expect(api.apiFetch).toHaveBeenCalledTimes(2);
    streams[0].onopen?.();
    await vi.advanceTimersByTimeAsync(10000);
    expect(api.apiFetch).toHaveBeenCalledTimes(2);
    streams[0].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(0);
    emit(streams[0], 'jobs', [job('live')]);
    api.apiFetch.mockClear();
    await vi.advanceTimersByTimeAsync(10000);
    expect(api.apiFetch).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('keeps an old poll finally from unlocking a new lifecycle poll', async () => {
    const old = deferred<GenerateJobStatus[]>();
    const current = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise);
    jobsStore.startJobsEvents();
    streams[0].handlers.onNetworkError?.(new Event('error'));
    jobsStore.cleanup();
    jobsStore.startJobsEvents();
    streams[1].handlers.onNetworkError?.(new Event('error'));
    expect(api.apiFetch).toHaveBeenCalledTimes(2);
    old.resolve([job('old')]);
    await vi.advanceTimersByTimeAsync(5000);
    expect(api.apiFetch).toHaveBeenCalledTimes(2);
    current.resolve([job('current')]);
    await vi.advanceTimersByTimeAsync(0);
    expect(get(jobsStore).jobs[0].job_id).toBe('current');
  });

  it('preserves list equality, selection pruning, and observing each accepted status', async () => {
    api.apiFetch.mockResolvedValue([job('a'), job('b')]);
    await jobsStore.loadJobs();
    jobsStore.toggleAll();
    const previous = get(jobsStore);
    await jobsStore.loadJobs();
    expect(get(jobsStore)).toBe(previous);
    expect(api.observeJobStatusChange).toHaveBeenCalledTimes(4);
    api.apiFetch.mockResolvedValue([job('b')]);
    await jobsStore.loadJobs();
    expect([...get(jobsStore).selectedIds]).toEqual(['b']);
  });

  it('keeps tracked preview events and terminal updates alongside global notifications', async () => {
    const update = vi.fn().mockResolvedValue(undefined);
    const preview = vi.fn();
    jobsStore.startJobsEvents();
    jobsStore.trackJob('tracked', update, vi.fn(), preview, { streaming: true, status: 'running' });
    const partial: GeneratePreviewEvent = { job_id: 'tracked', unit_index: 0, partial_image_index: 0, sequence: 1, mime_type: 'image/png', data_url: 'data:partial' };
    emit(streams[1], 'preview', partial);
    expect(preview).toHaveBeenCalledWith(partial);
    emit(streams[0], 'job', job('other', { status: 'success' }));
    expect(update).not.toHaveBeenCalled();
    expect(api.observeJobStatusChange).toHaveBeenCalledWith(job('other', { status: 'success' }));
    emit(streams[0], 'jobs', [job('tracked')]);
    expect(update).toHaveBeenCalledWith(job('tracked'));
    emit(streams[1], 'job', job('tracked', { status: 'success' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(streams[1].close).toHaveBeenCalledTimes(1);
    emit(streams[1], 'preview', partial);
    expect(preview).toHaveBeenCalledTimes(1);
  });

  it('tracks several jobs at once without closing the earlier stream', async () => {
    const first = vi.fn().mockResolvedValue(undefined);
    const second = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', first, vi.fn(), undefined, { streaming: true, status: 'running' });
    jobsStore.trackJob('job-b', second, vi.fn(), undefined, { streaming: true, status: 'running' });
    expect(streams.map((stream) => stream.url)).toEqual([
      '/api/generate/jobs/events',
      '/api/generate/job-a/events',
      '/api/generate/job-b/events'
    ]);
    expect(streams[1].close).not.toHaveBeenCalled();

    emit(streams[1], 'job', job('job-a', { status: 'success' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(first).toHaveBeenCalledWith(job('job-a', { status: 'success' }));
    expect(second).not.toHaveBeenCalled();
    // Only the finished job's own source is released.
    expect(streams[1].close).toHaveBeenCalledTimes(1);
    expect(streams[2].close).not.toHaveBeenCalled();

    emit(streams[2], 'job', job('job-b', { status: 'success' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(second).toHaveBeenCalledWith(job('job-b', { status: 'success' }));
    expect(streams[2].close).toHaveBeenCalledTimes(1);
  });

  it('routes global feed events to every tracked job and ignores untracked ones', async () => {
    const first = vi.fn().mockResolvedValue(undefined);
    const second = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    // An already-open feed: its events are not an unhealthy -> healthy recovery.
    streams[0].onopen?.();
    jobsStore.trackJob('job-a', first, vi.fn());
    jobsStore.trackJob('job-b', second, vi.fn());
    emit(streams[0], 'job', job('job-a', { status: 'running', stage: 'waiting_for_api' }));
    emit(streams[0], 'job', job('job-b', { status: 'running', stage: 'waiting_for_api' }));
    emit(streams[0], 'job', job('untracked', { status: 'running' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(first).toHaveBeenCalledTimes(1);
    expect(second).toHaveBeenCalledTimes(1);
    expect(first).toHaveBeenCalledWith(job('job-a', { status: 'running', stage: 'waiting_for_api' }));
  });

  it('de-duplicates repeated tracking of the same job and keeps its handlers', async () => {
    const first = vi.fn().mockResolvedValue(undefined);
    const replacement = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', first, vi.fn(), undefined, { streaming: true, status: 'running' });
    jobsStore.trackJob('job-a', replacement, vi.fn(), undefined, { streaming: true, status: 'running' });
    expect(streams).toHaveLength(2);
    emit(streams[1], 'job', job('job-a', { status: 'running' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(first).not.toHaveBeenCalled();
    expect(replacement).toHaveBeenCalledTimes(1);
  });

  it('releases every tracker on cleanup and ignores their late callbacks', async () => {
    const update = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', update, vi.fn(), undefined, { streaming: true, status: 'running' });
    jobsStore.trackJob('job-b', update, vi.fn(), undefined, { streaming: true, status: 'running' });
    const [feed, first, second] = streams;
    jobsStore.cleanup();
    emit(first, 'job', job('job-a', { status: 'success' }));
    emit(second, 'job', job('job-b', { status: 'success' }));
    emit(feed, 'job', job('job-a', { status: 'success' }));
    await vi.advanceTimersByTimeAsync(10000);
    expect(update).not.toHaveBeenCalled();
    expect(first.close).toHaveBeenCalledTimes(1);
    expect(second.close).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('keeps a released job from being revived by its own late poll', async () => {
    const update = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', update, vi.fn(), undefined, { streaming: true, status: 'running' });
    const slow = deferred<GenerateJobStatus>();
    api.apiFetch.mockReturnValueOnce(slow.promise);
    streams[1].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(0);
    expect(api.apiFetch).toHaveBeenCalledTimes(1);
    jobsStore.untrackJob('job-a');
    slow.resolve(job('job-a', { status: 'success' }));
    await vi.advanceTimersByTimeAsync(0);
    expect(update).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('falls back to per-job polling only for the job whose stream dropped', async () => {
    const first = vi.fn().mockResolvedValue(undefined);
    const second = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', first, vi.fn(), undefined, { streaming: true, status: 'running' });
    jobsStore.trackJob('job-b', second, vi.fn(), undefined, { streaming: true, status: 'running' });
    api.apiFetch.mockImplementation((url: string) =>
      Promise.resolve(url === '/api/generate/job-a' ? job('job-a', { status: 'success' }) : job('job-b'))
    );
    streams[1].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(0);
    expect(api.apiFetch.mock.calls.map(([url]) => url)).toEqual(['/api/generate/job-a']);
    expect(first).toHaveBeenCalledTimes(1);
    expect(second).not.toHaveBeenCalled();
    expect(streams[2].close).not.toHaveBeenCalled();
  });

  it('reports a permanent tracking error to that job only', async () => {
    const firstError = vi.fn();
    const secondError = vi.fn();
    jobsStore.startJobsEvents();
    jobsStore.trackJob('job-a', vi.fn().mockResolvedValue(undefined), firstError, vi.fn(), { streaming: true, status: 'running' });
    jobsStore.trackJob('job-b', vi.fn().mockResolvedValue(undefined), secondError, vi.fn(), { streaming: true, status: 'running' });
    api.apiFetch.mockRejectedValueOnce(new ApiError('gone', 404, null));
    streams[1].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(0);
    expect(firstError).toHaveBeenCalledWith('gone');
    expect(secondError).not.toHaveBeenCalled();
    expect(streams[2].close).not.toHaveBeenCalled();
  });

  it('restores tracked fallback polling on visibility after cleanup and reuse', async () => {
    jobsStore.cleanup();
    page.show('hidden');
    const update = vi.fn().mockResolvedValue(undefined);
    jobsStore.trackJob('tracked', update, vi.fn(), undefined, { streaming: true, status: 'running' });
    streams[0].handlers.onNetworkError?.(new Event('error'));
    expect(api.apiFetch).not.toHaveBeenCalled();
    api.apiFetch.mockImplementation((url: string) => Promise.resolve(url === '/api/generate/jobs' ? [] : job('tracked')));
    page.show('visible');
    await vi.advanceTimersByTimeAsync(0);
    expect(update).toHaveBeenCalledWith(job('tracked'));
    expect(api.apiFetch.mock.calls.map(([url]) => url)).toEqual(['/api/generate/jobs', '/api/generate/tracked']);
  });

  it('keeps paginated history deduplication, stale refresh and cleanup guards', async () => {
    const firstPage = Array.from({ length: 50 }, (_, index) => job(String(index)));
    api.apiFetch.mockResolvedValueOnce(firstPage).mockResolvedValueOnce([job('49'), job('50')]);
    await jobsStore.loadJobHistory();
    await jobsStore.loadMoreJobHistory();
    expect(get(jobsStore).historyJobs).toHaveLength(51);
    expect(api.apiFetch.mock.calls[1][0]).toContain('before_job_id=49');
    jobsStore.markHistoryStale();
    api.apiFetch.mockResolvedValueOnce([job('failed', { status: 'upstream_error' })]);
    await jobsStore.setHistoryFailedOnly(true);
    expect(api.apiFetch.mock.calls[2][0]).toContain('failed_only=true');
    expect(get(jobsStore)).toMatchObject({ historyFailedOnly: true, historyNeedsRefresh: false });
    const pending = deferred<GenerateJobStatus[]>();
    api.apiFetch.mockReturnValueOnce(pending.promise);
    const history = jobsStore.loadJobHistory();
    jobsStore.cleanup();
    pending.resolve([job('stale-history')]);
    await history;
    expect(get(jobsStore).historyJobs.map((value) => value.job_id)).toEqual(['failed']);
  });

  it('keeps non-streaming and queued streaming jobs off per-job SSE until streaming runs', async () => {
    const nonStream = vi.fn().mockResolvedValue(undefined);
    const queuedStream = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    // Feed is marked healthy so non-streaming job relies on feed instead of opening per-job SSE or polling.
    streams[0].onopen?.();
    jobsStore.trackJob('job-nonstream', nonStream, vi.fn(), undefined, { streaming: false, status: 'running' });
    jobsStore.trackJob('job-queued', queuedStream, vi.fn(), undefined, { streaming: true, status: 'queued' });
    expect(streams).toHaveLength(1);

    // Promoting the queued streaming job to running via global feed opens its per-job SSE stream.
    emit(streams[0], 'job', job('job-queued', { status: 'running', streaming: true }));
    await vi.advanceTimersByTimeAsync(0);
    expect(streams).toHaveLength(2);
    expect(streams[1].url).toBe('/api/generate/job-queued/events');

    // Feed dropping triggers fallback poll for non-streaming job without creating per-job EventSource.
    api.apiFetch.mockImplementation((url: string) =>
      Promise.resolve(url === '/api/generate/job-nonstream' ? job('job-nonstream', { status: 'success' }) : job('job-queued'))
    );
    streams[0].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(1200);
    expect(api.apiFetch.mock.calls.map(([url]) => url)).toContain('/api/generate/job-nonstream');
    expect(nonStream).toHaveBeenCalledWith(job('job-nonstream', { status: 'success' }));
  });

  it('caps concurrently tracked jobs at 8', () => {
    jobsStore.startJobsEvents();
    for (let i = 1; i <= 10; i += 1) {
      jobsStore.trackJob(`job-${i}`, vi.fn().mockResolvedValue(undefined), vi.fn(), undefined, {
        streaming: true,
        status: 'running'
      });
    }
    // 1 global feed + at most 8 active per-job streams.
    expect(streams).toHaveLength(9);
    expect(streams.slice(1).map((stream) => stream.url)).toEqual(
      Array.from({ length: 8 }, (_, idx) => `/api/generate/job-${idx + 1}/events`)
    );
  });
  it('reports the tracking cap to the rejected job instead of dropping it silently', () => {
    jobsStore.startJobsEvents();
    for (let i = 1; i <= 8; i += 1) {
      jobsStore.trackJob(`job-${i}`, vi.fn().mockResolvedValue(undefined), vi.fn(), undefined, {
        streaming: true,
        status: 'running'
      });
    }
    const onError = vi.fn();
    jobsStore.trackJob('job-9', vi.fn().mockResolvedValue(undefined), onError, undefined, {
      streaming: true,
      status: 'running'
    });
    expect(onError).toHaveBeenCalledTimes(1);
    expect(onError.mock.calls[0][0]).toEqual(expect.any(String));
    expect(streams.some((stream) => stream.url === '/api/generate/job-9/events')).toBe(false);
  });

  it('confirms a feed-backed job with one poll when the global feed recovers', async () => {
    const onJob = vi.fn().mockResolvedValue(undefined);
    jobsStore.startJobsEvents();
    streams[0].onopen?.();
    jobsStore.trackJob('job-gap', onJob, vi.fn(), undefined, { streaming: false, status: 'running' });
    streams[0].handlers.onNetworkError?.(new Event('error'));
    await vi.advanceTimersByTimeAsync(0);
    api.apiFetch.mockClear();

    // The job finished during the outage; the reconnect snapshot only lists active jobs.
    api.apiFetch.mockResolvedValue(job('job-gap', { status: 'success' }));
    streams[0].onopen?.();
    await vi.advanceTimersByTimeAsync(0);

    expect(api.apiFetch.mock.calls.map(([url]) => url)).toEqual(['/api/generate/job-gap']);
    expect(onJob).toHaveBeenCalledWith(job('job-gap', { status: 'success' }));
    // Ordinary feed events after recovery do not poll again.
    api.apiFetch.mockClear();
    emit(streams[0], 'jobs', []);
    await vi.advanceTimersByTimeAsync(5000);
    expect(api.apiFetch).not.toHaveBeenCalled();
  });

  it('sameJob checks list-specific fields (operation, prompt, size, model, stage_timings, image dimensions)', async () => {
    const { sameJob } = await import('$lib/stores/jobsState');
    const base = job('job-eq', {
      operation: 'generation',
      prompt: 'p1',
      size: '1024x1024',
      model: 'gpt-image-1.5',
      stage_timings: { upstream: 120 },
      images: [{ image_id: 'i1', image_url: '/api/image/i1.png', filename: 'i1.png', image_width: 1024, image_height: 1024 }]
    });
    expect(sameJob(base, { ...base })).toBe(true);
    expect(sameJob(base, { ...base, operation: 'edit' })).toBe(false);
    expect(sameJob(base, { ...base, prompt: 'p2' })).toBe(false);
    expect(sameJob(base, { ...base, size: '512x512' })).toBe(false);
    expect(sameJob(base, { ...base, model: 'gpt-image-2.6' })).toBe(false);
    expect(sameJob(base, { ...base, stage_timings: { upstream: 200 } })).toBe(false);
    expect(sameJob(job('job-eq'), job('job-eq', { stage_timings: {} }))).toBe(true);
    expect(sameJob(base, {
      ...base,
      images: [{ ...base.images![0], image_width: 512 }]
    })).toBe(false);
    expect(sameJob(base, {
      ...base,
      images: [{ ...base.images![0], image_height: 512 }]
    })).toBe(false);
  });
});
