import { constants, brotliCompressSync, gzipSync } from 'node:zlib';
import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = resolve(fileURLToPath(import.meta.url), '..');
const buildDir = resolve(scriptDir, '..', 'build');
const MIN_BYTES = 1024;

const ELIGIBLE_EXTS = new Set([
  '.js',
  '.mjs',
  '.css',
  '.svg',
  '.json',
  '.xml',
  '.txt',
  '.wasm',
  '.webmanifest',
  '.map',
]);

function walk(dir) {
  const out = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...walk(full));
    } else if (entry.isFile()) {
      out.push(full);
    }
  }
  return out;
}

let filesProcessed = 0;
let brWritten = 0;
let gzWritten = 0;

for (const file of walk(buildDir)) {
  const name = file.slice(buildDir.length + 1);
  // index.html must remain dynamic for per-request CSP nonce injection.
  if (name === 'index.html' || file.endsWith('.br') || file.endsWith('.gz')) {
    continue;
  }
  if (!ELIGIBLE_EXTS.has(extname(file).toLowerCase())) {
    continue;
  }
  const st = statSync(file);
  if (st.size < MIN_BYTES) {
    continue;
  }
  const raw = readFileSync(file);
  filesProcessed += 1;

  const br = brotliCompressSync(raw, {
    params: {
      [constants.BROTLI_PARAM_QUALITY]: 11,
      [constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
    },
  });
  if (br.length < raw.length) {
    writeFileSync(`${file}.br`, br);
    brWritten += 1;
  }

  const gz = gzipSync(raw, { level: 9 });
  if (gz.length < raw.length) {
    writeFileSync(`${file}.gz`, gz);
    gzWritten += 1;
  }
}

console.log(`precompress: scanned=${filesProcessed} br=${brWritten} gz=${gzWritten}`);
