import { PRESET_SHARE_PARAM, readPresetShare } from '$lib/utils/presetShare';
import { readSettingsPrefill, type SettingsPrefill } from '$lib/utils/settingsPrefill';

const BOOTSTRAP_DROP_PARAMS = new Set(['apiurl', 'apimodel', 'apikey', 'api_key', PRESET_SHARE_PARAM]);

export type UrlBootstrapResult = {
  prefill: SettingsPrefill | null;
  sharePackage: Record<string, unknown> | null;
  cleanUrl: string | null;
};

/**
 * Parses one-shot settings-prefill and preset-share query parameters and returns
 * a cleaned relative URL with all bootstrap and key parameters removed atomically.
 */
export function consumeUrlBootstrap(url: URL): UrlBootstrapResult {
  const prefill = readSettingsPrefill(url);
  const sharePackage = readPresetShare(url);
  const next = new URL(url.href);
  let changed = false;

  for (const name of [...next.searchParams.keys()]) {
    if (BOOTSTRAP_DROP_PARAMS.has(name.toLowerCase())) {
      next.searchParams.delete(name);
      changed = true;
    }
  }

  return {
    prefill,
    sharePackage,
    cleanUrl: changed ? `${next.pathname}${next.search}${next.hash}` : null
  };
}
