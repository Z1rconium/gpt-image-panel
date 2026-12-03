import { get } from 'svelte/store';
import { EDITS_ENDPOINT, editFromGalleryUrl, fetchGenerateJob, postEditJob, postGenerateJob } from '$lib/api/jobs';
import type { GenerateRequestBody } from '$lib/api/types/generation';
import type { GenerateJobResponse, GenerateJobStatus, GeneratePreviewEvent } from '$lib/api/types/jobs';
import { t } from '$lib/i18n';
import {
  editSourceCount,
  galleryPrimarySource,
  galleryReferenceSources,
  uploadSources,
  type EditSourceState
} from '$lib/stores/editSource';
import type {
  StartedEditSubmission,
  StartedGenerateSubmission,
  SubmitOptions
} from '$lib/stores/preview';
import { isActiveJobStatus } from '$lib/utils/jobs';
import type { PromptFormState } from '$lib/utils/promptFormTypes';

const MAX_HANDLED_TERMINAL_JOBS = 200;
const GALLERY_REFRESH_DEBOUNCE_MS = 350;

export type GenerationTransport = {
  postGenerate: (body: GenerateRequestBody) => Promise<GenerateJobResponse>;
  postEdit: (endpoint: string, formData: FormData) => Promise<GenerateJobResponse>;
  getJob: (jobId: string) => Promise<GenerateJobStatus>;
};

export const defaultGenerationTransport: GenerationTransport = {
  postGenerate: postGenerateJob,
  postEdit: postEditJob,
  getJob: (jobId) => fetchGenerateJob(jobId, 'opening completed task')
};

export type GenerationSessionPreview = {
  openJob: (job: GenerateJobStatus) => void;
  applyJob: (job: GenerateJobStatus) => void;
  applyPreviewEvent: (event: GeneratePreviewEvent) => void;
  failJobTracking: (jobId: string, message: string) => void;
  beginGenerateSubmission: (form: PromptFormState, options?: SubmitOptions) => StartedGenerateSubmission | null;
  beginEditSubmission: (
    form: PromptFormState,
    editSource: EditSourceState,
    options?: SubmitOptions
  ) => StartedEditSubmission | null;
  completeSubmission: (
    submissionId: string,
    epoch: number,
    response: GenerateJobResponse,
    body: GenerateRequestBody
  ) => boolean;
  failSubmissionById: (submissionId: string, epoch: number, message: string) => boolean;
  clearPreview: () => void;
};

export type GenerationSessionJobs = {
  trackJob: (
    jobId: string,
    updatePreviewFromJob: (job: GenerateJobStatus) => void | Promise<void>,
    setPreviewError: (message: string) => void,
    onPreview?: (event: GeneratePreviewEvent) => void,
    options?: { streaming?: boolean; status?: string }
  ) => void;
  untrackJob: (jobId: string) => void;
  closeActiveJobSource: () => void;
  refreshIfFeedUnhealthy: () => Promise<void>;
  markHistoryStale: () => void;
};

export type CreateGenerationSessionOptions = {
  preview: GenerationSessionPreview;
  jobs: GenerationSessionJobs;
  onGalleryRefresh: () => void | Promise<void>;
  onShowNewGalleryToast: () => void;
  isGalleryFirstPage: () => boolean;
  transport?: Partial<GenerationTransport>;
  galleryRefreshDebounceMs?: number;
};

/**
 * Coordinates workspace generation/edit submission, job tracking, terminal
 * side-effects (history invalidation and debounced gallery refresh), and job
 * reopening outside Svelte components.
 */
export function createGenerationSession({
  preview,
  jobs,
  onGalleryRefresh,
  onShowNewGalleryToast,
  isGalleryFirstPage,
  transport,
  galleryRefreshDebounceMs = GALLERY_REFRESH_DEBOUNCE_MS
}: CreateGenerationSessionOptions) {
  const resolvedTransport: GenerationTransport = {
    ...defaultGenerationTransport,
    ...transport
  };
  const handledTerminalJobIds = new Set<string>();
  let gallerySuccessRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;
  let openJobSeq = 0;

  function scheduleGalleryRefresh() {
    if (disposed) return;
    if (gallerySuccessRefreshTimer) clearTimeout(gallerySuccessRefreshTimer);
    gallerySuccessRefreshTimer = setTimeout(() => {
      gallerySuccessRefreshTimer = null;
      if (disposed) return;
      if (!isGalleryFirstPage()) {
        onShowNewGalleryToast();
        return;
      }
      void onGalleryRefresh();
    }, galleryRefreshDebounceMs);
  }

  function recordTerminalJob(jobId: string): boolean {
    if (handledTerminalJobIds.has(jobId)) return false;
    handledTerminalJobIds.add(jobId);
    if (handledTerminalJobIds.size > MAX_HANDLED_TERMINAL_JOBS) {
      const oldestJobId = handledTerminalJobIds.values().next().value;
      if (oldestJobId) handledTerminalJobIds.delete(oldestJobId);
    }
    return true;
  }

  function updatePreviewFromJob(job: GenerateJobStatus) {
    if (disposed) return;
    // Only the owning submission changes; every other job keeps its slots.
    preview.applyJob(job);
    if (!isActiveJobStatus(job.status)) {
      if (!recordTerminalJob(job.job_id)) return;
      void jobs.refreshIfFeedUnhealthy();
      jobs.markHistoryStale();
      if (job.status === 'success' || job.status === 'partial_failure') {
        scheduleGalleryRefresh();
      }
    }
  }

  function trackJob(jobId: string, meta?: { streaming?: boolean; status?: string }) {
    if (disposed) return;
    jobs.trackJob(
      jobId,
      (job) => updatePreviewFromJob(job),
      (message) => preview.failJobTracking(jobId, message),
      preview.applyPreviewEvent,
      meta
    );
  }

  async function submitAndTrack(
    submissionId: string,
    epoch: number,
    body: GenerateRequestBody,
    send: () => Promise<GenerateJobResponse>
  ): Promise<boolean> {
    try {
      const response = await send();
      if (disposed || !preview.completeSubmission(submissionId, epoch, response, body)) {
        return true;
      }
      trackJob(response.job_id, {
        streaming: Boolean(body.stream),
        status: response.status || 'queued'
      });
      await jobs.refreshIfFeedUnhealthy();
      return true;
    } catch (error) {
      if (disposed) return false;
      const message = error instanceof Error ? error.message : get(t).messages.requestFailed;
      preview.failSubmissionById(submissionId, epoch, message);
      return false;
    }
  }

  async function submitGenerate(form: PromptFormState, options?: SubmitOptions): Promise<boolean> {
    if (disposed) return false;
    const started = preview.beginGenerateSubmission(form, options);
    if (!started) return false;
    if (started.replacedGroup) jobs.closeActiveJobSource();
    return submitAndTrack(started.submissionId, started.epoch, started.body, () =>
      resolvedTransport.postGenerate(started.body)
    );
  }

  async function submitEdit(
    form: PromptFormState,
    editSource: EditSourceState,
    options?: SubmitOptions
  ): Promise<boolean> {
    if (disposed) return false;
    const started = preview.beginEditSubmission(form, editSource, options);
    if (!started) return false;
    started.replacedJobIds.forEach((jobId) => jobs.untrackJob(jobId));

    const formData = new FormData();
    Object.entries(started.body).forEach(([key, value]) => {
      if (key === 'api_path') return;
      if (value !== null && value !== undefined && value !== '') {
        formData.append(key, String(value));
      }
    });

    const sourceCount = editSourceCount(editSource);
    const galleryPrimary = galleryPrimarySource(editSource);
    const endpoint = galleryPrimary ? editFromGalleryUrl(galleryPrimary.imageId) : EDITS_ENDPOINT;
    const uploadFieldName = sourceCount > 1 ? 'image[]' : 'image';
    uploadSources(editSource).forEach((source) => {
      formData.append(uploadFieldName, source.file, source.file.name);
    });
    galleryReferenceSources(editSource).forEach((ref) => {
      formData.append('reference_image_id', ref.imageId);
    });
    if (editSource.markup) formData.append('markup', editSource.markup.blob, 'markup.png');
    if (editSource.mask) {
      formData.append('mask', editSource.mask.blob, 'mask.png');
      formData.append('paste_back', String(form.pasteBack));
    }

    return submitAndTrack(started.submissionId, started.epoch, started.body, () =>
      resolvedTransport.postEdit(endpoint, formData)
    );
  }

  function resumeJob(job: GenerateJobStatus) {
    if (disposed) return;
    preview.openJob(job);
    if (isActiveJobStatus(job.status)) {
      trackJob(job.job_id, { streaming: Boolean(job.streaming), status: job.status });
    }
  }

  async function openJob(
    jobId: string,
    onBeforeOpen?: (job: GenerateJobStatus) => void
  ): Promise<GenerateJobStatus | null> {
    const seq = ++openJobSeq;
    const job = await resolvedTransport.getJob(jobId);
    if (disposed || seq !== openJobSeq) return null;
    jobs.closeActiveJobSource();
    onBeforeOpen?.(job);
    preview.openJob(job);
    if (isActiveJobStatus(job.status)) {
      trackJob(job.job_id, { streaming: Boolean(job.streaming), status: job.status });
    }
    return job;
  }

  function clearPreview() {
    // Clearing ends display tracking only; the backend jobs keep running.
    jobs.closeActiveJobSource();
    preview.clearPreview();
  }

  function dispose() {
    disposed = true;
    openJobSeq += 1;
    if (gallerySuccessRefreshTimer) clearTimeout(gallerySuccessRefreshTimer);
    gallerySuccessRefreshTimer = null;
    handledTerminalJobIds.clear();
  }

  return {
    submitGenerate,
    submitEdit,
    resumeJob,
    openJob,
    clearPreview,
    scheduleGalleryRefresh,
    dispose
  };
}

export type GenerationSession = ReturnType<typeof createGenerationSession>;
