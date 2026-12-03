import { constants, brotliCompress, gzip } from 'node:zlib';
import { readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { availableParallelism } from 'node:os';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

const scriptDir = resolve(fileURLToPath(import.meta.url), '..');
const buildDir = resolve(scriptDir, '..', 'build');
const MIN_BYTES = 1024;
const compressBrotli = promisify(brotliCompress);
const compressGzip = promisify(gzip);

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

async function compress(file) {
  const raw = readFileSync(file);
  filesProcessed += 1;

  const br = await compressBrotli(raw, {
    params: {
      [constants.BROTLI_PARAM_QUALITY]: 11,
      [constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
    },
  });
  if (br.length < raw.length) {
    writeFileSync(`${file}.br`, br);
    brWritten += 1;
  }

  const gz = await compressGzip(raw, { level: 9 });
  if (gz.length < raw.length) {
    writeFileSync(`${file}.gz`, gz);
    gzWritten += 1;
  }
}

// The extension allowlist keeps index.html dynamic for per-request CSP nonces.
const files = walk(buildDir).filter(file =>
  ELIGIBLE_EXTS.has(extname(file).toLowerCase()) && statSync(file).size >= MIN_BYTES
).values();

await Promise.all(Array.from({ length: availableParallelism() }, async () => {
  for (const file of files) {
    await compress(file);
  }
}));

console.log(`precompress: scanned=${filesProcessed} br=${brWritten} gz=${gzWritten}`);
