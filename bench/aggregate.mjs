// Render bench/.out raw output as Markdown tables.
//
//   node bench/aggregate.mjs <out-dir>
//
// Reads whatever stages produced (backend-micro.txt, backend-http.jsonl,
// <label>/bundle-budget.txt, <label>/dist-sizes.txt, <label>/pw-report.json)
// and prints a single report. Missing stages are omitted, so a partial run
// (bench/run-bench.sh --only backend) still renders.
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import path from 'node:path';

const outDir = process.argv[2];
if (!outDir) {
  console.error('usage: node bench/aggregate.mjs <out-dir>');
  process.exit(2);
}

const median = (values) => {
  const sorted = [...values].sort((a, b) => a - b);
  const mid = sorted.length >> 1;
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
};
const quantile = (values, q) => {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.round((sorted.length - 1) * q))];
};
const delta = (base, value) => {
  if (base === 0 || !Number.isFinite(base) || !Number.isFinite(value)) return '—';
  const pct = ((value - base) / base) * 100;
  return `${pct >= 0 ? '+' : ''}${pct.toFixed(1)}%`;
};
const fmtMs = (ns) =>
  ns >= 1e6 ? `${(ns / 1e6).toFixed(2)} ms` : ns >= 1e3 ? `${(ns / 1e3).toFixed(2)} µs` : `${ns.toFixed(0)} ns`;
const fmtBytes = (b) =>
  b >= 1024 * 1024 ? `${(b / 1024 / 1024).toFixed(2)} MB` : b >= 1024 ? `${(b / 1024).toFixed(1)} KiB` : `${b} B`;

const labels = [];
const rememberLabel = (label) => {
  if (!labels.includes(label)) labels.push(label);
};

// ---------------------------------------------------------------- microbench

const microPath = path.join(outDir, 'backend-micro.txt');
const bench = new Map();
const gallery = new Map();
let rounds = 0;
if (existsSync(microPath)) {
  let label = null;
  for (const line of readFileSync(microPath, 'utf8').split('\n')) {
    const head = line.match(/^--- round (\d+) (\S+) (\w+)/);
    if (head) {
      rounds = Math.max(rounds, Number(head[1]));
      label = head[2];
      rememberLabel(label);
      continue;
    }
    if (!label) continue;

    const b = line.match(/^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+([\d.]+) ns\/op/);
    if (b) {
      // Benchmarks may report extra custom units (dials/op) before -benchmem's
      // B/op and allocs/op, so read those two independently.
      const name = b[1];
      const ns = b[2];
      const bytes = line.match(/(\d+) B\/op/)?.[1];
      const allocs = line.match(/(\d+) allocs\/op/)?.[1];
      if (!bench.has(name)) bench.set(name, new Map());
      const perRef = bench.get(name);
      if (!perRef.has(label)) perRef.set(label, { ns: [], bytes: [], allocs: [] });
      const sample = perRef.get(label);
      sample.ns.push(Number(ns));
      if (bytes) sample.bytes.push(Number(bytes));
      if (allocs) sample.allocs.push(Number(allocs));
      continue;
    }

    const g = line.match(/((?:10k|100k) [^:]+): (?:cold=[\d.]+ms )?(?:warm )?p50=([\d.]+)ms p95=([\d.]+)ms/);
    if (g) {
      const key = g[1].trim();
      if (!gallery.has(key)) gallery.set(key, new Map());
      const perRef = gallery.get(key);
      if (!perRef.has(label)) perRef.set(label, []);
      perRef.get(label).push([Number(g[2]), Number(g[3])]);
    }
  }
}

// --------------------------------------------------------------- http stage

const httpPath = path.join(outDir, 'backend-http.jsonl');
const http = new Map();
if (existsSync(httpPath)) {
  for (const line of readFileSync(httpPath, 'utf8').trim().split('\n')) {
    if (!line) continue;
    const row = JSON.parse(line);
    const label = row.label.replace(/^round\d+-/, '');
    rememberLabel(label);
    if (!http.has(row.path)) http.set(row.path, new Map());
    const perRef = http.get(row.path);
    if (!perRef.has(label)) perRef.set(label, []);
    perRef.get(label).push(row);
  }
}

// ------------------------------------------------------------ frontend stage

const frontend = new Map();
if (existsSync(outDir)) {
  for (const entry of readdirSync(outDir, { withFileTypes: true })) {
    if (!entry.isDirectory()) continue;
    const dir = path.join(outDir, entry.name);
    const label = entry.name;
    const budgetPath = path.join(dir, 'bundle-budget.txt');
    const distPath = path.join(dir, 'dist-sizes.txt');
    const reportPath = path.join(dir, 'pw-report.json');
    if (!existsSync(budgetPath) && !existsSync(distPath) && !existsSync(reportPath)) continue;

    rememberLabel(label);
    const data = { bundle: {}, dist: {}, vitals: {} };

    if (existsSync(budgetPath)) {
      for (const line of readFileSync(budgetPath, 'utf8').split('\n')) {
        const m = line.match(/\[(?:PASS|FAIL)\]\s+(.+?)\s*\(gzip\):\s*([\d,]+) B/);
        if (m) data.bundle[m[1].trim()] = Number(m[2].replace(/,/g, ''));
      }
    }
    if (existsSync(distPath)) {
      for (const line of readFileSync(distPath, 'utf8').split('\n')) {
        const m = line.match(/^(js|css|html|all): files=(\d+) raw=(\d+) gzip=(\d+)/);
        if (m) data.dist[m[1]] = { files: Number(m[2]), raw: Number(m[3]), gzip: Number(m[4]) };
      }
    }
    if (existsSync(reportPath)) {
      const report = JSON.parse(readFileSync(reportPath, 'utf8'));
      const walk = (suites, acc = []) => {
        for (const suite of suites ?? []) {
          for (const spec of suite.specs ?? []) {
            for (const test of spec.tests ?? []) {
              for (const result of test.results ?? []) {
                acc.push({ project: test.projectName, status: result.status, attachments: result.attachments ?? [] });
              }
            }
          }
          walk(suite.suites, acc);
        }
        return acc;
      };
      for (const test of walk(report.suites)) {
        for (const att of test.attachments) {
          if (att.name !== 'home-metrics.json') continue;
          const raw = att.body
            ? Buffer.from(att.body, 'base64').toString('utf8')
            : att.path && existsSync(att.path)
              ? readFileSync(att.path, 'utf8')
              : null;
          if (!raw) continue;
          if (!data.vitals[test.project]) data.vitals[test.project] = [];
          data.vitals[test.project].push(JSON.parse(raw));
        }
      }
    }
    frontend.set(label, data);
  }
}

if (labels.length === 0) {
  console.error(`no benchmark output found in ${outDir}`);
  process.exit(1);
}

const lines = [];
const base = labels[0];
lines.push('# Benchmark report', '');
lines.push(`Refs: ${labels.map((l) => `\`${l}\``).join(' → ')} (Δ is measured against \`${base}\`)`);
lines.push('');

// --------------------------------------------------------------- sections

if (bench.size > 0) {
  lines.push(`## Backend microbenchmarks (medians of ${rounds} interleaved round${rounds === 1 ? '' : 's'})`, '');
  lines.push(`| Benchmark | ${labels.join(' | ')} | Δ ${labels[labels.length - 1]} vs ${base} |`);
  lines.push(`|---|${labels.map(() => '---').join('|')}|---|`);
  for (const [name, perRef] of [...bench.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    if (!labels.every((l) => perRef.has(l))) continue;
    const cells = labels.map((l) => {
      const sample = perRef.get(l);
      const allocs = sample.allocs.length ? ` · ${median(sample.allocs)} allocs` : '';
      return `${fmtMs(median(sample.ns))}${allocs}`;
    });
    const last = perRef.get(labels[labels.length - 1]);
    lines.push(`| \`${name}\` | ${cells.join(' | ')} | ${delta(median(perRef.get(base).ns), median(last.ns))} |`);
  }
  lines.push('');
}

if (gallery.size > 0) {
  lines.push('## Gallery query latency (p50 / p95, medians of the interleaved rounds)', '');
  lines.push(`| Query | ${labels.join(' | ')} |`);
  lines.push(`|---|${labels.map(() => '---').join('|')}|`);
  for (const [name, perRef] of gallery.entries()) {
    if (!labels.every((l) => perRef.has(l))) continue;
    const cells = labels.map((l) => {
      const sample = perRef.get(l);
      return `${median(sample.map((s) => s[0])).toFixed(2)} / ${median(sample.map((s) => s[1])).toFixed(2)} ms`;
    });
    lines.push(`| ${name} | ${cells.join(' | ')} |`);
  }
  lines.push('');
}

if (http.size > 0) {
  lines.push('## End-to-end HTTP (keep-alive client, medians of the interleaved rounds)', '');
  lines.push(`| Path | ${labels.join(' | ')} |`);
  lines.push(`|---|${labels.map(() => '---').join('|')}|`);
  for (const [route, perRef] of http.entries()) {
    if (!labels.every((l) => perRef.has(l))) continue;
    const cells = labels.map((l) => {
      const rows = perRef.get(l);
      return `p50 ${median(rows.map((r) => r.p50_ms)).toFixed(3)} / p95 ${median(rows.map((r) => r.p95_ms)).toFixed(3)} ms`;
    });
    lines.push(`| \`${route}\` | ${cells.join(' | ')} |`);
  }
  lines.push('');
}

const deliveryRows = [
  ['Homepage JS (gzip)', (d) => d.bundle['Homepage JS']],
  ['Main CSS (gzip)', (d) => d.bundle['Main CSS']],
  ['OGL chunk (gzip)', (d) => d.bundle['OGL chunk']],
  ['All JS (gzip)', (d) => d.dist.js?.gzip],
  ['All assets (gzip)', (d) => d.dist.all?.gzip],
  ['JS chunk count', (d) => d.dist.js?.files]
];
if (frontend.size > 0) {
  const withDelivery = labels.filter((l) => frontend.get(l) && Object.keys(frontend.get(l).bundle).length > 0);
  if (withDelivery.length > 0) {
    lines.push('## Frontend delivery (production build)', '');
    lines.push(`| Metric | ${labels.join(' | ')} | Δ ${labels[labels.length - 1]} vs ${base} |`);
    lines.push(`|---|${labels.map(() => '---').join('|')}|---|`);
    for (const [label, pick] of deliveryRows) {
      const values = labels.map((l) => pick(frontend.get(l) ?? { bundle: {}, dist: {} }));
      if (values.some((v) => v === undefined)) continue;
      const cells = values.map((v) => (label.endsWith('count') ? `${v}` : fmtBytes(v)));
      lines.push(`| ${label} | ${cells.join(' | ')} | ${delta(values[0], values[values.length - 1])} |`);
    }
    lines.push('');
  }

  const metricDefs = [
    ['lcp', 'LCP', (v) => `${v.toFixed(0)} ms`],
    ['navDuration', 'Load complete', (v) => `${v.toFixed(0)} ms`],
    ['cls', 'CLS', (v) => v.toFixed(4)],
    ['transferBytes', 'Script transfer', (v) => fmtBytes(v)]
  ];
  const projects = [...new Set(labels.flatMap((l) => Object.keys(frontend.get(l)?.vitals ?? {})))];
  if (projects.length > 0) {
    lines.push('## Frontend runtime vitals (medians, p10–p90 spread in brackets)', '');
    lines.push(`| Viewport | Metric | ${labels.join(' | ')} | Δ ${labels[labels.length - 1]} vs ${base} |`);
    lines.push(`|---|${labels.map(() => '---').join('|')}|---|`);
    for (const project of projects) {
      for (const [field, name, fmt] of metricDefs) {
        const samples = labels.map((l) => (frontend.get(l)?.vitals?.[project] ?? []).map((s) => s[field]));
        if (samples.some((s) => s.length === 0)) continue;
        const cells = samples.map((s) => `${fmt(median(s))} [${fmt(quantile(s, 0.1))}–${fmt(quantile(s, 0.9))}]`);
        lines.push(
          `| ${project} | ${name} | ${cells.join(' | ')} | ${delta(median(samples[0]), median(samples[samples.length - 1]))} |`
        );
      }
    }
    lines.push('');
  }
}

lines.push(
  'Method: every ref is built from its own worktree; backend Go benchmarks run from prebuilt test binaries;',
  'the HTTP stage seeds identical gallery rows per ref and rotates ref order every round; the frontend stage',
  'serves each ref through `vite preview` with browser-side API mocks. Absolute numbers belong to this machine.',
  ''
);

console.log(lines.join('\n'));
