import { describe, expect, it } from 'vitest';
import en from '$lib/i18n/locales/en';
import zh from '$lib/i18n/locales/zh-CN';
import { ownRecordValue } from '$lib/utils/ownRecord';

describe('Agent own-property lookups', () => {
  it('reads only own record keys', () => {
    expect(ownRecordValue({ queued: 'Queued' }, 'queued')).toBe('Queued');
    expect(ownRecordValue({ queued: 'Queued' }, '__proto__')).toBeUndefined();
    expect(ownRecordValue({ queued: 'Queued' }, 'constructor')).toBeUndefined();
  });

  it('uses locale fallbacks for inherited property names', () => {
    for (const key of ['__proto__', 'constructor', 'toString']) {
      expect(en.agent.searchAction(key)).toBe('');
      expect(en.agent.searchStatus(key)).toBe('Web search');
      expect(zh.agent.searchAction(key)).toBe('');
      expect(zh.agent.searchStatus(key)).toBe('联网搜索');
    }
    expect(en.agent.searchAction('open_page')).toBe('Reading a page');
    expect(en.agent.searchStatus('completed')).toBe('Search complete');
  });
});
