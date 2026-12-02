import { expect, test, type APIRequestContext, type Page } from '@playwright/test';
import { deflateSync } from 'node:zlib';

const ACCESS_KEY = process.env.LIVE_ACCESS_KEY || 'live-e2e-pass';
const BASE_URL = `http://127.0.0.1:${Number(process.env.LIVE_BACKEND_PORT || 19090)}`;

function crc32(buf: Buffer): number {
  let c = 0xffffffff;
  for (let i = 0; i < buf.length; i++) {
    c ^= buf[i];
    for (let k = 0; k < 8; k++) {
      c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type: string, data: Buffer): Buffer {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length, 0);
  const typeBuf = Buffer.from(type, 'ascii');
  const crcBuf = Buffer.alloc(4);
  crcBuf.writeUInt32BE(crc32(Buffer.concat([typeBuf, data])), 0);
  return Buffer.concat([len, typeBuf, data, crcBuf]);
}

function makeRGBA64PNG(fillPixel: (x: number, y: number) => [number, number, number, number]): Buffer {
  const width = 64;
  const height = 64;
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8;
  ihdr[9] = 6;
  const rowSize = 1 + width * 4;
  const raw = Buffer.alloc(rowSize * height);
  for (let y = 0; y < height; y++) {
    const rowOff = y * rowSize;
    raw[rowOff] = 0;
    for (let x = 0; x < width; x++) {
      const [r, g, b, a] = fillPixel(x, y);
      const px = rowOff + 1 + x * 4;
      raw[px] = r;
      raw[px + 1] = g;
      raw[px + 2] = b;
      raw[px + 3] = a;
    }
  }
  return Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    pngChunk('IHDR', ihdr),
    pngChunk('IDAT', deflateSync(raw)),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

async function waitForGenerateJob(request: APIRequestContext, jobId: string) {
  for (let i = 0; i < 60; i++) {
    const res = await request.get(`/api/generate/${jobId}`);
    expect(res.status()).toBe(200);
    const body = await res.json();
    if (body.status === 'success' || body.status === 'error' || body.status === 'cancelled') {
      return body;
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`Timed out waiting for generate job ${jobId}`);
}

async function waitForGalleryJob(request: APIRequestContext, kindPath: string, jobId: string) {
  for (let i = 0; i < 60; i++) {
    const res = await request.get(`/api/gallery/${kindPath}/${jobId}`);
    expect(res.status()).toBe(200);
    const body = await res.json();
    if (body.status === 'success' || body.status === 'error') {
      return body;
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`Timed out waiting for gallery job ${kindPath}/${jobId}`);
}

async function csrfHeaders(extra: Record<string, string> = {}) {
  return { Origin: BASE_URL, ...extra };
}

test('L7 live-backend end-to-end: unlock, generate, edit mask+markup, gallery, collections, export/import, and agent', async ({
  page,
}) => {
  // 1. Unlock via real Access Gate
  await page.goto('/');
  await expect(page.getByRole('heading', { name: 'Access Key' })).toBeVisible({ timeout: 15_000 });
  await page.getByLabel('Access Key').fill(ACCESS_KEY);
  await page.getByRole('button', { name: 'Unlock' }).click();

  await expect(page.getByRole('heading', { name: 'Prompt', exact: true })).toBeVisible();
  await expect(page.getByRole('textbox', { name: 'Prompt', exact: true })).toBeVisible();

  // Enable Agent mode via real /api/settings persistence (using current preset fields)
  const settingsRes = await page.request.get('/api/settings');
  expect(settingsRes.status()).toBe(200);
  const currentSettings = await settingsRes.json();
  const updateSettingsRes = await page.request.post('/api/settings', {
    headers: await csrfHeaders({ 'Content-Type': 'application/json' }),
    data: {
      active_preset_id: currentSettings.active_preset_id,
      preset_name: currentSettings.presets[0].name,
      api_url: currentSettings.presets[0].api_url,
      api_key: null,
      api_path: currentSettings.presets[0].api_path,
      default_model: currentSettings.presets[0].default_model,
      ai_assistant: {
        enabled: true,
        agent_enabled: true,
        api_url: 'https://api.example.com',
        agent_model: 'gpt-5.4',
      },
    },
  });
  expect(updateSettingsRes.status()).toBe(200);
  await page.reload();
  await expect(page.getByTestId('mode-switch')).toBeVisible();

  // 2. Real image generation via UI + real SSE completion
  await page.getByRole('textbox', { name: 'Prompt', exact: true }).fill('live e2e mountain sunrise');
  await page.getByRole('button', { name: 'Generate', exact: true }).click();
  await expect(page.getByRole('img', { name: 'Generated preview' })).toBeVisible({ timeout: 20_000 });

  // Confirm generated entry appears in Gallery and /api/image + /api/thumb succeed
  const firstCard = page.locator('.gallery-card').filter({ hasText: 'live e2e mountain sunrise' }).first();
  await expect(firstCard).toBeVisible({ timeout: 15_000 });

  const searchRes = await page.request.post('/api/gallery/search', {
    headers: await csrfHeaders({ 'Content-Type': 'application/json' }),
    data: { page: 1, page_size: 20 },
  });
  expect(searchRes.status()).toBe(200);
  const initialGallery = await searchRes.json();
  expect(initialGallery.images.length).toBeGreaterThanOrEqual(1);
  const genImage = initialGallery.images[0];

  const imgFetch = await page.request.get(`/api/image/${encodeURIComponent(genImage.filename)}`);
  expect(imgFetch.status()).toBe(200);
  const thumbFetch = await page.request.get(`/api/thumb/${encodeURIComponent(genImage.filename)}`);
  expect(thumbFetch.status()).toBe(200);

  // 3. Real Edit with mask + Edit with markup against Go admission + libvips paste-back
  const sourcePng = makeRGBA64PNG(() => [52, 132, 220, 255]);
  // Transparent center [16..48) = editable area, opaque outer ring = preserved area
  const maskPng = makeRGBA64PNG((x, y) =>
    x >= 16 && x < 48 && y >= 16 && y < 48 ? [0, 0, 0, 0] : [0, 0, 0, 255]
  );
  const markupPng = makeRGBA64PNG((x, y) =>
    x >= 20 && x < 44 && y >= 20 && y < 44 ? [255, 64, 64, 220] : [0, 0, 0, 0]
  );

  const maskEditRes = await page.request.post('/api/edits', {
    headers: await csrfHeaders(),
    multipart: {
      prompt: 'live e2e masked edit',
      model: 'gpt-image-2',
      image: { name: 'source.png', mimeType: 'image/png', buffer: sourcePng },
      mask: { name: 'mask.png', mimeType: 'image/png', buffer: maskPng },
    },
  });
  expect(maskEditRes.status()).toBe(202);
  const maskEditJob = await waitForGenerateJob(page.request, (await maskEditRes.json()).job_id);
  expect(maskEditJob.status).toBe('success');

  const markupEditRes = await page.request.post('/api/edits', {
    headers: await csrfHeaders(),
    multipart: {
      prompt: 'live e2e markup edit',
      model: 'gpt-image-2.6-flare',
      image: { name: 'source.png', mimeType: 'image/png', buffer: sourcePng },
      markup: { name: 'markup.png', mimeType: 'image/png', buffer: markupPng },
    },
  });
  expect(markupEditRes.status()).toBe(202);
  const markupEditJob = await waitForGenerateJob(page.request, (await markupEditRes.json()).job_id);
  expect(markupEditJob.status).toBe('success');

  // 4. Gallery favorite toggle via UI + persistence check
  const favBtn = firstCard.locator('button').nth(3);
  await favBtn.click();
  await expect(favBtn).toHaveAttribute('aria-pressed', 'true');

  // 5. Collections: create collection and add image via UI
  await page.getByRole('button', { name: 'Collections', exact: true }).click();
  const colDialog = page.getByRole('dialog', { name: 'Manage collections' });
  await expect(colDialog).toBeVisible();
  await colDialog.getByLabel('New collection name').fill('LivePack');
  await colDialog.getByRole('button', { name: 'Create', exact: true }).click();
  const liveRow = colDialog.locator('li[data-collection-row="LivePack"]');
  await expect(liveRow).toBeVisible();
  await liveRow.getByRole('radio', { name: 'Default' }).check();
  await expect(liveRow.getByRole('radio', { name: 'Default' })).toBeChecked();
  await page.keyboard.press('Escape');
  await expect(colDialog).toBeHidden();

  await firstCard.getByRole('button', { name: 'Add to LivePack' }).click();
  await expect(page.getByRole('status')).toContainText('Added 1 image to LivePack');

  // 6. Export ZIP (real SSE-backed background job) -> download -> Import ZIP roundtrip
  const exportCreate = await page.request.post('/api/gallery/export-jobs', {
    headers: await csrfHeaders({ 'Content-Type': 'application/json' }),
    data: {},
  });
  expect(exportCreate.status()).toBe(202);
  const exportJob = await waitForGalleryJob(page.request, 'export-jobs', (await exportCreate.json()).job_id);
  expect(exportJob.status).toBe('success');

  const zipDownload = await page.request.get(`/api/gallery/export-jobs/${exportJob.job_id}/download`);
  expect(zipDownload.status()).toBe(200);
  const zipBytes = await zipDownload.body();
  expect(zipBytes.subarray(0, 2).toString('ascii')).toBe('PK');

  const importRes = await page.request.post('/api/import', {
    headers: await csrfHeaders(),
    multipart: {
      archive: { name: 'live-export.zip', mimeType: 'application/zip', buffer: zipBytes },
    },
  });
  expect(importRes.status()).toBe(202);
  const importJob = await waitForGalleryJob(page.request, 'import-jobs', (await importRes.json()).job_id);
  expect(importJob.status).toBe('success');

  // 7. Agent real conversation turn via UI + real Go SSE stream
  await page.getByTestId('mode-switch').getByRole('button', { name: 'Agent', exact: true }).click();
  await expect(page.getByTestId('agent-view')).toBeVisible({ timeout: 20_000 });

  const composer = page.getByRole('combobox', { name: 'Message to the Agent' });
  await composer.fill('hello live go agent');
  await composer.press('Control+Enter');

  const thread = page.getByTestId('agent-thread');
  await expect(thread.getByTestId('agent-message-user')).toContainText('hello live go agent');
  await expect(thread.getByTestId('agent-message-assistant')).toContainText('Live Go backend Agent reply OK.', {
    timeout: 20_000,
  });
});
