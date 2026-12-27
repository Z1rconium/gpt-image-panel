import { apiFetch } from '$lib/api/client';
import type {
  AIAssistantSettingsInput,
  AssistantHealthResponse,
  OverallConfigResponse,
  OverallConfigUpdateRequest,
  PresetExportPackage,
  PresetHealthResponse,
  PresetImportInstruction,
  PresetImportPreviewResponse,
  PromptOptimizerSystemPromptResponse,
  ProviderMappingPromptResponse,
  ProviderMappingValidateResponse,
  R2BackupSettingsInput,
  R2HealthResponse,
  SettingsInput,
  SettingsResponse
} from '$lib/api/types/settings';
import type { AssistantModelsRequest, AssistantModelsResponse } from '$lib/api/types/assistant';

function jsonInit(method: string, body?: unknown): RequestInit {
  return {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body)
  };
}

export function fetchSettings(): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>('/api/settings', {}, 'loading settings');
}

export function saveSettingsApi(body: SettingsInput): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>('/api/settings', jsonInit('POST', body), 'saving settings');
}

export function createPresetApi(body: {
  source_preset_id?: string;
  api_url?: string;
  default_model?: string;
}): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>('/api/settings/presets', jsonInit('POST', body), 'creating preset');
}

export function activatePresetApi(presetId: string): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>(
    `/api/settings/presets/${encodeURIComponent(presetId)}/activate`,
    { method: 'POST' },
    'switching preset'
  );
}

export function deletePresetApi(presetId: string): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>(
    `/api/settings/presets/${encodeURIComponent(presetId)}`,
    { method: 'DELETE' },
    'deleting preset'
  );
}

export function importPresetsApi(
  packageValue: unknown,
  items: PresetImportInstruction[]
): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>(
    '/api/settings/presets/import',
    jsonInit('POST', { package: packageValue, items }),
    'importing presets'
  );
}

export function reorderPresetsApi(presetIds: string[]): Promise<SettingsResponse> {
  return apiFetch<SettingsResponse>(
    '/api/settings/presets/order',
    jsonInit('PUT', { preset_ids: presetIds }),
    'saving preset order'
  );
}

export function probePresetHealth(presetId: string): Promise<PresetHealthResponse> {
  return apiFetch<PresetHealthResponse>(
    `/api/settings/presets/${encodeURIComponent(presetId)}/health`,
    { method: 'POST' },
    'checking preset health'
  );
}

export function probeR2Health(body: R2BackupSettingsInput): Promise<R2HealthResponse> {
  return apiFetch<R2HealthResponse>('/api/settings/r2/health', jsonInit('POST', body), 'checking R2 health');
}

export function probeAiAssistantHealth(body?: AIAssistantSettingsInput): Promise<AssistantHealthResponse> {
  return apiFetch<AssistantHealthResponse>(
    '/api/assistant/health',
    {
      method: 'POST',
      headers: body ? { 'Content-Type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined
    },
    'checking AI Assistant health'
  );
}

/**
 * List the models the configured AI Assistant endpoint advertises.
 *
 * The browser only talks to the same-origin backend: the draft connection
 * travels in a JSON body so a key never lands in a URL or a log.
 */
export function listAssistantModels(
  body: AssistantModelsRequest = {},
  signal?: AbortSignal
): Promise<AssistantModelsResponse> {
  return apiFetch<AssistantModelsResponse>(
    '/api/assistant/models',
    { ...jsonInit('POST', body), ...(signal ? { signal } : {}) },
    'loading assistant models'
  );
}

export function exportPreset(presetId: string): Promise<PresetExportPackage> {
  return apiFetch<PresetExportPackage>(
    '/api/settings/presets/export',
    jsonInit('POST', { preset_id: presetId }),
    'exporting preset'
  );
}

export function previewPresetImport(packageValue: unknown): Promise<PresetImportPreviewResponse> {
  return apiFetch<PresetImportPreviewResponse>(
    '/api/settings/presets/import/preview',
    jsonInit('POST', { package: packageValue }),
    'previewing preset import'
  );
}

export function loadProviderMappingPrompt(): Promise<ProviderMappingPromptResponse> {
  return apiFetch<ProviderMappingPromptResponse>(
    '/api/settings/provider-mapping/prompt',
    {},
    'loading provider mapping prompt'
  );
}

export function validateProviderMapping(body: {
  provider_config: unknown;
  sample_submit?: unknown;
  sample_poll?: unknown;
  sample_result?: unknown;
}): Promise<ProviderMappingValidateResponse> {
  return apiFetch<ProviderMappingValidateResponse>(
    '/api/settings/provider-mapping/validate',
    jsonInit('POST', body),
    'validating provider mapping'
  );
}

export function loadPromptOptimizerSystemPrompt(): Promise<PromptOptimizerSystemPromptResponse> {
  return apiFetch<PromptOptimizerSystemPromptResponse>(
    '/api/prompt/optimizer-system-prompt',
    {},
    'loading prompt optimizer system prompt'
  );
}

export function savePromptOptimizerSystemPrompt(
  systemPrompt: string
): Promise<PromptOptimizerSystemPromptResponse> {
  return apiFetch<PromptOptimizerSystemPromptResponse>(
    '/api/prompt/optimizer-system-prompt',
    jsonInit('POST', { system_prompt: systemPrompt }),
    'saving prompt optimizer system prompt'
  );
}

export function loadOverallConfig(): Promise<OverallConfigResponse> {
  return apiFetch<OverallConfigResponse>('/api/settings/overall-config', {}, 'loading overall config');
}

export function saveOverallConfig(body: OverallConfigUpdateRequest): Promise<OverallConfigResponse> {
  return apiFetch<OverallConfigResponse>('/api/settings/overall-config', jsonInit('PUT', body), 'saving overall config');
}
