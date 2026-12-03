import { describe, expect, it } from 'vitest';
import { encodePresetShare } from '$lib/utils/presetShare';
import { consumeUrlBootstrap } from '$lib/utils/urlBootstrap';

describe('consumeUrlBootstrap', () => {
  it('strips both preset-share and prefill/api_key params atomically in one pass', () => {
    const pkg = {
      format: 'gpt-image-panel-presets',
      format_version: 1,
      presets: [{ name: 'Gateway', api_url: 'https://api.example.com', provider_kind: 'openai' }]
    };
    const encoded = encodePresetShare(pkg) as string;
    const raw = `https://panel.example/?preset=${encoded}&apiUrl=https%3A%2F%2Fapi.example.com&apiModel=gpt-image-2.6&api_key=sk-secret&apiKey=sk-secret-2&model=gallery-filter&mode=agent#section`;

    const result = consumeUrlBootstrap(new URL(raw));
    expect(result.sharePackage).toEqual(pkg);
    expect(result.prefill).toEqual({
      apiUrl: 'https://api.example.com',
      apiModel: 'gpt-image-2.6'
    });
    expect(result.cleanUrl).toBe('/?model=gallery-filter&mode=agent#section');
  });

  it('returns null cleanUrl when no bootstrap or credential query parameters exist', () => {
    const result = consumeUrlBootstrap(new URL('https://panel.example/?model=gpt-image-2&page=2#top'));
    expect(result.prefill).toBeNull();
    expect(result.sharePackage).toBeNull();
    expect(result.cleanUrl).toBeNull();
  });
});
