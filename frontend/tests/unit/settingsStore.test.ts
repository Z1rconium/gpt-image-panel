import { describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import type { SettingsResponse } from '$lib/api/types/settings';
import { createSettingsActivityStore, createSettingsStore } from '$lib/stores/settings';

function makeSettings(overrides: Partial<SettingsResponse> = {}): SettingsResponse {
  return {
    active_preset_id: 'p1',
    api_url: 'https://api.example.com',
    api_key_masked: 'sk-...1',
    has_api_key: true,
    api_key_source: 'stored',
    api_path: '/v1/images/generations',
    default_model: 'gpt-image-2',
    default_response_format: 'url',
    supports_mask: true,
    prompt_guard: false,
    provider_kind: 'openai',
    has_upstream_socks5_proxy: false,
    upstream_socks5_proxy_masked: '',
    has_webhook_url: false,
    webhook_url_masked: '',
    presets: [
      {
        id: 'p1',
        name: 'Primary',
        api_url: 'https://api.example.com',
        api_path: '/v1/images/generations',
        default_model: 'gpt-image-2',
        default_response_format: 'url',
        supports_mask: true,
        prompt_guard: false,
        provider_kind: 'openai',
        provider_config: null,
        api_key_masked: 'sk-...1',
        has_api_key: true,
        api_key_source: 'stored'
      },
      {
        id: 'p2',
        name: 'Secondary',
        api_url: 'https://api2.example.com',
        api_path: '/v1/images/generations',
        default_model: 'gpt-image-2',
        default_response_format: 'url',
        supports_mask: true,
        prompt_guard: false,
        provider_kind: 'openai',
        provider_config: null,
        api_key_masked: 'sk-...2',
        has_api_key: true,
        api_key_source: 'stored'
      }
    ],
    prompt_optimizer: {
      enabled: false,
      api_url: '',
      model: 'gpt-4o-mini',
      timeout_seconds: 60,
      api_key_masked: '',
      has_api_key: false,
      api_key_source: 'empty'
    },
    ai_assistant: {
      enabled: false,
      api_url: '',
      model: 'gpt-4o-mini',
      vision_model: '',
      agent_enabled: false,
      agent_model: '',
      agent_max_tool_rounds: 6,
      agent_system_prompt: '',
      agent_web_search_enabled: false,
      agent_web_search_supported: false,
      timeout_seconds: 60,
      api_path: '/v1/chat/completions',
      api_key_masked: '',
      has_api_key: false,
      api_key_source: 'empty'
    },
    r2_backup: {
      enabled: false,
      endpoint_url: '',
      bucket_name: '',
      region: 'auto',
      key_prefix: '',
      sync_interval_hours: 24,
      access_key_id_masked: '',
      has_access_key_id: false,
      access_key_id_source: 'empty',
      secret_access_key_masked: '',
      has_secret_access_key: false,
      secret_access_key_source: 'empty'
    },
    nodeimage: {
      enabled: false,
      api_key_masked: '',
      has_api_key: false,
      api_key_resolvable: false,
      api_key_source: 'empty'
    },
    image_upload_limits: {
      max_file_size_bytes: 10485760,
      max_image_pixels: 25000000
    },
    ...overrides
  };
}

describe('createSettingsStore (isolated factory + ports)', () => {
  it('loads, activates, creates, and clears derived health via injected ports', async () => {
    const activity = createSettingsActivityStore();
    const initial = makeSettings();
    const updated = makeSettings({ active_preset_id: 'p2' });
    const toast = vi.fn();

    const store = createSettingsStore({
      activity,
      fetchSettings: vi.fn().mockResolvedValue(initial),
      createPreset: vi.fn().mockResolvedValue(updated),
      activatePreset: vi.fn().mockResolvedValue(updated),
      probePresetHealth: vi.fn().mockResolvedValue({
        status: 'ok',
        message: 'healthy',
        checks: []
      } as never),
      probeR2Health: vi.fn().mockResolvedValue({
        status: 'ok',
        message: 'r2 ok',
        checks: []
      } as never),
      probeAiAssistantHealth: vi.fn().mockResolvedValue({
        status: 'ok',
        message: 'assistant ok'
      } as never)
    });

    await store.loadSettings();
    expect(get(store).settings?.active_preset_id).toBe('p1');

    await store.checkPresetHealth('p1');
    await store.checkR2Health({} as never);
    await store.checkAiAssistantHealth();
    expect(get(activity).health?.status).toBe('ok');
    expect(get(activity).r2Health?.status).toBe('ok');
    expect(get(activity).aiAssistantHealth?.status).toBe('ok');

    await store.activatePreset('p2', toast);
    expect(get(store).settings?.active_preset_id).toBe('p2');
    expect(get(activity).health).toBeNull();
    expect(get(activity).r2Health).toBeNull();
    expect(get(activity).aiAssistantHealth).toBeNull();
    expect(toast).toHaveBeenCalledTimes(1);

    await store.createPreset(toast, { api_url: 'https://new.example.com' });
    expect(toast).toHaveBeenCalledTimes(2);
  });
});
