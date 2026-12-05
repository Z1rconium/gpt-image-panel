// Seed a gpt-image-panel SQLite database with deterministic gallery rows so
// every compared ref measures the same query workload.
//
//   node bench/seed-gallery.cjs <app.sqlite3> [rows]
//
// The database must already exist with the application schema (bench/backend-http.sh
// boots each server once for that, then seeds and restarts it).
const { DatabaseSync } = require('node:sqlite');

const dbPath = process.argv[2];
const rows = Number(process.argv[3] ?? 5000);

if (!dbPath) {
  console.error('usage: node bench/seed-gallery.cjs <app.sqlite3> [rows]');
  process.exit(2);
}

const db = new DatabaseSync(dbPath);
db.exec('PRAGMA journal_mode=WAL');
db.exec('BEGIN');
const stmt = db.prepare(`INSERT OR REPLACE INTO gallery_entries (
  id, prompt, size, filename, created_at, model, quality, output_format,
  n, api_path, api_preset_name, favorite, bytes, sort_seq
) VALUES (?, ?, '1024x1024', ?, '2026-12-01T12:00:00+00:00', 'gpt-image-2', 'auto', 'png', 1,
  '/v1/images/generations', 'Default', ?, 2048, ?)`);
for (let i = 0; i < rows; i++) {
  const id = `seed-${String(i).padStart(5, '0')}`;
  const prompt = `studio portrait lighting ${i % 40} variation ${i % 7}`;
  stmt.run(id, prompt, `/images/${id}.png`, i % 5 === 0 ? 1 : 0, i + 1);
}
db.exec('COMMIT');
const { c } = db.prepare('SELECT COUNT(*) AS c FROM gallery_entries').get();
console.log(`seeded ${rows} rows, table now has ${c}`);
db.close();
