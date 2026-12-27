import { get, writable } from 'svelte/store';
import {
  activatePresetApi,
  createPresetApi,
  deletePresetApi,
  fetchSettings,
  importPresetsApi,
  probeAiAssistantHealth,
  probePresetHealth,
  probeR2Health,
  reorderPresetsApi,
  saveSettingsApi
} from '$lib/api/settings';
import type {
  AIAssistantSettingsInput,
  AssistantHealthResponse,
  PresetHealthResponse,
  PresetImportInstruction,
  R2BackupSettingsInput,
  R2HealthResponse,
  SettingsInput,
  SettingsResponse
} from '$lib/api/types/settings';
import { t } from '$lib/i18n';
import { invalidateAgentAssistantModels } from '$lib/stores/assistantModels';
import { confirmStore } from '$lib/stores/confirm';
import type { ToastVariant } from '$lib/stores/ui';

type ShowToast = (message: string, variant?: ToastVariant) => void;

type SettingsState = {
  settings: SettingsResponse | null;
};

export type SettingsActivityState = {
  saving: boolean;
  healthChecking: boolean;
  health: PresetHealthResponse | null;
  r2HealthChecking: boolean;
  r2Health: R2HealthResponse | null;
  aiAssistantHealthChecking: boolean;
  aiAssistantHealth: AssistantHealthResponse | null;
};

const initialSettingsState: SettingsState = {
  settings: null
};

const initialSettingsActivityState: SettingsActivityState = {
  saving: false,
  healthChecking: false,
  health: null,
  r2HealthChecking: false,
  r2Health: null,
  aiAssistantHealthChecking: false,
  aiAssistantHealth: null
};

export function createSettingsActivityStore() {
  const { subscribe, update } = writable<SettingsActivityState>(initialSettingsActivityState);

  function setSaving(saving: boolean) {
    update((state) => ({ ...state, saving }));
  }

  function setHealthChecking(healthChecking: boolean) {
    update((state) => ({ ...state, healthChecking }));
  }

  function setHealth(health: PresetHealthResponse | null) {
    update((state) => ({ ...state, health }));
  }

  function setR2HealthChecking(r2HealthChecking: boolean) {
    update((state) => ({ ...state, r2HealthChecking }));
  }

  function setR2Health(r2Health: R2HealthResponse | null) {
    update((state) => ({ ...state, r2Health }));
  }

  function setAiAssistantHealthChecking(aiAssistantHealthChecking: boolean) {
    update((state) => ({ ...state, aiAssistantHealthChecking }));
  }

  function setAiAssistantHealth(aiAssistantHealth: AssistantHealthResponse | null) {
    update((state) => ({ ...state, aiAssistantHealth }));
  }

  function clearHealth() {
    update((state) => ({ ...state, health: null }));
  }

  function clearAiAssistantHealth() {
    update((state) => ({ ...state, aiAssistantHealth: null }));
  }

  function reset() {
    update(() => ({ ...initialSettingsActivityState }));
  }

  return {
    subscribe,
    setSaving,
    setHealthChecking,
    setHealth,
    setR2HealthChecking,
    setR2Health,
    setAiAssistantHealthChecking,
    setAiAssistantHealth,
    clearHealth,
    clearAiAssistantHealth,
    reset
  };
}

export const settingsActivityStore = createSettingsActivityStore();

export type SettingsStorePorts = {
  fetchSettings: typeof fetchSettings;
  saveSettings: typeof saveSettingsApi;
  createPreset: typeof createPresetApi;
  activatePreset: typeof activatePresetApi;
  deletePreset: typeof deletePresetApi;
  importPresets: typeof importPresetsApi;
  reorderPresets: typeof reorderPresetsApi;
  probePresetHealth: typeof probePresetHealth;
  probeR2Health: typeof probeR2Health;
  probeAiAssistantHealth: typeof probeAiAssistantHealth;
  confirm: typeof confirmStore.confirm;
  activity: ReturnType<typeof createSettingsActivityStore>;
};

export function createSettingsStore(ports: Partial<SettingsStorePorts> = {}) {
  const resolved: SettingsStorePorts = {
    fetchSettings,
    saveSettings: saveSettingsApi,
    createPreset: createPresetApi,
    activatePreset: activatePresetApi,
    deletePreset: deletePresetApi,
    importPresets: importPresetsApi,
    reorderPresets: reorderPresetsApi,
    probePresetHealth,
    probeR2Health,
    probeAiAssistantHealth,
    confirm: confirmStore.confirm,
    activity: settingsActivityStore,
    ...ports
  };

  const { subscribe, update } = writable<SettingsState>(initialSettingsState);
  let state: SettingsState = initialSettingsState;
  subscribe((next) => {
    state = next;
  });

  function clearDerivedHealth() {
    resolved.activity.clearHealth();
    resolved.activity.setR2Health(null);
    resolved.activity.clearAiAssistantHealth();
  }

  async function loadSettings() {
    const settings = await resolved.fetchSettings();
    invalidateAgentAssistantModels();
    update((current) => ({ ...current, settings }));
  }

  async function saveSettings(body: SettingsInput, showToast: ShowToast) {
    if (!String(body.api_url || '').trim()) {
      showToast(get(t).messages.apiUrlRequired, 'error');
      return false;
    }
    if (body.api_key !== null && !String(body.api_key || '').trim()) {
      showToast(get(t).messages.apiKeyRequired, 'error');
      return false;
    }

    resolved.activity.setSaving(true);
    try {
      const settings = await resolved.saveSettings(body);
      update((current) => ({ ...current, settings }));
      // The stored credential can change while both values still render as a
      // mask, so the Agent model list must not survive a save.
      invalidateAgentAssistantModels();
      clearDerivedHealth();
      showToast(get(t).messages.presetSaved);
      return true;
    } finally {
      resolved.activity.setSaving(false);
    }
  }

  async function createPreset(showToast: ShowToast, overrides: { api_url?: string; default_model?: string } = {}) {
    const activePresetId = state.settings?.active_preset_id;
    const settings = await resolved.createPreset({ source_preset_id: activePresetId, ...overrides });
    update((current) => ({ ...current, settings }));
    clearDerivedHealth();
    showToast(get(t).messages.presetCreated);
  }

  async function activatePreset(presetId: string, showToast: ShowToast) {
    const current = state.settings;
    if (!presetId || presetId === current?.active_preset_id) return;
    const settings = await resolved.activatePreset(presetId);
    update((storeState) => ({ ...storeState, settings }));
    clearDerivedHealth();
    showToast(get(t).messages.presetSwitched);
  }

  async function deletePreset(presetId: string, showToast: ShowToast) {
    const current = state.settings;
    if (!current || current.presets.length <= 1) return;
    const target =
      current.presets.find((preset) => preset.id === presetId) ||
      current.presets.find((preset) => preset.id === current.active_preset_id);
    if (!target) return;
    const confirmed = await resolved.confirm({
      title: get(t).confirm.deletePresetTitle,
      message: get(t).confirm.deletePresetMessage(target.name || get(t).common.untitledPreset),
      confirmLabel: get(t).settings.deletePreset,
      cancelLabel: get(t).confirm.cancel,
      closeLabel: get(t).confirm.closeLabel,
      variant: 'danger'
    });
    if (!confirmed) return;
    const settings = await resolved.deletePreset(target.id);
    update((storeState) => ({ ...storeState, settings }));
    clearDerivedHealth();
    showToast(get(t).messages.presetDeleted);
  }

  async function checkPresetHealth(presetId: string) {
    if (!presetId) return;
    resolved.activity.setHealthChecking(true);
    try {
      const health = await resolved.probePresetHealth(presetId);
      resolved.activity.setHealth(health);
    } finally {
      resolved.activity.setHealthChecking(false);
    }
  }

  function clearPresetHealth() {
    resolved.activity.clearHealth();
  }

  async function importPresets(
    packageValue: unknown,
    items: PresetImportInstruction[],
    showToast: ShowToast
  ) {
    const settings = await resolved.importPresets(packageValue, items);
    update((current) => ({ ...current, settings }));
    clearDerivedHealth();
    showToast(get(t).messages.presetsImported(items.filter((item) => item.action !== 'skip').length));
    return settings;
  }

  async function reorderPresets(presetIds: string[], showToast: ShowToast) {
    const settings = await resolved.reorderPresets(presetIds);
    update((current) => ({ ...current, settings }));
    showToast(get(t).messages.presetOrderSaved);
    return settings;
  }

  async function checkR2Health(body: R2BackupSettingsInput) {
    resolved.activity.setR2HealthChecking(true);
    try {
      const r2Health = await resolved.probeR2Health(body);
      resolved.activity.setR2Health(r2Health);
    } finally {
      resolved.activity.setR2HealthChecking(false);
    }
  }

  async function checkAiAssistantHealth(body?: AIAssistantSettingsInput) {
    resolved.activity.setAiAssistantHealthChecking(true);
    try {
      const aiAssistantHealth = await resolved.probeAiAssistantHealth(body);
      resolved.activity.setAiAssistantHealth(aiAssistantHealth);
    } finally {
      resolved.activity.setAiAssistantHealthChecking(false);
    }
  }

  function clearAiAssistantHealth() {
    resolved.activity.clearAiAssistantHealth();
  }

  return {
    subscribe,
    loadSettings,
    saveSettings,
    createPreset,
    activatePreset,
    deletePreset,
    checkPresetHealth,
    clearPresetHealth,
    importPresets,
    reorderPresets,
    checkR2Health,
    checkAiAssistantHealth,
    clearAiAssistantHealth
  };
}

export const settingsStore = createSettingsStore();
