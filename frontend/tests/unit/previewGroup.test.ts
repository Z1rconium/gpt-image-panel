import { get } from 'svelte/store';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { apiFetch } from '$lib/api/client';
import { createGenerationSession } from '$lib/features/workspace/generationSession';
import { previewStore } from '$lib/stores/preview';
import {
  MAX_CONCURRENT_SUBMISSIONS,
  attachSubmissionJob,
  createPreviewGroup,
  createSubmission,
  sameJobSnapshot
} from '$lib/stores/previewGroup';
import { editSourceStore, type EditSourceState } from '$lib/stores/editSource';
import { initialPromptFormState, type PromptFormState } from '$lib/utils/promptFormTypes';
import type { GenerateJobStatus } from '$lib/api/types/jobs';

vi.mock('$lib/api/client', async (importOriginal) => ({
  ...(await importOriginal<typeof import('$lib/api/client')>()),
  apiFetch: vi.fn()
}));

const apiFetchMock = vi.mocked(apiFetch);

const form = (prompt: string, quantity = 1) => ({ ...initialPromptFormState, prompt, quantity });

type TrackCallbacks = {
  trackJob?: (jobId: string, meta?: { streaming?: boolean; status?: string }) => void;
};

function makePreviewSession(cb?: TrackCallbacks) {
  return createGenerationSession({
    preview: previewStore,
    jobs: {
      trackJob: (jobId, _onJob, _onErr, _onPreview, meta) => cb?.trackJob?.(jobId, meta),
      untrackJob: () => {},
      closeActiveJobSource: () => {},
      refreshIfFeedUnhealthy: async () => {},
      markHistoryStale: () => {}
    },
    onGalleryRefresh: () => {},
    onShowNewGalleryToast: () => {},
    isGalleryFirstPage: () => true
  });
}

function submitPreviewGenerate(f: PromptFormState, cb?: TrackCallbacks) {
  return makePreviewSession(cb).submitGenerate(f);
}

function submitPreviewEdit(
  f: PromptFormState,
  editSource: EditSourceState,
  cb?: TrackCallbacks
) {
  return makePreviewSession(cb).submitEdit(f, editSource);
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

const response = (jobId: string) => ({ job_id: jobId, status: 'queued' as const, stage: 'queued' as const, operation: 'generation' as const });

function job(jobId: string, overrides: Partial<GenerateJobStatus> = {}): GenerateJobStatus {
  return { job_id: jobId, status: 'running', n: 1, prompt: 'p', ...overrides };
}

beforeEach(() => {
  apiFetchMock.mockReset();
  previewStore.clearPreview();
});

describe('continuous generation submissions', () => {
  it.each(['running', 'success'] as const)('ignores a late %s snapshot and frames after tracking fails', async (status) => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 2), { trackJob: () => {} });
    const running = job('job-a', {
      n: 2,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    });
    previewStore.applyJob(running);
    previewStore.failJobTracking('job-a', 'tracking unavailable');
    const failed = get(previewStore);
    expect(failed.slots.map((slot) => slot.status)).toEqual(['success', 'failed']);
    expect(failed.loading).toBe(false);
    expect(failed.job).toBe(running);

    previewStore.applyPreviewEvent({
      job_id: 'job-a', unit_index: 1, partial_image_index: 0, sequence: 1,
      mime_type: 'image/png', data_url: 'data:late-frame'
    });
    expect(get(previewStore)).toBe(failed);
    const late = job('job-a', { n: 2, status });
    previewStore.applyJob(late);
    expect(get(previewStore)).toBe(failed);
    expect(failed.submissionErrors).toEqual([
      { id: expect.any(String), message: 'tracking unavailable', severity: 'error' }
    ]);

    // Explicitly opening the job starts a new lifecycle and can show new data.
    previewStore.openJob(late);
    expect(get(previewStore).job).toBe(late);
    expect(get(previewStore).submissionErrors).toEqual([]);
  });

  it('marks an unselected partially failed job as a warning and keeps its result reachable', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-ok') as never);
    await submitPreviewGenerate(form('ok'), { trackJob: () => {} });
    previewStore.applyJob(job('job-ok', {
      status: 'success',
      images: [{ image_id: 'ok', image_url: '/api/image/ok.png', filename: 'ok.png', unit_index: 0 }]
    }));
    apiFetchMock.mockResolvedValueOnce(response('job-partial') as never);
    await submitPreviewGenerate(form('partial', 2), { trackJob: () => {} });
    previewStore.applyJob(job('job-partial', {
      n: 2, status: 'partial_failure', error: 'one unit failed',
      images: [{ image_id: 'partial', image_url: '/api/image/partial.png', filename: 'partial.png', unit_index: 0 }]
    }));
    const view = get(previewStore);
    expect(view.selectedSlot?.jobId).toBe('job-ok');
    expect(view.submissionErrors).toEqual([
      { id: expect.any(String), message: 'one unit failed', severity: 'warning' }
    ]);
    expect(view.completedCount).toBe(2);
    expect(view.loading).toBe(false);
    previewStore.selectSlot(view.completedSlots[1].id);
    expect(get(previewStore).job?.status).toBe('partial_failure');
    expect(get(previewStore).error).toBe('one unit failed');
    expect(get(previewStore).submissionErrors).toEqual([]);
  });

  it('reserves slots synchronously and keeps three out-of-order responses in click order', async () => {
    const first = deferred<ReturnType<typeof response>>();
    const second = deferred<ReturnType<typeof response>>();
    const third = deferred<ReturnType<typeof response>>();
    apiFetchMock
      .mockReturnValueOnce(first.promise as never)
      .mockReturnValueOnce(second.promise as never)
      .mockReturnValueOnce(third.promise as never);

    const trackJob = vi.fn();
    const firstSubmit = submitPreviewGenerate(form('first', 2), { trackJob });
    const secondSubmit = submitPreviewGenerate(form('second', 2), { trackJob });
    const thirdSubmit = submitPreviewGenerate(form('third', 2), { trackJob });

    // Three independent POSTs, each with its own snapshot.
    expect(apiFetchMock).toHaveBeenCalledTimes(3);
    expect(apiFetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)).prompt)).toEqual(['first', 'second', 'third']);
    expect(get(previewStore).slots.map((slot) => slot.unitIndex)).toEqual([0, 1, 0, 1, 0, 1]);
    expect(get(previewStore).slots.every((slot) => slot.status === 'waiting')).toBe(true);

    third.resolve(response('job-c'));
    await thirdSubmit;
    second.resolve(response('job-b'));
    await secondSubmit;
    first.resolve(response('job-a'));
    await firstSubmit;

    expect(trackJob.mock.calls.map(([jobId]) => jobId)).toEqual(['job-c', 'job-b', 'job-a']);
    const slots = get(previewStore).slots;
    expect(slots.map((slot) => slot.jobId)).toEqual(['job-a', 'job-a', 'job-b', 'job-b', 'job-c', 'job-c']);
    expect(slots.map((slot) => slot.prompt)).toEqual(['first', 'first', 'second', 'second', 'third', 'third']);
  });

  it('keeps an existing final image selected while a new submission is pending', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'success',
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    const selectedBefore = get(previewStore).selectedSlot?.id;
    expect(selectedBefore).toBeTruthy();

    apiFetchMock.mockReturnValueOnce(new Promise(() => {}) as never);
    void submitPreviewGenerate(form('second'), { trackJob: () => {} });

    const view = get(previewStore);
    expect(view.hasFinalImage).toBe(true);
    expect(view.selectedSlot?.id).toBe(selectedBefore);
    expect(view.pendingSlots).toHaveLength(1);
    expect(view.selectedSlot?.prompt).toBe('first');
    expect(view.completedCount).toBe(1);
    expect(view.totalCount).toBe(2);
  });

  it('isolates a failed submission from another job that keeps streaming', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 2), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', { n: 2 }));

    apiFetchMock.mockRejectedValueOnce(new Error('rejected by upstream') as never);
    const failed = await submitPreviewGenerate(form('second'), { trackJob: () => {} });
    expect(failed).toBe(false);

    previewStore.applyJob(job('job-a', {
      n: 2,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }],
      unit_statuses: { '0': 'success', '1': 'running' }
    }));

    const view = get(previewStore);
    expect(view.completedCount).toBe(1);
    expect(view.slots.filter((slot) => slot.status === 'failed')).toHaveLength(1);
    // The first request reserved two slots; the second is still running.
    expect(view.slots.filter((slot) => slot.status === 'waiting')).toHaveLength(1);
    expect(view.selectedSlot?.image?.image_id).toBe('a-1');
  });

  it('never attaches a late POST response to a replacement group', async () => {
    const slow = deferred<ReturnType<typeof response>>();
    apiFetchMock.mockReturnValueOnce(slow.promise as never);
    const trackJob = vi.fn();
    const submit = submitPreviewGenerate(form('stale'), { trackJob });
    previewStore.clearPreview();
    slow.resolve(response('job-late'));
    expect(await submit).toBe(true);
    // The backend job is real, but it must not appear in the new group.
    expect(trackJob).not.toHaveBeenCalled();
    expect(get(previewStore).slots).toEqual([]);
  });

  it('turns terminal jobs into explicit slot states instead of spinning forever', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 3), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'partial_failure',
      n: 3,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }],
      unit_statuses: { '0': 'success', '1': 'upstream_error', '2': 'cancelled' }
    }));
    expect(get(previewStore).slots.map((slot) => slot.status)).toEqual(['success', 'failed', 'cancelled']);
    expect(get(previewStore).pendingSlots).toEqual([]);
  });

  it('stops a failed unit while the parent job is still running', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 3), { trackJob: () => {} });
    // n=3: success, failure, still generating. The failed unit must not keep
    // spinning just because the parent job is running.
    previewStore.applyJob(job('job-a', {
      status: 'running',
      n: 3,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }],
      unit_statuses: { '0': 'success', '1': 'upstream_error', '2': 'running' }
    }));
    const view = get(previewStore);
    expect(view.slots.map((slot) => slot.status)).toEqual(['success', 'failed', 'waiting']);
    expect(view.pendingSlots.map((slot) => slot.unitIndex)).toEqual([2]);
    expect(view.pendingCount).toBe(1);

    // A cancelled unit behaves the same way.
    previewStore.applyJob(job('job-a', {
      status: 'running',
      n: 3,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }],
      unit_statuses: { '0': 'success', '1': 'cancelled', '2': 'running' }
    }));
    expect(get(previewStore).slots.map((slot) => slot.status)).toEqual(['success', 'cancelled', 'waiting']);
    expect(get(previewStore).pendingCount).toBe(1);
  });

  it('keeps results the backend produced beyond the reserved count reachable', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 1), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'success',
      n: 1,
      images: [
        { image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 },
        { image_id: 'a-2', image_url: '/api/image/a-2.png', filename: 'a-2.png', unit_index: 1 }
      ]
    }));
    expect(get(previewStore).completedSlots.map((slot) => slot.image?.image_id)).toEqual(['a-1', 'a-2']);
  });

  it('keeps selection stable when a later image arrives', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first', 2), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      n: 2,
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    const firstSlot = get(previewStore).selectedSlot!;
    previewStore.selectSlot(firstSlot.id);
    previewStore.applyJob(job('job-a', {
      n: 2,
      status: 'success',
      images: [
        { image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 },
        { image_id: 'a-2', image_url: '/api/image/a-2.png', filename: 'a-2.png', unit_index: 1 }
      ]
    }));
    expect(get(previewStore).selectedSlot?.image?.image_id).toBe('a-1');
  });

  it('keeps each n=2 result in its own unit slot when the second unit finishes first', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('pair', 2), { trackJob: () => {} });

    // Unit 1 completes first: it must occupy slot 2, not the first free slot.
    previewStore.applyJob(job('job-a', {
      n: 2,
      images: [{ image_id: 'a-2', image_url: '/api/image/a-2.png', filename: 'a-2.png', unit_index: 1, result_index: 0 }],
      unit_statuses: { '0': 'running', '1': 'success' }
    }));
    let slots = get(previewStore).slots;
    expect(slots.map((slot) => slot.unitIndex)).toEqual([0, 1]);
    expect(slots.map((slot) => slot.image?.image_id ?? null)).toEqual([null, 'a-2']);
    expect(slots.map((slot) => slot.status)).toEqual(['waiting', 'success']);
    const secondUnitSlotId = slots[1].id;
    expect(get(previewStore).selectedSlot?.id).toBe(secondUnitSlotId);

    // Unit 0 completes later: slot 1 keeps its image and stays selected.
    previewStore.applyJob(job('job-a', {
      n: 2,
      status: 'success',
      images: [
        { image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0, result_index: 0 },
        { image_id: 'a-2', image_url: '/api/image/a-2.png', filename: 'a-2.png', unit_index: 1, result_index: 0 }
      ],
      unit_statuses: { '0': 'success', '1': 'success' }
    }));
    slots = get(previewStore).slots;
    expect(slots.map((slot) => slot.image?.image_id)).toEqual(['a-1', 'a-2']);
    expect(slots[1].id).toBe(secondUnitSlotId);
    expect(get(previewStore).selectedSlot?.image?.image_id).toBe('a-2');
  });

  it('identifies result slots by result_index, not response array position', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('pair', 2), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      n: 2,
      status: 'success',
      images: [
        { image_id: 'a-2', image_url: '/api/image/a-2.png', filename: 'a-2.png', unit_index: 1, result_index: 0 },
        { image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0, result_index: 0 }
      ]
    }));
    const slots = get(previewStore).slots;
    // Derived order is unit order, independent of the response array order.
    expect(slots.map((slot) => slot.unitIndex)).toEqual([0, 1]);
    expect(slots.map((slot) => slot.image?.image_id)).toEqual(['a-1', 'a-2']);
    expect(slots.map((slot) => slot.resultIndex)).toEqual([0, 0]);
    expect(new Set(slots.map((slot) => slot.id)).size).toBe(2);
  });

  it('keeps the first automatic selection when an earlier submission finishes later', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    apiFetchMock.mockResolvedValueOnce(response('job-b') as never);
    await submitPreviewGenerate(form('second'), { trackJob: () => {} });

    // B finishes first and becomes the main image.
    previewStore.applyJob(job('job-b', {
      status: 'success',
      prompt: 'second',
      images: [{ image_id: 'b-1', image_url: '/api/image/b-1.png', filename: 'b-1.png', unit_index: 0 }]
    }));
    expect(get(previewStore).selectedSlot?.image?.image_id).toBe('b-1');

    // A finishes later; the main image must not jump to it.
    previewStore.applyJob(job('job-a', {
      status: 'success',
      prompt: 'first',
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    const view = get(previewStore);
    expect(view.selectedSlot?.image?.image_id).toBe('b-1');
    expect(view.prompt).toBe('second');
    expect(view.completedSlots.map((slot) => slot.image?.image_id)).toEqual(['a-1', 'b-1']);
  });

  it('falls back to the first completed slot when the selected slot disappears', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'success',
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    previewStore.applyJob(job('job-a', {
      status: 'success',
      images: [{ image_id: 'a-1b', image_url: '/api/image/a-1b.png', filename: 'a-1b.png', unit_index: 0, result_index: 0 }]
    }));
    expect(get(previewStore).selectedSlot?.image?.image_id).toBe('a-1b');
  });

  it('reports metadata from the selected image\'s own job', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    apiFetchMock.mockResolvedValueOnce(response('job-b') as never);
    await submitPreviewGenerate(form('second'), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'success',
      model: 'gpt-image-2',
      prompt: 'first',
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    previewStore.applyJob(job('job-b', { model: 'gpt-image-1' }));
    const view = get(previewStore);
    expect(view.selectedSlot?.job?.job_id).toBe('job-a');
    expect(view.job?.model).toBe('gpt-image-2');
    expect(view.prompt).toBe('first');
  });

  it('rejects an invalid form without touching the current group', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    previewStore.applyJob(job('job-a', {
      status: 'success',
      images: [{ image_id: 'a-1', image_url: '/api/image/a-1.png', filename: 'a-1.png', unit_index: 0 }]
    }));
    apiFetchMock.mockClear();
    const ok = await submitPreviewGenerate(form('   '), { trackJob: () => {} });
    expect(ok).toBe(false);
    expect(apiFetchMock).not.toHaveBeenCalled();
    expect(get(previewStore).error).toBeTruthy();
    expect(get(previewStore).completedSlots).toHaveLength(1);
  });

  it('starts a fresh group when generating after an edit result', async () => {
    editSourceStore.addFiles([new File([new Uint8Array([1])], 'source.png', { type: 'image/png' })], () => {});
    apiFetchMock.mockResolvedValueOnce({ ...response('job-edit'), operation: 'edit' } as never);
    await submitPreviewEdit(
      form('edit prompt'),
      get(editSourceStore),
      { trackJob: () => {} }
    );
    previewStore.applyJob(job('job-edit', {
      status: 'success',
      operation: 'edit',
      images: [{ image_id: 'e-1', image_url: '/api/image/e-1.png', filename: 'e-1.png', unit_index: 0 }]
    }));
    expect(get(previewStore).completedSlots).toHaveLength(1);

    apiFetchMock.mockResolvedValueOnce(response('job-gen') as never);
    await submitPreviewGenerate(form('generation prompt'), { trackJob: () => {} });
    const view = get(previewStore);
    expect(view.slots).toHaveLength(1);
    expect(view.slots[0].jobId).toBe('job-gen');
    expect(view.compareSource).toBeNull();
  });

  it('opens a history job as its own group', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-a') as never);
    await submitPreviewGenerate(form('first'), { trackJob: () => {} });
    previewStore.openJob(job('job-history', {
      status: 'success',
      prompt: 'history prompt',
      images: [{ image_id: 'h-1', image_url: '/api/image/h-1.png', filename: 'h-1.png', unit_index: 0 }]
    }));
    const view = get(previewStore);
    expect(view.slots).toHaveLength(1);
    expect(view.selectedSlot?.jobId).toBe('job-history');
    expect(view.prompt).toBe('history prompt');
  });

  it('surfaces backend job failures on sibling submissions when another submission is selected', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-ok') as never);
    await submitPreviewGenerate(form('ok prompt'), { trackJob: () => {} });
    apiFetchMock.mockResolvedValueOnce(response('job-bad') as never);
    await submitPreviewGenerate(form('bad prompt'), { trackJob: () => {} });

    previewStore.applyJob(job('job-ok', {
      status: 'success',
      images: [{ image_id: 'ok-1', image_url: '/api/image/ok-1.png', filename: 'ok-1.png', unit_index: 0 }]
    }));
    previewStore.applyJob(job('job-bad', {
      status: 'error',
      error: 'upstream quota exceeded'
    }));

    const view = get(previewStore);
    expect(view.selectedSlot?.jobId).toBe('job-ok');
    expect(view.error).toBe('');
    expect(view.submissionErrors).toEqual([
      { id: expect.any(String), message: 'upstream quota exceeded', severity: 'error' }
    ]);
  });

  it('does not duplicate a single failed backend job into submissionErrors', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-only-bad') as never);
    await submitPreviewGenerate(form('only bad'), { trackJob: () => {} });
    previewStore.applyJob(job('job-only-bad', {
      status: 'error',
      error: 'single failure'
    }));

    const view = get(previewStore);
    expect(view.error).toBe('single failure');
    expect(view.submissionErrors).toEqual([]);
  });

  it('preserves complexity, frame options and safetyIdentifier on regenerate()', async () => {
    apiFetchMock.mockResolvedValue(response('job-regen') as never);
    const ok = await submitPreviewGenerate(
      {
        ...initialPromptFormState,
        model: 'gpt-image-2.6-flare',
        prompt: 'animated',
        outputFormat: 'gif',
        complexity: 'high',
        frameCount: 12,
        frameDurationMs: 150,
        safetyIdentifier: 'tenant-42'
      },
      { trackJob: () => {} }
    );
    expect(ok).toBe(true);

    const captured: unknown[] = [];
    previewStore.regenerate(
      (next) => captured.push(next),
      () => {},
      () => {}
    );
    expect(captured[0]).toMatchObject({
      complexity: 'high',
      frameCount: 12,
      frameDurationMs: 150,
      safetyIdentifier: 'tenant-42'
    });
  });

  it('provides a gallery comparison source for a masked gallery reference edit', async () => {
    editSourceStore.clear();
    editSourceStore.addGalleryReferences([
      {
        id: 'ref-1',
        imageId: 'gal-ref-1',
        filename: 'gal-ref-1.png',
        label: 'Ref One',
        previewUrl: '/api/image/gal-ref-1.png',
        previewLabel: 'Ref One',
        width: 8,
        height: 8
      }
    ]);
    editSourceStore.setMask({
      sourceId: 'ref-1',
      blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'image/png' }),
      width: 8,
      height: 8,
      coverage: 0.25,
      previewUrl: 'blob:mask-ref',
      origin: 'painted'
    });
    apiFetchMock.mockResolvedValueOnce({ ...response('job-ref-edit'), operation: 'edit' } as never);
    const ok = await submitPreviewEdit(form('masked ref edit'), get(editSourceStore), { trackJob: () => {} });
    expect(ok).toBe(true);
    expect(get(previewStore).compareSource).toEqual({
      kind: 'gallery',
      url: '/api/image/gal-ref-1.png',
      label: 'Ref One'
    });
    editSourceStore.clear();
  });

  it('uses static thumb_url for GIF slots and reuses cached slots across unrelated updates', async () => {
    apiFetchMock.mockResolvedValueOnce(response('job-gif-1') as never);
    await submitPreviewGenerate(form('gif anim'), { trackJob: () => {} });
    const firstJob = job('job-gif-1', {
      status: 'success',
      images: [{ image_id: 'g1', image_url: '/api/image/g1.gif', filename: 'g1.gif', unit_index: 0 }]
    });
    previewStore.applyJob(firstJob);
    const firstSlots = get(previewStore).slots;
    expect(firstSlots[0].image?.thumb_url).toBe('/api/thumb/g1.gif');

    // Identical job snapshot is ignored cleanly without replacing cached slot object.
    previewStore.applyJob(firstJob);
    expect(get(previewStore).slots).toBe(firstSlots);
    expect(sameJobSnapshot(firstJob, { ...firstJob })).toBe(true);
    expect(sameJobSnapshot(firstJob, { ...firstJob, stage: 'finalizing' })).toBe(false);

    // Second submission appends without rebuilding the unchanged first submission's slot object.
    apiFetchMock.mockResolvedValueOnce(response('job-gif-2') as never);
    await submitPreviewGenerate(form('second'), { trackJob: () => {} });
    expect(get(previewStore).slots[0]).toBe(firstSlots[0]);
  });

  it('caps concurrent in-flight submissions at MAX_CONCURRENT_SUBMISSIONS (8)', async () => {
    const trackJob = vi.fn();
    for (let i = 0; i < MAX_CONCURRENT_SUBMISSIONS; i += 1) {
      apiFetchMock.mockResolvedValueOnce(response(`job-cap-${i}`) as never);
      expect(await submitPreviewGenerate(form(`prompt-${i}`), { trackJob })).toBe(true);
    }
    expect(get(previewStore).activeSubmissionCount).toBe(MAX_CONCURRENT_SUBMISSIONS);
    expect(await submitPreviewGenerate(form('overflow'), { trackJob })).toBe(false);
    expect(get(previewStore).error).not.toBe('');
  });

  it('attachSubmissionJob attaches jobId and accepted status to the matching submission only', () => {
    const group = {
      ...createPreviewGroup('g1'),
      submissions: [
        createSubmission({ id: 'sub-1', operation: 'generation', prompt: 'first', expectedUnits: 1 }),
        createSubmission({ id: 'sub-2', operation: 'generation', prompt: 'second', expectedUnits: 1 })
      ]
    };
    const attachedJob = job('job-2', { status: 'queued' });
    const updated = attachSubmissionJob(group, 'sub-2', 'job-2', attachedJob);
    expect(updated.submissions[0]).toBe(group.submissions[0]);
    expect(updated.submissions[1]).toMatchObject({
      id: 'sub-2',
      jobId: 'job-2',
      job: attachedJob,
      submitStatus: 'accepted',
      error: ''
    });
    expect(attachSubmissionJob(updated, 'missing', 'job-x', attachedJob)).toBe(updated);
  });

  it('sameJobSnapshot checks preview-specific fields (streaming, mask/markup, unit_statuses, unit_index/result_index)', () => {
    const base = job('job-snap', {
      streaming: true,
      mask_applied: true,
      markup_applied: false,
      unit_statuses: { '0': 'running' },
      images: [{ image_id: 'i1', image_url: '/api/image/i1.png', filename: 'i1.png', unit_index: 0, result_index: 0 }]
    });
    expect(sameJobSnapshot(base, { ...base })).toBe(true);
    expect(sameJobSnapshot(base, { ...base, streaming: false })).toBe(false);
    expect(sameJobSnapshot(base, { ...base, mask_applied: false })).toBe(false);
    expect(sameJobSnapshot(base, { ...base, markup_applied: true })).toBe(false);
    expect(sameJobSnapshot(base, { ...base, unit_statuses: { '0': 'success' } })).toBe(false);
    expect(sameJobSnapshot(job('job-snap'), job('job-snap', { unit_statuses: {} }))).toBe(false);
    expect(sameJobSnapshot(base, {
      ...base,
      images: [{ ...base.images![0], unit_index: 1 }]
    })).toBe(false);
    expect(sameJobSnapshot(base, {
      ...base,
      images: [{ ...base.images![0], result_index: 1 }]
    })).toBe(false);
    // List-only metadata fields do not invalidate preview snapshot equality.
    expect(sameJobSnapshot(base, { ...base, stage_timings: { total: 123 }, model: 'other-model' })).toBe(true);
  });
});
