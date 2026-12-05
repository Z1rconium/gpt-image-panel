import { BROWSER as browser } from 'esm-env';
import { get, writable } from 'svelte/store';
import { initialSeedTranslation } from '$lib/i18n/seed';
import type { Language, Translation } from './types';

export type { Language, Translation } from './types';

const STORAGE_KEY = 'gpt-image-panel-language';
const DEFAULT_LANGUAGE: Language = 'en';
const emptyTranslation = {} as Translation;
const translationCache = new Map<Language, Translation>(
  initialSeedTranslation ? [[DEFAULT_LANGUAGE, initialSeedTranslation]] : []
);
const inflightLoads = new Map<Language, Promise<Translation>>();
let latestLoad = 0;

const loaders: Record<Language, () => Promise<{ default: Translation }>> = {
  en: () => import('./locales/en'),
  'zh-CN': () => import('./locales/zh-CN')
};

function normalizeLanguage(value: string | null | undefined): Language | null {
  const normalized = String(value || '').toLowerCase();
  if (normalized.startsWith('zh')) return 'zh-CN';
  if (normalized.startsWith('en')) return 'en';
  return null;
}

function getInitialLanguage(): Language {
  if (!browser) return DEFAULT_LANGUAGE;
  return normalizeLanguage(localStorage.getItem(STORAGE_KEY)) || normalizeLanguage(navigator.language) || DEFAULT_LANGUAGE;
}

async function loadTranslation(nextLanguage: Language): Promise<Translation> {
  const cached = translationCache.get(nextLanguage);
  if (cached) return cached;
  const inflight = inflightLoads.get(nextLanguage);
  if (inflight) return inflight;
  const promise = loaders[nextLanguage]()
    .then((module) => {
      const loaded = module.default;
      translationCache.set(nextLanguage, loaded);
      return loaded;
    })
    .finally(() => {
      if (inflightLoads.get(nextLanguage) === promise) {
        inflightLoads.delete(nextLanguage);
      }
    });
  inflightLoads.set(nextLanguage, promise);
  return promise;
}

const initialLanguage = getInitialLanguage();
let requestedLanguage = initialLanguage;
const seededInitial = translationCache.get(initialLanguage) ?? null;

export const language = writable<Language>(initialLanguage);
export const t = writable<Translation>(seededInitial ?? emptyTranslation);
/**
 * Gates the first paint only. Once the initial locale has resolved this stays
 * true for the life of the session, so switching languages keeps the workspace
 * mounted (drafts, edit sources, focus, SSE) while the new text loads and is
 * swapped in atomically.
 */
export const i18nReady = writable(seededInitial !== null);

export async function setLanguage(nextLanguage: Language): Promise<void> {
  requestedLanguage = nextLanguage;
  const loadId = ++latestLoad;
  const cached = translationCache.get(nextLanguage);
  if (cached) {
    language.set(nextLanguage);
    t.set(cached);
    i18nReady.set(true);
    return;
  }
  try {
    const translation = await loadTranslation(nextLanguage);
    if (loadId !== latestLoad) return;
    language.set(nextLanguage);
    t.set(translation);
    i18nReady.set(true);
  } catch (error) {
    if (loadId !== latestLoad) return;
    if (nextLanguage !== DEFAULT_LANGUAGE) {
      try {
        const fallback = await loadTranslation(DEFAULT_LANGUAGE);
        if (loadId !== latestLoad) return;
        requestedLanguage = DEFAULT_LANGUAGE;
        language.set(DEFAULT_LANGUAGE);
        t.set(fallback);
        i18nReady.set(true);
        return;
      } catch {
        // Preserve the original loading failure below.
      }
    }
    throw error;
  }
}

let initialBootPromise: Promise<void> | null = null;

export function initI18n(): Promise<void> {
  if (get(i18nReady) && translationCache.has(get(language))) {
    return Promise.resolve();
  }
  initialBootPromise ??= setLanguage(get(language)).finally(() => {
    initialBootPromise = null;
  });
  return initialBootPromise;
}

export async function toggleLanguage(): Promise<void> {
  await setLanguage(requestedLanguage === 'zh-CN' ? 'en' : 'zh-CN');
}

export function translate(): Translation {
  return get(t);
}

if (browser) {
  language.subscribe((value) => {
    localStorage.setItem(STORAGE_KEY, value);
    document.documentElement.lang = value;
  });
  void initI18n().catch(() => {});
}
