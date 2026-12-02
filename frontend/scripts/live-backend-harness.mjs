import { spawn } from 'node:child_process';
import { existsSync, mkdtempSync, mkdirSync, rmSync } from 'node:fs';
import http from 'node:http';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { deflateSync } from 'node:zlib';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const frontendDir = path.resolve(__dirname, '..');
const repoRoot = path.resolve(frontendDir, '..');

function crc32(buf) {
  let c = 0xffffffff;
  for (let i = 0; i < buf.length; i++) {
    c ^= buf[i];
    for (let k = 0; k < 8; k++) {
      c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type, data) {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length, 0);
  const typeBuf = Buffer.from(type, 'ascii');
  const crcBuf = Buffer.alloc(4);
  crcBuf.writeUInt32BE(crc32(Buffer.concat([typeBuf, data])), 0);
  return Buffer.concat([len, typeBuf, data, crcBuf]);
}

function makePNG(width, height, r, g, b, a = 255) {
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 6; // RGBA
  const rowSize = 1 + width * 4;
  const raw = Buffer.alloc(rowSize * height);
  for (let y = 0; y < height; y++) {
    const rowOff = y * rowSize;
    raw[rowOff] = 0;
    for (let x = 0; x < width; x++) {
      const px = rowOff + 1 + x * 4;
      raw[px] = r;
      raw[px + 1] = g;
      raw[px + 2] = b;
      raw[px + 3] = a;
    }
  }
  const idat = deflateSync(raw);
  return Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    pngChunk('IHDR', ihdr),
    pngChunk('IDAT', idat),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

const GEN_PNG_B64 = makePNG(64, 64, 52, 132, 220, 255).toString('base64');
const EDIT_PNG_B64 = makePNG(64, 64, 210, 96, 68, 255).toString('base64');

function resolveGoBinary() {
  const envBin = (process.env.GO_BACKEND_BIN || '').trim();
  if (envBin) {
    if (!existsSync(envBin)) {
      throw new Error(`GO_BACKEND_BIN does not exist: ${envBin}`);
    }
    return envBin;
  }
  const candidate = path.join(repoRoot, 'backend-go', 'bin', 'gpt-image-panel-testhooks');
  if (existsSync(candidate)) {
    return candidate;
  }
  throw new Error(`Go testhooks binary not found at ${candidate}`);
}

const upstreamServer = http.createServer((req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const urlPath = (req.url || '/').split('?')[0];
    if (urlPath.endsWith('/v1/images/generations')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          created: Math.floor(Date.now() / 1000),
          data: [{ b64_json: GEN_PNG_B64, revised_prompt: 'live upstream generated image' }],
          usage: { input_tokens: 12, output_tokens: 128, total_tokens: 140 },
        })
      );
      return;
    }
    if (urlPath.endsWith('/v1/images/edits')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          created: Math.floor(Date.now() / 1000),
          data: [{ b64_json: EDIT_PNG_B64, revised_prompt: 'live upstream edited image' }],
          usage: { input_tokens: 18, output_tokens: 128, total_tokens: 146 },
        })
      );
      return;
    }
    if (urlPath.endsWith('/v1/responses')) {
      res.writeHead(200, {
        'Content-Type': 'text/event-stream; charset=utf-8',
        'Cache-Control': 'no-cache',
      });
      const events = [
        { type: 'response.created', response: { id: 'resp_live_1', status: 'in_progress' } },
        { type: 'response.output_text.delta', item_id: 'msg_1', content_index: 0, delta: 'Live Go backend ' },
        { type: 'response.output_text.delta', item_id: 'msg_1', content_index: 0, delta: 'Agent reply OK.' },
        { type: 'response.output_text.done', item_id: 'msg_1', content_index: 0, text: 'Live Go backend Agent reply OK.' },
        { type: 'response.completed', response: { id: 'resp_live_1', status: 'completed' } },
      ];
      for (const ev of events) {
        res.write(`data: ${JSON.stringify(ev)}\n\n`);
      }
      res.end();
      return;
    }
    if (urlPath.endsWith('/v1/chat/completions')) {
      let parsed = {};
      try {
        parsed = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
      } catch {
        parsed = {};
      }
      if (parsed && parsed.stream) {
        res.writeHead(200, {
          'Content-Type': 'text/event-stream; charset=utf-8',
          'Cache-Control': 'no-cache',
        });
        res.write(`data: ${JSON.stringify({ id: 'chatcmpl_live_1', choices: [{ index: 0, delta: { role: 'assistant', content: 'Live Go backend ' } }] })}\n\n`);
        res.write(`data: ${JSON.stringify({ id: 'chatcmpl_live_1', choices: [{ index: 0, delta: { content: 'Agent reply OK.' }, finish_reason: 'stop' }] })}\n\n`);
        res.write('data: [DONE]\n\n');
        res.end();
        return;
      }
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          id: 'chatcmpl_live_1',
          choices: [{ index: 0, message: { role: 'assistant', content: 'Live Go backend Agent reply OK.' }, finish_reason: 'stop' }],
        })
      );
      return;
    }
    res.writeHead(404, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ error: `unexpected fake upstream path: ${req.method} ${urlPath}` }));
  });
});

const tempRoot = mkdtempSync(path.join(tmpdir(), 'gpt-image-live-e2e-'));
const dataDir = path.join(tempRoot, 'data');
const imagesDir = path.join(tempRoot, 'images');
mkdirSync(dataDir, { recursive: true });
mkdirSync(imagesDir, { recursive: true });

let goProc = null;
let shuttingDown = false;

function cleanup(exitCode = 0) {
  if (shuttingDown) return;
  shuttingDown = true;
  if (goProc && goProc.exitCode === null) {
    goProc.kill('SIGTERM');
    setTimeout(() => {
      if (goProc && goProc.exitCode === null) {
        goProc.kill('SIGKILL');
      }
    }, 3000);
  }
  upstreamServer.close(() => {
    try {
      rmSync(tempRoot, { recursive: true, force: true });
    } catch {
      // ignore temp cleanup errors
    }
    process.exit(exitCode);
  });
}

process.on('SIGINT', () => cleanup(0));
process.on('SIGTERM', () => cleanup(0));

const backendPort = Number(process.env.LIVE_BACKEND_PORT || 19090);
const accessKey = process.env.LIVE_ACCESS_KEY || 'live-e2e-pass';

upstreamServer.listen(0, '127.0.0.1', () => {
  const addr = upstreamServer.address();
  const upstreamPort = typeof addr === 'object' && addr ? addr.port : 0;
  const goBin = resolveGoBinary();

  goProc = spawn(goBin, ['serve'], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PROJECT_ROOT: repoRoot,
      FRONTEND_BUILD_DIR: path.join(frontendDir, 'build'),
      DATA_DIR: dataDir,
      DATABASE_FILE: path.join(dataDir, 'app.sqlite3'),
      IMAGES_DIR: imagesDir,
      THUMBNAILS_DIR: path.join(imagesDir, 'thumbs'),
      MASKS_DIR: path.join(imagesDir, 'masks'),
      GRANIAN_HOST: '127.0.0.1',
      GRANIAN_PORT: String(backendPort),
      ACCESS_KEY: accessKey,
      ALLOW_UNAUTHENTICATED: 'false',
      ACCESS_COOKIE_SECURE: 'false',
      ACCESS_KEY_COOKIE_NAME: 'gpt_image_access',
      DEFAULT_API_URL: 'https://api.example.com',
      DEFAULT_API_KEY: 'live-e2e-key',
      PROMPT_OPTIMIZER_ENABLED: 'true',
      PROMPT_OPTIMIZER_API_URL: 'https://api.example.com',
      PROMPT_OPTIMIZER_API_KEY: 'live-e2e-key',
      AI_ASSISTANT_ENABLED: 'true',
      ENABLE_VERSION_CHECK: 'false',
      GO_TEST_REWRITE_EXAMPLE_HOSTS: '1',
      GO_TEST_UPSTREAM_ORIGIN: `http://127.0.0.1:${upstreamPort}`,
    },
    stdio: 'inherit',
  });

  goProc.on('exit', (code) => {
    if (!shuttingDown) {
      cleanup(code ?? 1);
    }
  });
});
