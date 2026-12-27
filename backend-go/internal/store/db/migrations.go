package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

const (
	galleryFTSVersionKey = "gallery_fts_version"
	galleryFTSVersion    = "trigram-v1"
	dataDirMode          = 0o700
	dataFileMode         = 0o600
)

// schemaDDL mirrors backend/app/repositories/db/schema.py _SCHEMA_DDL verbatim so fresh
// installs produce the exact same sqlite_master definitions as Python v2.0.1.
var schemaDDL = []string{
	// settings + migrations bookkeeping
	`
    CREATE TABLE IF NOT EXISTS settings_kv (
        key TEXT PRIMARY KEY,
        value TEXT NOT NULL
    );

    CREATE TABLE IF NOT EXISTS schema_migrations (
        version INTEGER PRIMARY KEY,
        name TEXT NOT NULL,
        applied_at TEXT NOT NULL
    );
    `,
	// api presets
	`
    CREATE TABLE IF NOT EXISTS api_presets (
        id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        api_url TEXT NOT NULL,
        api_key TEXT NOT NULL,
        api_path TEXT NOT NULL,
        default_model TEXT NOT NULL,
        default_response_format TEXT NOT NULL DEFAULT 'url',
        supports_mask INTEGER NOT NULL DEFAULT 1,
        position INTEGER NOT NULL DEFAULT 0,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL
    );
    `,
	// gallery entries + filter/meta/anchors
	`
    CREATE TABLE IF NOT EXISTS gallery_entries (
        id TEXT PRIMARY KEY,
        prompt TEXT NOT NULL,
        size TEXT NOT NULL,
        filename TEXT NOT NULL,
        thumbnail_filename TEXT,
        created_at TEXT NOT NULL,
        completed_at TEXT,
        image_width INTEGER,
        image_height INTEGER,
        model TEXT,
        quality TEXT,
        output_format TEXT,
        output_compression INTEGER,
        background TEXT,
        response_format TEXT,
        n INTEGER,
        completed_count INTEGER,
        success_count INTEGER,
        failure_count INTEGER,
        api_path TEXT,
        api_preset_name TEXT,
        duration TEXT,
        favorite INTEGER NOT NULL DEFAULT 0,
        bytes INTEGER,
        sha256 TEXT,
        sort_seq INTEGER,
        mask_coverage REAL
    );

    CREATE INDEX IF NOT EXISTS idx_gallery_entries_filename
        ON gallery_entries(filename);

    CREATE TABLE IF NOT EXISTS gallery_filter_options (
        kind TEXT NOT NULL,
        value TEXT NOT NULL,
        ref_count INTEGER NOT NULL DEFAULT 0,
        updated_at TEXT NOT NULL,
        PRIMARY KEY(kind, value)
    );

    CREATE TABLE IF NOT EXISTS gallery_meta (
        key TEXT PRIMARY KEY,
        value INTEGER NOT NULL
    );

    CREATE TABLE IF NOT EXISTS gallery_page_anchors (
        query_key TEXT NOT NULL,
        page_size INTEGER NOT NULL,
        page INTEGER NOT NULL,
        sort_seq INTEGER NOT NULL,
        image_id TEXT NOT NULL,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL,
        gallery_version INTEGER NOT NULL,
        PRIMARY KEY(query_key, page_size, page)
    );

    CREATE INDEX IF NOT EXISTS idx_gallery_page_anchors_lookup
        ON gallery_page_anchors(query_key, page_size, gallery_version, page);
    `,
	// thumbnail jobs
	`
    CREATE TABLE IF NOT EXISTS thumbnail_jobs (
        filename TEXT PRIMARY KEY,
        status TEXT NOT NULL,
        attempts INTEGER NOT NULL DEFAULT 0,
        lease_owner TEXT,
        lease_expires_at TEXT,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL,
        error TEXT
    );

    CREATE INDEX IF NOT EXISTS idx_thumbnail_jobs_claim
        ON thumbnail_jobs(status, lease_expires_at, created_at);
    `,
	// r2 sync state
	`
    CREATE TABLE IF NOT EXISTS r2_sync_state (
        filename TEXT PRIMARY KEY,
        sha256 TEXT,
        bytes INTEGER NOT NULL DEFAULT 0,
        key TEXT NOT NULL,
        etag TEXT,
        last_remote_seen_at TEXT,
        synced_at TEXT NOT NULL
    );

    CREATE INDEX IF NOT EXISTS idx_r2_sync_state_key
        ON r2_sync_state(key);
    `,
	// generation jobs
	`
    CREATE TABLE IF NOT EXISTS generate_jobs (
        job_id TEXT PRIMARY KEY,
        status TEXT NOT NULL,
        stage TEXT,
        message TEXT,
        operation TEXT,
        prompt TEXT,
        size TEXT,
        created_at TEXT NOT NULL,
        started_at TEXT,
        completed_at TEXT,
        updated_at TEXT NOT NULL,
        model TEXT,
        quality TEXT,
        output_format TEXT,
        output_compression INTEGER,
        background TEXT,
        response_format TEXT,
        n INTEGER,
        api_path TEXT,
        api_preset_name TEXT,
        duration TEXT,
        stage_timings_json TEXT,
        image_id TEXT,
        image_url TEXT,
        images_json TEXT,
        image_width INTEGER,
        image_height INTEGER,
        error TEXT,
        webhook_url TEXT
    );

    CREATE INDEX IF NOT EXISTS idx_generate_jobs_status_updated_at
        ON generate_jobs(status, updated_at DESC);
    CREATE INDEX IF NOT EXISTS idx_generate_jobs_updated_at
        ON generate_jobs(updated_at DESC);
    CREATE INDEX IF NOT EXISTS idx_generate_jobs_seek
        ON generate_jobs(updated_at DESC, job_id DESC);
    `,
	// image job units
	`
    CREATE TABLE IF NOT EXISTS image_job_units (
        unit_id TEXT PRIMARY KEY,
        parent_job_id TEXT NOT NULL,
        operation TEXT NOT NULL,
        unit_index INTEGER NOT NULL,
        status TEXT NOT NULL,
        claimed_by TEXT,
        claim_expires_at TEXT,
        stage TEXT,
        message TEXT,
        error TEXT,
        result_json TEXT,
        stage_timings_json TEXT,
        duration TEXT,
        created_at TEXT NOT NULL,
        started_at TEXT,
        completed_at TEXT,
        updated_at TEXT NOT NULL,
        request_json TEXT NOT NULL,
        edit_sources_json TEXT,
        api_preset_id TEXT,
        api_preset_name TEXT,
        api_path TEXT,
        claim_token TEXT,
        attempts INTEGER NOT NULL DEFAULT 0,
        UNIQUE(parent_job_id, unit_index)
    );

    DROP INDEX IF EXISTS idx_image_job_units_claim;
    CREATE INDEX IF NOT EXISTS idx_image_job_units_claim_queued
        ON image_job_units(created_at, unit_index)
        WHERE status = 'queued';
    CREATE INDEX IF NOT EXISTS idx_image_job_units_claim_running_expired
        ON image_job_units(claim_expires_at, created_at, unit_index)
        WHERE status = 'running' AND claim_expires_at IS NOT NULL;
    DROP INDEX IF EXISTS idx_image_job_units_running_count;
    CREATE INDEX IF NOT EXISTS idx_image_job_units_running_count
        ON image_job_units(claim_expires_at)
        WHERE status = 'running';
    CREATE INDEX IF NOT EXISTS idx_image_job_units_parent
        ON image_job_units(parent_job_id, unit_index);
    CREATE INDEX IF NOT EXISTS idx_image_job_units_worker
        ON image_job_units(claimed_by, status);
    `,
	// gallery jobs
	`
    CREATE TABLE IF NOT EXISTS gallery_jobs (
        job_id TEXT PRIMARY KEY,
        kind TEXT NOT NULL,
        status TEXT NOT NULL,
        stage TEXT,
        message TEXT,
        progress INTEGER NOT NULL DEFAULT 0,
        filename TEXT,
        download_url TEXT,
        path TEXT,
        requested_count INTEGER NOT NULL DEFAULT 0,
        processed_count INTEGER NOT NULL DEFAULT 0,
        exported_count INTEGER NOT NULL DEFAULT 0,
        missing_count INTEGER NOT NULL DEFAULT 0,
        total_count INTEGER NOT NULL DEFAULT 0,
        compared_count INTEGER NOT NULL DEFAULT 0,
        uploaded_count INTEGER NOT NULL DEFAULT 0,
        pending_upload_count INTEGER NOT NULL DEFAULT 0,
        skipped_existing_count INTEGER NOT NULL DEFAULT 0,
        missing_local_count INTEGER NOT NULL DEFAULT 0,
        failed_count INTEGER NOT NULL DEFAULT 0,
        bytes_total INTEGER NOT NULL DEFAULT 0,
        bytes_written INTEGER NOT NULL DEFAULT 0,
        bytes_uploaded INTEGER NOT NULL DEFAULT 0,
        created_at TEXT NOT NULL,
        started_at TEXT,
        completed_at TEXT,
        updated_at TEXT NOT NULL,
        error TEXT,
        lease_owner TEXT,
        lease_expires_at TEXT,
        payload_json TEXT
    );

    CREATE INDEX IF NOT EXISTS idx_gallery_jobs_claim
        ON gallery_jobs(kind, status, lease_expires_at, created_at);
    CREATE INDEX IF NOT EXISTS idx_gallery_jobs_active_count
        ON gallery_jobs(kind, status, lease_expires_at);
    CREATE INDEX IF NOT EXISTS idx_gallery_jobs_terminal_gc
        ON gallery_jobs(kind, status, updated_at);
    CREATE INDEX IF NOT EXISTS idx_gallery_jobs_kind_updated
        ON gallery_jobs(kind, updated_at DESC);
    `,
	// worker heartbeats + metric snapshots
	`
    CREATE TABLE IF NOT EXISTS worker_heartbeats (
        worker_id TEXT PRIMARY KEY,
        last_seen_at TEXT NOT NULL,
        active_units INTEGER NOT NULL DEFAULT 0
    );

    CREATE TABLE IF NOT EXISTS worker_metric_snapshots (
        worker_id TEXT PRIMARY KEY,
        snapshot_json TEXT NOT NULL,
        updated_at TEXT NOT NULL
    );

    CREATE INDEX IF NOT EXISTS idx_worker_metric_snapshots_updated_at
        ON worker_metric_snapshots(updated_at DESC);
    `,
	// sse slots
	`
    CREATE TABLE IF NOT EXISTS sse_slots (
        connection_id TEXT PRIMARY KEY,
        client_ip TEXT NOT NULL,
        acquired_at TEXT NOT NULL,
        lease_expires_at TEXT NOT NULL
    );

    CREATE INDEX IF NOT EXISTS idx_sse_slots_lease
        ON sse_slots(lease_expires_at);
    CREATE INDEX IF NOT EXISTS idx_sse_slots_client
        ON sse_slots(client_ip, lease_expires_at);
    `,
	// background leases
	`
    CREATE TABLE IF NOT EXISTS background_leases (
        name TEXT PRIMARY KEY,
        owner TEXT NOT NULL,
        lease_expires_at TEXT NOT NULL,
        updated_at TEXT NOT NULL,
        completed_at TEXT
    );

    CREATE INDEX IF NOT EXISTS idx_background_leases_expires
        ON background_leases(lease_expires_at);
    `,
	// access failures
	`
    CREATE TABLE IF NOT EXISTS access_failures (
        client_ip TEXT PRIMARY KEY,
        failure_count INTEGER NOT NULL DEFAULT 0,
        first_failed_at REAL NOT NULL,
        last_failed_at REAL NOT NULL
    );

    CREATE INDEX IF NOT EXISTS idx_access_failures_last_failed_at
        ON access_failures(last_failed_at);
    `,
	// edit/import reservations
	`
    CREATE TABLE IF NOT EXISTS edit_source_reservations (
        job_id TEXT PRIMARY KEY,
        byte_count INTEGER NOT NULL,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL
    );

    CREATE TABLE IF NOT EXISTS import_upload_reservations (
        reservation_id TEXT PRIMARY KEY,
        client_ip TEXT NOT NULL,
        byte_count INTEGER NOT NULL,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL,
        lease_expires_at TEXT NOT NULL
    );

    CREATE INDEX IF NOT EXISTS idx_import_upload_reservations_expires
        ON import_upload_reservations(lease_expires_at);
    CREATE INDEX IF NOT EXISTS idx_import_upload_reservations_client
        ON import_upload_reservations(client_ip, created_at);
    `,
	// prompt snippets
	`
    CREATE TABLE IF NOT EXISTS prompt_snippets (
        id TEXT PRIMARY KEY,
        title TEXT NOT NULL,
        prompt TEXT NOT NULL,
        favorite INTEGER NOT NULL DEFAULT 0,
        created_at TEXT NOT NULL,
        updated_at TEXT NOT NULL
    );
    `,
	// overall config values
	`
    CREATE TABLE IF NOT EXISTS overall_config_values (
        name TEXT PRIMARY KEY,
        env_value TEXT NOT NULL DEFAULT '',
        override_value TEXT,
        is_env_set INTEGER NOT NULL DEFAULT 0,
        updated_at TEXT NOT NULL,
        override_updated_at TEXT
    );
    `,
	// gallery ai metadata
	`
    CREATE TABLE IF NOT EXISTS gallery_ai_metadata (
        image_id TEXT PRIMARY KEY,
        description TEXT NOT NULL DEFAULT '',
        prompt TEXT NOT NULL DEFAULT '',
        analysis_json TEXT NOT NULL DEFAULT '{}',
        model TEXT NOT NULL DEFAULT '',
        updated_at TEXT NOT NULL,
        created_at TEXT NOT NULL,
        FOREIGN KEY(image_id) REFERENCES gallery_entries(id) ON DELETE CASCADE
    );
    `,
	// P1-4 settings cache-invalidation version: bumped by trigger on every
	// settings_kv/api_presets write so readers can detect cross-instance
	// changes without a schema_migrations bump. Additive and trigger-maintained
	// so foreign writers (e.g. the legacy Python backend sharing this file)
	// bump it without code changes; no schema_migrations row, so the shared
	// Python/Go handshake version stays untouched.
	`
    CREATE TABLE IF NOT EXISTS settings_version (
        id INTEGER PRIMARY KEY CHECK (id = 1),
        version INTEGER NOT NULL DEFAULT 0
    );

    INSERT OR IGNORE INTO settings_version (id, version) VALUES (1, 0);

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_settings_kv_insert
    AFTER INSERT ON settings_kv BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_settings_kv_update
    AFTER UPDATE OF value ON settings_kv BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_settings_kv_delete
    AFTER DELETE ON settings_kv BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_api_presets_insert
    AFTER INSERT ON api_presets BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_api_presets_update
    AFTER UPDATE ON api_presets BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;

    CREATE TRIGGER IF NOT EXISTS settings_version_bump_api_presets_delete
    AFTER DELETE ON api_presets BEGIN
        UPDATE settings_version SET version = version + 1 WHERE id = 1;
    END;
    `,
}

// MigrationStep describes one ordered forward-only SQLite schema migration.
type MigrationStep struct {
	Version int
	Name    string
	Apply   func(ctx context.Context, conn *sql.Conn, cfg *config.Config, logger *slog.Logger) error
}

// SchemaMigrations mirrors the standalone Go schema history (versions 1..44).
var SchemaMigrations = []MigrationStep{
	{1, "baseline_legacy_schema", migrationBaselineLegacySchema},
	{2, "gallery_filter_options", migrationGalleryFilterOptions},
	{3, "thumbnail_jobs", migrationThumbnailJobs},
	{4, "gallery_keyset_index", migrationGalleryKeysetIndex},
	{5, "gallery_sort_filter_indexes", migrationGallerySortFilterIndexes},
	{6, "gallery_page_anchors", migrationGalleryPageAnchors},
	{7, "access_failures", migrationAccessFailures},
	{8, "api_presets_schema", migrationAPIPresetsSchema},
	{9, "gallery_entry_schema", migrationGalleryEntrySchema},
	{10, "generate_jobs_schema", migrationGenerateJobsSchema},
	{11, "gallery_jobs_schema", migrationGalleryJobsSchema},
	{12, "r2_sync_state_schema", migrationR2SyncStateSchema},
	{13, "prompt_snippets_schema", migrationPromptSnippetsSchema},
	{14, "gallery_ai_metadata_schema", migrationGalleryAIMetadataSchema},
	{15, "generate_job_counts", migrationGenerateJobCounts},
	{16, "background_column", migrationBackgroundColumn},
	{17, "generate_job_usage_cost_columns", migrationGenerateJobUsageCostColumns},
	{18, "generate_job_streaming_columns", migrationGenerateJobStreamingColumns},
	{19, "image_job_unit_lease_fencing", migrationImageJobUnitLeaseFencing},
	{20, "performance_indexes", migrationPerformanceIndexes},
	{21, "generate_job_mask_column", migrationGenerateJobMaskColumn},
	{22, "api_preset_supports_mask", migrationAPIPresetSupportsMask},
	{23, "gallery_mask_coverage", migrationGalleryMaskCoverage},
	{24, "gallery_mask_coverage_index", migrationGalleryMaskCoverageIndex},
	{25, "mask_paste_back", migrationMaskPasteBack},
	{26, "image_trace", migrationImageTrace},
	{27, "gallery_collections", migrationGalleryCollections},
	{28, "api_preset_prompt_guard", migrationAPIPresetPromptGuard},
	{29, "gallery_diagnostics", migrationGalleryDiagnostics},
	{30, "generate_job_preset_id", migrationGenerateJobPresetID},
	{31, "agent_conversations", migrationAgentConversations},
	{32, "agent_performance_indexes", migrationAgentPerformanceIndexes},
	{33, "api_preset_provider", migrationAPIPresetProvider},
	{34, "image_job_unit_recovery", migrationImageJobUnitRecovery},
	{35, "image_job_unit_diagnostics", migrationImageJobUnitDiagnostics},
	{36, "image_job_preview_context", migrationImageJobPreviewContext},
	{37, "agent_branches", migrationAgentBranches},
	{38, "agent_search", migrationAgentSearch},
	{39, "agent_execution_snapshot", migrationAgentExecutionSnapshot},
	{40, "image_26_metadata", migrationImage26Metadata},
	{41, "safety_identifier", migrationSafetyIdentifier},
	{42, "gallery_collection_assets", migrationGalleryCollectionAssets},
	{43, "agent_asset_refs", migrationAgentAssetRefs},
	{44, "agent_admission_control", migrationAgentAdmissionControl},
}

func randomHex16() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func chmodPath(path string, mode os.FileMode, logger *slog.Logger) {
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	if err := os.Chmod(path, mode); err != nil && logger != nil {
		logger.Warn("Failed to chmod path", slog.String("path", path), slog.String("error", err.Error()))
	}
}

// SecureDataStoragePermissions enforces 0700 on DATA_DIR and DB parent dir and 0600 on SQLite files.
func SecureDataStoragePermissions(cfg *config.Config, logger *slog.Logger) {
	if cfg == nil || runtime.GOOS == "windows" {
		return
	}
	seenDirs := make(map[string]bool)
	for _, dir := range []string{cfg.DataDir, filepath.Dir(cfg.DatabaseFile)} {
		if dir == "" || seenDirs[dir] {
			continue
		}
		seenDirs[dir] = true
		chmodPath(dir, dataDirMode, logger)
	}
	if cfg.DatabaseFile != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			chmodPath(cfg.DatabaseFile+suffix, dataFileMode, logger)
		}
	}
}

// VerifyStorageWritable creates required runtime directories, verifies each is writable
// with a unique per-process probe file, and enforces secure data storage permissions.
func VerifyStorageWritable(cfg *config.Config, logger *slog.Logger) error {
	if cfg == nil {
		return errors.New("config is required")
	}
	dirs := []string{
		cfg.ImagesDir,
		cfg.ThumbnailsDir,
		cfg.MasksDir,
		cfg.DataDir,
		filepath.Dir(cfg.DatabaseFile),
	}
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create storage directory %s: %w", dir, err)
		}
	}
	SecureDataStoragePermissions(cfg, logger)

	for _, dir := range []string{cfg.ImagesDir, cfg.ThumbnailsDir, cfg.MasksDir, cfg.DataDir} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		probe := filepath.Join(dir, fmt.Sprintf(".write-test-%d-%s", os.Getpid(), randomHex16()))
		f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			absDir, _ := filepath.Abs(dir)
			return fmt.Errorf("Directory is not writable: %s (process uid=%d, gid=%d). Original error: %w", absDir, os.Getuid(), os.Getgid(), err)
		}
		_, writeErr := f.WriteString("ok")
		closeErr := f.Close()
		removeErr := os.Remove(probe)
		if writeErr != nil {
			return fmt.Errorf("write storage probe %s: %w", probe, writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close storage probe %s: %w", probe, closeErr)
		}
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && logger != nil {
			logger.Warn("Failed to remove writability probe", slog.String("path", probe), slog.String("error", removeErr.Error()))
		}
	}
	return nil
}

// EnsureSchema initializes base DDL tables/indexes, applies forward-only migrations 1..44,
// sets up FTS5 triggers for gallery_entries_fts, runs PRAGMA optimize, and secures DB file permissions.
func (d *DB) EnsureSchema(ctx context.Context) error {
	if d == nil || d.writeDB == nil {
		return errors.New("database is not open")
	}
	cfg := d.cfgStore.Load()

	// Blocking admission through the write permit, like before with the
	// mutex, but cancellable while waiting behind a running transaction.
	if err := d.acquireWritePermit(ctx); err != nil {
		return err
	}
	defer d.releaseWritePermit()
	conn, err := d.writeDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
		return fmt.Errorf("set journal_mode=WAL: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = NORMAL"); err != nil {
		return fmt.Errorf("set synchronous=NORMAL: %w", err)
	}

	// Concurrent instances may race on the schema transaction at startup;
	// use the critical busy budget (2000ms x attempts) with backoff instead
	// of the connection's default 250ms, which made simultaneous bootstraps
	// fail with SQLITE_BUSY.
	busyMs, attempts := resolveBusyPolicy(cfg, true, false)
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", busyMs)); err != nil {
		return fmt.Errorf("set schema busy_timeout: %w", err)
	}
	beginErr := error(nil)
	for attempt := 0; ; attempt++ {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			beginErr = err
		} else {
			beginErr = nil
			break
		}
		if !IsSQLiteBusy(beginErr) || attempt >= attempts {
			break
		}
		if serr := sleepWithContext(ctx, retryDelay(cfg.SQLiteBusyRetryBaseMs, attempt)); serr != nil {
			return serr
		}
	}
	if beginErr != nil {
		return fmt.Errorf("begin schema migration tx: %w", beginErr)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	for _, ddl := range schemaDDL {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("apply base schema ddl: %w", err)
		}
	}

	if err := runSchemaMigrations(ctx, conn, cfg, d.logger); err != nil {
		return err
	}

	// Existing v44 databases also need the time-only index for global cleanup.
	if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_agent_admission_ledger_created ON agent_admission_ledger(created_at)`); err != nil {
		return fmt.Errorf("ensure agent admission expiry index: %w", err)
	}

	// dbopt 02: idempotent covering index for the collection-item ordering
	// queries. Added as a repeatable ensure (not a schema_migrations version)
	// because the shared schema version is pinned at ExpectedSchemaVersion by
	// HandshakeSchema; IF NOT EXISTS makes repeated startups and old-database
	// upgrades safe. Replace mode: it supersedes idx_gallery_collection_items_order.
	if err := ensureGalleryCollectionItemsOrderV2Index(ctx, conn); err != nil {
		return err
	}

	ftsOK, err := ensureGalleryFTS(ctx, conn, d.logger)
	if err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit schema migration tx: %w", err)
	}
	committed = true

	_, _ = conn.ExecContext(ctx, "PRAGMA optimize")
	d.ftsAvailable.Store(ftsOK)
	SecureDataStoragePermissions(cfg, d.logger)
	return nil
}

func runSchemaMigrations(ctx context.Context, conn *sql.Conn, cfg *config.Config, logger *slog.Logger) error {
	if _, err := conn.ExecContext(
		ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)`,
	); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("query applied migrations: %w", err)
	}
	applied := make(map[int]bool, len(SchemaMigrations))
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan migration version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate applied migrations: %w", err)
	}
	_ = rows.Close()

	now := utils.UTCNow(time.Now())
	if len(applied) == 0 {
		if _, err := conn.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			1, "baseline_legacy_schema", now,
		); err != nil {
			return fmt.Errorf("insert baseline migration: %w", err)
		}
		applied[1] = true
	}

	for _, step := range SchemaMigrations {
		if applied[step.Version] {
			continue
		}
		if step.Apply != nil {
			if err := step.Apply(ctx, conn, cfg, logger); err != nil {
				return fmt.Errorf("migration %d (%s): %w", step.Version, step.Name, err)
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			step.Version, step.Name, utils.UTCNow(time.Now()),
		); err != nil {
			return fmt.Errorf("record migration %d (%s): %w", step.Version, step.Name, err)
		}
	}
	return nil
}

func tableExists(ctx context.Context, conn *sql.Conn, table string) (bool, error) {
	var one int
	err := conn.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE name = ? LIMIT 1`, table).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func tableColumns(ctx context.Context, conn *sql.Conn, table string) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, strings.ReplaceAll(table, `"`, `""`)))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func getSettingValue(ctx context.Context, conn *sql.Conn, key string) (string, bool, error) {
	var val string
	err := conn.QueryRowContext(ctx, `SELECT value FROM settings_kv WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

func setSettingValue(ctx context.Context, conn *sql.Conn, key, value string) error {
	_, err := conn.ExecContext(
		ctx,
		`INSERT INTO settings_kv (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

func ensureGalleryFTS(ctx context.Context, conn *sql.Conn, logger *slog.Logger) (bool, error) {
	ftsExists, err := tableExists(ctx, conn, "gallery_entries_fts")
	if err != nil {
		return false, err
	}
	curVer, ok, err := getSettingValue(ctx, conn, galleryFTSVersionKey)
	if err != nil {
		return false, err
	}
	needsRebuild := !ftsExists || !ok || curVer != galleryFTSVersion

	if _, err := conn.ExecContext(ctx, "SAVEPOINT fts_setup"); err != nil {
		return false, err
	}
	setup := func() error {
		if needsRebuild {
			if _, err := conn.ExecContext(ctx, `
				DROP TRIGGER IF EXISTS gallery_entries_fts_ai;
				DROP TRIGGER IF EXISTS gallery_entries_fts_ad;
				DROP TRIGGER IF EXISTS gallery_entries_fts_au;
				DROP TABLE IF EXISTS gallery_entries_fts;
			`); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `
			CREATE VIRTUAL TABLE IF NOT EXISTS gallery_entries_fts
			USING fts5(
				prompt,
				content='gallery_entries',
				content_rowid='rowid',
				tokenize='trigram'
			)
		`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			CREATE TRIGGER IF NOT EXISTS gallery_entries_fts_ai
			AFTER INSERT ON gallery_entries BEGIN
				INSERT INTO gallery_entries_fts(rowid, prompt)
				VALUES (new.rowid, new.prompt);
			END;

			CREATE TRIGGER IF NOT EXISTS gallery_entries_fts_ad
			AFTER DELETE ON gallery_entries BEGIN
				INSERT INTO gallery_entries_fts(gallery_entries_fts, rowid, prompt)
				VALUES ('delete', old.rowid, old.prompt);
			END;

			CREATE TRIGGER IF NOT EXISTS gallery_entries_fts_au
			AFTER UPDATE OF prompt ON gallery_entries BEGIN
				INSERT INTO gallery_entries_fts(gallery_entries_fts, rowid, prompt)
				VALUES ('delete', old.rowid, old.prompt);
				INSERT INTO gallery_entries_fts(rowid, prompt)
				VALUES (new.rowid, new.prompt);
			END;
		`); err != nil {
			return err
		}
		if needsRebuild {
			if _, err := conn.ExecContext(ctx, `INSERT INTO gallery_entries_fts(gallery_entries_fts) VALUES ('rebuild')`); err != nil {
				return err
			}
			if err := setSettingValue(ctx, conn, galleryFTSVersionKey, galleryFTSVersion); err != nil {
				return err
			}
		}
		return nil
	}()
	if setup != nil {
		_, _ = conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT fts_setup")
		_, _ = conn.ExecContext(ctx, "RELEASE SAVEPOINT fts_setup")
		if logger != nil {
			logger.Warn("SQLite FTS5 prompt search unavailable; falling back to LIKE", slog.String("error", setup.Error()))
		}
		return false, nil
	}
	if _, err := conn.ExecContext(ctx, "RELEASE SAVEPOINT fts_setup"); err != nil {
		return false, err
	}
	return true, nil
}

func ensureGallerySortSeqColumn(ctx context.Context, conn *sql.Conn) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	if !cols["sort_seq"] {
		for _, stmt := range []string{
			`ALTER TABLE gallery_entries ADD COLUMN sort_seq INTEGER`,
			`DROP INDEX IF EXISTS idx_gallery_entries_created_at`,
			`DROP INDEX IF EXISTS idx_gallery_entries_model_created_at`,
			`DROP INDEX IF EXISTS idx_gallery_entries_preset_created_at`,
			`DROP INDEX IF EXISTS idx_gallery_entries_size_created_at`,
			`DROP INDEX IF EXISTS idx_gallery_entries_favorite_created_at`,
		} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
	}
	_, err = conn.ExecContext(ctx, `UPDATE gallery_entries SET sort_seq = rowid WHERE sort_seq IS NULL`)
	return err
}

func ensureGalleryKeysetIndexes(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_gallery_entries_sort_seq
			ON gallery_entries(sort_seq DESC)
	`); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_gallery_entries_sort_seq_id
			ON gallery_entries(sort_seq DESC, id DESC)
	`)
	return err
}

func ensureGallerySortSeqFilterIndexes(ctx context.Context, conn *sql.Conn) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	checks := []struct {
		col string
		sql string
	}{
		{"favorite", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_favorite_sort_seq_id ON gallery_entries(favorite, sort_seq DESC, id DESC)`},
		{"model", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_model_sort_seq_id ON gallery_entries(model, sort_seq DESC, id DESC)`},
		{"api_preset_name", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_preset_sort_seq_id ON gallery_entries(api_preset_name, sort_seq DESC, id DESC)`},
		{"size", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_size_sort_seq_id ON gallery_entries(size, sort_seq DESC, id DESC)`},
		{"created_at", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_created_at_sort_seq_id ON gallery_entries(created_at DESC, sort_seq DESC, id DESC)`},
	}
	for _, c := range checks {
		if cols[c.col] {
			if _, err := conn.ExecContext(ctx, c.sql); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureGalleryCollectionItemsOrderV2Index idempotently converges the
// collection-item ordering index to the covering v2 index (dbopt 02, replace
// mode). It creates idx_gallery_collection_items_order_v2, which serves the
// reference-list, detail-ID-list and full-export ordering queries without a
// temporary sort, then drops the superseded idx_gallery_collection_items_order.
//
// Replace mode is safe because every ordering query on gallery_collection_items
// uses the full (position IS NULL, position, added_at, image_id) sequence that
// v2 covers, and the reorder UPDATE filters by the (collection_id, image_id)
// primary key — no query relies on the old (collection_id, position) shape or
// on a bare ORDER BY position. Net write cost is ~0% (one index replaced by
// another) versus +12% when the two coexist.
//
// It is a repeatable ensure rather than a schema_migrations version because
// HandshakeSchema pins the shared schema version at ExpectedSchemaVersion;
// CREATE/DROP INDEX IF NOT EXISTS keep repeated startups and old-database
// upgrades safe. The position column (added by migration 42) is required, so
// older databases are skipped until that migration has run. Rollback requires
// recreating the old index (it was introduced by migration 42) before dropping
// v2.
func ensureGalleryCollectionItemsOrderV2Index(ctx context.Context, conn *sql.Conn) error {
	cols, err := tableColumns(ctx, conn, "gallery_collection_items")
	if err != nil {
		return err
	}
	if !cols["position"] {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order_v2
			ON gallery_collection_items(collection_id, (position IS NULL), position, added_at, image_id)
	`); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_gallery_collection_items_order`)
	return err
}

func rebuildGalleryFilterOptions(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `DELETE FROM gallery_filter_options`); err != nil {
		return err
	}
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	now := utils.UTCNow(time.Now())
	fields := [][2]string{
		{"model", "model"},
		{"preset", "api_preset_name"},
		{"size", "size"},
	}
	for _, f := range fields {
		kind, col := f[0], f[1]
		if !cols[col] {
			continue
		}
		query := fmt.Sprintf(`
			INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at)
			SELECT ?, TRIM(%s) AS value, COUNT(*) AS ref_count, ?
			FROM gallery_entries
			WHERE %s IS NOT NULL AND TRIM(%s) != ''
			GROUP BY TRIM(%s)
		`, col, col, col, col)
		if _, err := conn.ExecContext(ctx, query, kind, now); err != nil {
			return err
		}
	}
	return nil
}

func migrationBaselineLegacySchema(_ context.Context, _ *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	return nil
}

func migrationGalleryFilterOptions(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS gallery_filter_options (
			kind TEXT NOT NULL,
			value TEXT NOT NULL,
			ref_count INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL,
			PRIMARY KEY(kind, value)
		)
	`); err != nil {
		return err
	}
	return rebuildGalleryFilterOptions(ctx, conn)
}

func migrationThumbnailJobs(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS thumbnail_jobs (
			filename TEXT PRIMARY KEY,
			status TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			lease_owner TEXT,
			lease_expires_at TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			error TEXT
		)
	`); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_thumbnail_jobs_claim
			ON thumbnail_jobs(status, lease_expires_at, created_at)
	`)
	return err
}

func migrationGalleryKeysetIndex(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	if err := ensureGallerySortSeqColumn(ctx, conn); err != nil {
		return err
	}
	return ensureGalleryKeysetIndexes(ctx, conn)
}

func migrationGallerySortFilterIndexes(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	if err := ensureGallerySortSeqColumn(ctx, conn); err != nil {
		return err
	}
	return ensureGallerySortSeqFilterIndexes(ctx, conn)
}

func migrationGalleryPageAnchors(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS gallery_meta (
			key TEXT PRIMARY KEY,
			value INTEGER NOT NULL
		)`,
		`INSERT OR IGNORE INTO gallery_meta (key, value) VALUES ('gallery_version', 0)`,
		`CREATE TABLE IF NOT EXISTS gallery_page_anchors (
			query_key TEXT NOT NULL,
			page_size INTEGER NOT NULL,
			page INTEGER NOT NULL,
			sort_seq INTEGER NOT NULL,
			image_id TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			gallery_version INTEGER NOT NULL,
			PRIMARY KEY(query_key, page_size, page)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gallery_page_anchors_lookup
			ON gallery_page_anchors(query_key, page_size, gallery_version, page)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrationAccessFailures(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS access_failures (
			client_ip TEXT PRIMARY KEY,
			failure_count INTEGER NOT NULL DEFAULT 0,
			first_failed_at REAL NOT NULL,
			last_failed_at REAL NOT NULL
		)
	`); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_access_failures_last_failed_at
			ON access_failures(last_failed_at)
	`)
	return err
}

func migrationAPIPresetsSchema(ctx context.Context, conn *sql.Conn, cfg *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "api_presets")
	if err != nil {
		return err
	}
	if !cols["default_model"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN default_model TEXT`); err != nil {
			return err
		}
	}
	if !cols["default_response_format"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN default_response_format TEXT NOT NULL DEFAULT 'url'`); err != nil {
			return err
		}
	}
	respModel := ""
	if cfg != nil {
		respModel = strings.TrimSpace(cfg.DefaultResponsesModel)
	}
	if _, err := conn.ExecContext(ctx, `
		UPDATE api_presets
		SET default_model = CASE
			WHEN api_path = ? AND ? != '' THEN ?
			ELSE ?
		END
		WHERE default_model IS NULL OR trim(default_model) = ''
	`, apipaths.ResponsesAPIPath, respModel, respModel, apipaths.DefaultImageModel); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `
		UPDATE api_presets
		SET default_response_format = ?
		WHERE default_response_format IS NULL
			OR trim(default_response_format) NOT IN ('', 'url', 'b64_json')
	`, apipaths.DefaultResponseFormat)
	return err
}

func migrationGalleryEntrySchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	addCols := []struct {
		name string
		stmt string
	}{
		{"favorite", `ALTER TABLE gallery_entries ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0`},
		{"bytes", `ALTER TABLE gallery_entries ADD COLUMN bytes INTEGER`},
		{"thumbnail_filename", `ALTER TABLE gallery_entries ADD COLUMN thumbnail_filename TEXT`},
		{"completed_at", `ALTER TABLE gallery_entries ADD COLUMN completed_at TEXT`},
		{"sha256", `ALTER TABLE gallery_entries ADD COLUMN sha256 TEXT`},
	}
	for _, c := range addCols {
		if !cols[c.name] {
			if _, err := conn.ExecContext(ctx, c.stmt); err != nil {
				return err
			}
		}
	}
	if err := ensureGallerySortSeqColumn(ctx, conn); err != nil {
		return err
	}
	if err := ensureGalleryKeysetIndexes(ctx, conn); err != nil {
		return err
	}
	if err := ensureGallerySortSeqFilterIndexes(ctx, conn); err != nil {
		return err
	}
	cols, err = tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	idxChecks := []struct {
		col string
		sql string
	}{
		{"favorite", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_favorite_created_at ON gallery_entries(favorite, created_at DESC, sort_seq DESC)`},
		{"model", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_model_created_at ON gallery_entries(model, created_at DESC, sort_seq DESC)`},
		{"api_preset_name", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_preset_created_at ON gallery_entries(api_preset_name, created_at DESC, sort_seq DESC)`},
		{"size", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_size_created_at ON gallery_entries(size, created_at DESC, sort_seq DESC)`},
		{"created_at", `CREATE INDEX IF NOT EXISTS idx_gallery_entries_created_at ON gallery_entries(created_at DESC, sort_seq DESC)`},
	}
	for _, c := range idxChecks {
		if cols[c.col] {
			if _, err := conn.ExecContext(ctx, c.sql); err != nil {
				return err
			}
		}
	}
	if cols["filename"] && cols["bytes"] {
		if _, err := conn.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_gallery_entries_missing_bytes_filename
				ON gallery_entries(filename) WHERE bytes IS NULL
		`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_gallery_entries_filename_bytes
				ON gallery_entries(filename, bytes) WHERE bytes IS NOT NULL
		`); err != nil {
			return err
		}
	}
	return nil
}

func migrationGenerateJobsSchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	for _, c := range []string{"stage_timings_json", "images_json", "webhook_url"} {
		if !cols[c] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE generate_jobs ADD COLUMN %s TEXT", c)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationGalleryJobsSchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_jobs")
	if err != nil {
		return err
	}
	if !cols["pending_upload_count"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE gallery_jobs ADD COLUMN pending_upload_count INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	return nil
}

func migrationR2SyncStateSchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "r2_sync_state")
	if err != nil {
		return err
	}
	for _, c := range []string{"etag", "last_remote_seen_at"} {
		if !cols[c] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE r2_sync_state ADD COLUMN %s TEXT", c)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationPromptSnippetsSchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "prompt_snippets")
	if err != nil {
		return err
	}
	if !cols["favorite"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE prompt_snippets ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_prompt_snippets_favorite_updated_at
			ON prompt_snippets(favorite DESC, updated_at DESC)
	`)
	return err
}

func migrationGalleryAIMetadataSchema(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	_, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS gallery_ai_metadata (
			image_id TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			prompt TEXT NOT NULL DEFAULT '',
			analysis_json TEXT NOT NULL DEFAULT '{}',
			model TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			FOREIGN KEY(image_id) REFERENCES gallery_entries(id) ON DELETE CASCADE
		)
	`)
	return err
}

func migrationGenerateJobCounts(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	for _, col := range []string{"completed_count", "success_count", "failure_count"} {
		if !cols[col] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE generate_jobs ADD COLUMN %s INTEGER", col)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationBackgroundColumn(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, tbl := range []string{"gallery_entries", "generate_jobs"} {
		cols, err := tableColumns(ctx, conn, tbl)
		if err != nil {
			return err
		}
		if !cols["background"] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN background TEXT", tbl)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationGenerateJobUsageCostColumns(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, tbl := range []string{"generate_jobs", "image_job_units"} {
		cols, err := tableColumns(ctx, conn, tbl)
		if err != nil {
			return err
		}
		for _, col := range []string{"usage_json", "cost_json"} {
			if !cols[col] {
				if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s TEXT", tbl, col)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func migrationGenerateJobStreamingColumns(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	for _, col := range []string{"streaming", "partial_images"} {
		if !cols[col] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE generate_jobs ADD COLUMN %s INTEGER", col)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationImageJobUnitLeaseFencing(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "image_job_units")
	if err != nil {
		return err
	}
	if !cols["claim_token"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN claim_token TEXT`); err != nil {
			return err
		}
	}
	if !cols["attempts"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_image_job_units_running_count`); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_image_job_units_running_count
			ON image_job_units(claim_expires_at)
			WHERE status = 'running'
	`)
	return err
}

func migrationPerformanceIndexes(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_image_job_units_active_status
			ON image_job_units(status)
			WHERE status IN ('queued', 'running')`,
		`CREATE INDEX IF NOT EXISTS idx_worker_heartbeats_last_seen
			ON worker_heartbeats(last_seen_at)`,
		`CREATE INDEX IF NOT EXISTS idx_gallery_jobs_kind_path
			ON gallery_jobs(kind, path)
			WHERE path IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_access_failures_last_failed_client
			ON access_failures(last_failed_at, client_ip)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrationGenerateJobMaskColumn(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	if !cols["mask_applied"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE generate_jobs ADD COLUMN mask_applied INTEGER`)
		return err
	}
	return nil
}

func migrationAPIPresetSupportsMask(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "api_presets")
	if err != nil {
		return err
	}
	if !cols["supports_mask"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN supports_mask INTEGER NOT NULL DEFAULT 1`)
		return err
	}
	return nil
}

func migrationGalleryMaskCoverage(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	if !cols["mask_coverage"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE gallery_entries ADD COLUMN mask_coverage REAL`)
		return err
	}
	return nil
}

func migrationGalleryMaskCoverageIndex(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	_, err := conn.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_gallery_entries_masked_sort_seq_id
			ON gallery_entries(sort_seq DESC, id DESC)
			WHERE mask_coverage IS NOT NULL
	`)
	return err
}

func migrationMaskPasteBack(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	galCols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	if !galCols["paste_back"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE gallery_entries ADD COLUMN paste_back TEXT`); err != nil {
			return err
		}
	}
	if !galCols["paste_back_scale"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE gallery_entries ADD COLUMN paste_back_scale REAL`); err != nil {
			return err
		}
	}
	jobCols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	if !jobCols["paste_back"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE generate_jobs ADD COLUMN paste_back INTEGER`); err != nil {
			return err
		}
	}
	return nil
}

func migrationImageTrace(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	fields := [][2]string{
		{"sent_prompt", "TEXT"},
		{"revised_prompt", "TEXT"},
		{"reported_size", "TEXT"},
		{"reported_quality", "TEXT"},
		{"upstream_duration_ms", "INTEGER"},
		{"chroma_status", "TEXT"},
	}
	for _, f := range fields {
		if !cols[f[0]] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE gallery_entries ADD COLUMN %s %s", f[0], f[1])); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationGalleryCollections(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS gallery_collections (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			position INTEGER NOT NULL DEFAULT 0,
			is_default INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_gallery_collections_single_default
			ON gallery_collections(is_default)
			WHERE is_default = 1`,
		`CREATE TABLE IF NOT EXISTS gallery_collection_items (
			collection_id TEXT NOT NULL,
			image_id TEXT NOT NULL,
			added_at TEXT NOT NULL,
			PRIMARY KEY(collection_id, image_id),
			FOREIGN KEY(collection_id) REFERENCES gallery_collections(id) ON DELETE CASCADE,
			FOREIGN KEY(image_id) REFERENCES gallery_entries(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_image
			ON gallery_collection_items(image_id)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrationAPIPresetPromptGuard(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "api_presets")
	if err != nil {
		return err
	}
	if !cols["prompt_guard"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN prompt_guard INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	return nil
}

func migrationGalleryDiagnostics(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_entries")
	if err != nil {
		return err
	}
	if !cols["diagnostics"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE gallery_entries ADD COLUMN diagnostics TEXT`)
		return err
	}
	return nil
}

func migrationGenerateJobPresetID(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	if !cols["api_preset_id"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE generate_jobs ADD COLUMN api_preset_id TEXT`)
		return err
	}
	return nil
}

func migrationAgentConversations(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS agent_conversations (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			title_is_auto INTEGER NOT NULL DEFAULT 1,
			message_count INTEGER NOT NULL DEFAULT 0,
			turn_count INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_conversations_updated
			ON agent_conversations(updated_at DESC)`,
		`CREATE TABLE IF NOT EXISTS agent_turns (
			id TEXT PRIMARY KEY,
			conversation_id TEXT NOT NULL,
			round_no INTEGER NOT NULL,
			client_turn_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'queued'
				CHECK (status IN ('queued', 'running', 'completed', 'failed', 'cancelled', 'interrupted')),
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			lease_owner TEXT,
			lease_expires_at TEXT,
			rounds_used INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			image_params_json TEXT NOT NULL DEFAULT '{}',
			error_message TEXT,
			user_message_id TEXT,
			assistant_message_id TEXT,
			created_at TEXT NOT NULL,
			started_at TEXT,
			finished_at TEXT,
			FOREIGN KEY(conversation_id) REFERENCES agent_conversations(id) ON DELETE CASCADE,
			UNIQUE(conversation_id, client_turn_id),
			UNIQUE(conversation_id, round_no)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_turns_single_active
			ON agent_turns(conversation_id)
			WHERE status IN ('queued', 'running')`,
		`CREATE INDEX IF NOT EXISTS idx_agent_turns_status_lease
			ON agent_turns(status, lease_expires_at)`,
		`CREATE TABLE IF NOT EXISTS agent_messages (
			id TEXT PRIMARY KEY,
			conversation_id TEXT NOT NULL,
			turn_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			round_no INTEGER NOT NULL,
			role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
			text TEXT NOT NULL DEFAULT '',
			blocks_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT 'complete',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			FOREIGN KEY(conversation_id) REFERENCES agent_conversations(id) ON DELETE CASCADE,
			FOREIGN KEY(turn_id) REFERENCES agent_turns(id) ON DELETE CASCADE,
			UNIQUE(conversation_id, seq)
		)`,
		`CREATE TABLE IF NOT EXISTS agent_message_images (
			id TEXT PRIMARY KEY,
			conversation_id TEXT NOT NULL,
			turn_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			round_no INTEGER NOT NULL,
			image_index INTEGER NOT NULL,
			role TEXT NOT NULL CHECK (role IN ('input', 'output')),
			ref_label TEXT NOT NULL,
			image_id TEXT,
			job_id TEXT,
			item_id TEXT,
			prompt TEXT NOT NULL DEFAULT '',
			mode TEXT NOT NULL DEFAULT 'generate',
			status TEXT NOT NULL DEFAULT 'pending'
				CHECK (status IN ('pending', 'succeeded', 'failed', 'cancelled')),
			error TEXT,
			created_at TEXT NOT NULL,
			FOREIGN KEY(conversation_id) REFERENCES agent_conversations(id) ON DELETE CASCADE,
			FOREIGN KEY(turn_id) REFERENCES agent_turns(id) ON DELETE CASCADE,
			FOREIGN KEY(message_id) REFERENCES agent_messages(id) ON DELETE CASCADE,
			FOREIGN KEY(image_id) REFERENCES gallery_entries(id) ON DELETE SET NULL,
			UNIQUE(conversation_id, ref_label)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_image ON agent_message_images(image_id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_message ON agent_message_images(message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_turn ON agent_message_images(turn_id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_job ON agent_message_images(job_id)`,
		`CREATE TABLE IF NOT EXISTS agent_turn_events (
			turn_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			type TEXT NOT NULL,
			data_json TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY(turn_id, seq),
			FOREIGN KEY(turn_id) REFERENCES agent_turns(id) ON DELETE CASCADE
		)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrationAgentPerformanceIndexes(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_conversation_order
			ON agent_message_images(conversation_id, round_no, role, image_index)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_message_images_pending
			ON agent_message_images(turn_id) WHERE status = 'pending'`,
		`CREATE INDEX IF NOT EXISTS idx_agent_turns_finished
			ON agent_turns(finished_at) WHERE finished_at IS NOT NULL`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrationAPIPresetProvider(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "api_presets")
	if err != nil {
		return err
	}
	if !cols["provider_kind"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN provider_kind TEXT NOT NULL DEFAULT 'openai'`); err != nil {
			return err
		}
	}
	if !cols["provider_config"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE api_presets ADD COLUMN provider_config TEXT`); err != nil {
			return err
		}
	}
	return nil
}

func migrationImageJobUnitRecovery(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "image_job_units")
	if err != nil {
		return err
	}
	if !cols["remote_json"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN remote_json TEXT`); err != nil {
			return err
		}
	}
	if !cols["checkpointed"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN checkpointed INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !cols["recovery_count"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN recovery_count INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

func migrationImageJobUnitDiagnostics(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "image_job_units")
	if err != nil {
		return err
	}
	if !cols["diagnostics_json"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE image_job_units ADD COLUMN diagnostics_json TEXT`)
		return err
	}
	return nil
}

func migrationImageJobPreviewContext(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "generate_jobs")
	if err != nil {
		return err
	}
	for _, col := range []string{"unit_statuses_json", "agent_turn_id", "agent_conversation_id"} {
		if !cols[col] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE generate_jobs ADD COLUMN %s TEXT", col)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationAgentBranches(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	turnCols, err := tableColumns(ctx, conn, "agent_turns")
	if err != nil {
		return err
	}
	if !turnCols["parent_turn_id"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE agent_turns ADD COLUMN parent_turn_id TEXT REFERENCES agent_turns(id)`); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, `SELECT id, conversation_id FROM agent_turns ORDER BY conversation_id, round_no`)
		if err != nil {
			return err
		}
		type turnPair struct{ id, convID string }
		var pairs []turnPair
		for rows.Next() {
			var p turnPair
			if err := rows.Scan(&p.id, &p.convID); err != nil {
				_ = rows.Close()
				return err
			}
			pairs = append(pairs, p)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		parents := make(map[string]string)
		for _, p := range pairs {
			var parentVal any
			if prev, ok := parents[p.convID]; ok {
				parentVal = prev
			}
			if _, err := conn.ExecContext(ctx, `UPDATE agent_turns SET parent_turn_id = ? WHERE id = ?`, parentVal, p.id); err != nil {
				return err
			}
			parents[p.convID] = p.id
		}
	}

	convCols, err := tableColumns(ctx, conn, "agent_conversations")
	if err != nil {
		return err
	}
	if !convCols["selected_turn_id"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE agent_conversations ADD COLUMN selected_turn_id TEXT REFERENCES agent_turns(id) ON DELETE SET NULL`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE agent_conversations SET selected_turn_id = (SELECT id FROM agent_turns WHERE conversation_id = agent_conversations.id ORDER BY round_no DESC LIMIT 1)`); err != nil {
			return err
		}
	}
	if !convCols["branch_revision"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE agent_conversations ADD COLUMN branch_revision INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_agent_turns_parent ON agent_turns(conversation_id, parent_turn_id)`)
	return err
}

func migrationAgentSearch(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "agent_turns")
	if err != nil {
		return err
	}
	if !cols["web_search_enabled"] {
		_, err := conn.ExecContext(ctx, `ALTER TABLE agent_turns ADD COLUMN web_search_enabled INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	return nil
}

func migrationAgentExecutionSnapshot(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "agent_turns")
	if err != nil {
		return err
	}
	if !cols["execution_snapshot_json"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE agent_turns ADD COLUMN execution_snapshot_json TEXT NOT NULL DEFAULT '{}'`); err != nil {
			return err
		}
	}
	return nil
}

func migrationImage26Metadata(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	fields := [][2]string{
		{"complexity", "TEXT"},
		{"frame_count", "INTEGER"},
		{"frame_duration_ms", "INTEGER"},
		{"markup_applied", "INTEGER"},
	}
	for _, tbl := range []string{"gallery_entries", "generate_jobs"} {
		cols, err := tableColumns(ctx, conn, tbl)
		if err != nil {
			return err
		}
		for _, f := range fields {
			if !cols[f[0]] {
				if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tbl, f[0], f[1])); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func migrationSafetyIdentifier(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, tbl := range []string{"gallery_entries", "generate_jobs"} {
		cols, err := tableColumns(ctx, conn, tbl)
		if err != nil {
			return err
		}
		if !cols["safety_identifier"] {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN safety_identifier TEXT", tbl)); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrationGalleryCollectionAssets(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	cols, err := tableColumns(ctx, conn, "gallery_collections")
	if err != nil {
		return err
	}
	if !cols["asset_alias"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE gallery_collections ADD COLUMN asset_alias TEXT`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			CREATE UNIQUE INDEX IF NOT EXISTS idx_gallery_collections_asset_alias
				ON gallery_collections(asset_alias COLLATE NOCASE)
				WHERE asset_alias IS NOT NULL
		`); err != nil {
			return err
		}
	}
	itemCols, err := tableColumns(ctx, conn, "gallery_collection_items")
	if err != nil {
		return err
	}
	if !itemCols["position"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE gallery_collection_items ADD COLUMN position INTEGER`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order
				ON gallery_collection_items(collection_id, position)
		`); err != nil {
			return err
		}
	}
	return nil
}

func migrationAgentAssetRefs(ctx context.Context, conn *sql.Conn, _ *config.Config, logger *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS agent_message_asset_refs (
			id TEXT PRIMARY KEY,
			conversation_id TEXT NOT NULL,
			turn_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			position INTEGER NOT NULL,
			alias TEXT NOT NULL,
			collection_id TEXT,
			FOREIGN KEY(conversation_id) REFERENCES agent_conversations(id) ON DELETE CASCADE,
			FOREIGN KEY(turn_id) REFERENCES agent_turns(id) ON DELETE CASCADE,
			FOREIGN KEY(message_id) REFERENCES agent_messages(id) ON DELETE CASCADE,
			UNIQUE(message_id, position)
		)`,
		`CREATE TABLE IF NOT EXISTS agent_message_asset_ref_images (
			asset_ref_id TEXT NOT NULL,
			input_image_row_id TEXT NOT NULL,
			position INTEGER NOT NULL,
			explicit INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (asset_ref_id, input_image_row_id),
			FOREIGN KEY(asset_ref_id) REFERENCES agent_message_asset_refs(id) ON DELETE CASCADE,
			FOREIGN KEY(input_image_row_id) REFERENCES agent_message_images(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_asset_refs_message ON agent_message_asset_refs(message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_asset_ref_images_row ON agent_message_asset_ref_images(input_image_row_id)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return backfillAgentAssetRefs(ctx, conn, logger)
}

func backfillAgentAssetRefs(ctx context.Context, conn *sql.Conn, logger *slog.Logger) error {
	rows, err := conn.QueryContext(ctx, `
		SELECT id, conversation_id, turn_id, blocks_json
		FROM agent_messages
		WHERE role = 'user' AND blocks_json LIKE '%asset_refs%'
	`)
	if err != nil {
		return err
	}
	type msgRow struct {
		id, convID, turnID, blocksJSON string
	}
	var legacy []msgRow
	for rows.Next() {
		var r msgRow
		var blocks sql.NullString
		if err := rows.Scan(&r.id, &r.convID, &r.turnID, &blocks); err != nil {
			_ = rows.Close()
			return err
		}
		r.blocksJSON = blocks.String
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, msg := range legacy {
		rawBlocks := msg.blocksJSON
		if rawBlocks == "" {
			rawBlocks = "[]"
		}
		var blocks []map[string]any
		if err := json.Unmarshal([]byte(rawBlocks), &blocks); err != nil {
			continue
		}
		position := 0
		for _, block := range blocks {
			if block == nil {
				continue
			}
			typ, _ := block["type"].(string)
			if typ != "asset_refs" {
				continue
			}
			refID, _ := block["id"].(string)
			if refID == "" {
				refID = randomHex16()
			}
			alias, _ := block["alias"].(string)
			var collectionID any
			if cid, ok := block["collection_id"].(string); ok && cid != "" {
				collectionID = cid
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT OR IGNORE INTO agent_message_asset_refs
					(id, conversation_id, turn_id, message_id, position, alias, collection_id)
				VALUES (?, ?, ?, ?, ?, ?, ?)
			`, refID, msg.convID, msg.turnID, msg.id, position, alias, collectionID); err != nil {
				return err
			}
			position++

			explicit := make(map[string]bool)
			if rawExp, ok := block["explicit_refs"].([]any); ok {
				for _, item := range rawExp {
					if label, ok := item.(string); ok {
						explicit[label] = true
					}
				}
			}
			memberPosition := 0
			if rawRefs, ok := block["refs"].([]any); ok {
				for _, item := range rawRefs {
					label, ok := item.(string)
					if !ok {
						continue
					}
					var inputRowID string
					err := conn.QueryRowContext(ctx, `
						SELECT id FROM agent_message_images
						WHERE conversation_id = ? AND ref_label = ? AND role = 'input'
					`, msg.convID, label).Scan(&inputRowID)
					if errors.Is(err, sql.ErrNoRows) {
						if logger != nil {
							logger.Warn("Skipping asset ref member: no matching input image in conversation",
								slog.String("ref_label", label),
								slog.String("conversation_id", msg.convID),
							)
						}
						continue
					}
					if err != nil {
						return err
					}
					expInt := 0
					if explicit[label] {
						expInt = 1
					}
					if _, err := conn.ExecContext(ctx, `
						INSERT OR IGNORE INTO agent_message_asset_ref_images
							(asset_ref_id, input_image_row_id, position, explicit)
						VALUES (?, ?, ?, ?)
					`, refID, inputRowID, memberPosition, expInt); err != nil {
						return err
					}
					memberPosition++
				}
			}
		}
	}
	return nil
}

func migrationAgentAdmissionControl(ctx context.Context, conn *sql.Conn, _ *config.Config, _ *slog.Logger) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS agent_admission_ledger (
			turn_id TEXT PRIMARY KEY,
			client_ip TEXT NOT NULL,
			created_at TEXT NOT NULL,
			tracked_cost_usd REAL NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_admission_ledger_client_created
			ON agent_admission_ledger(client_ip, created_at)`,
		`CREATE TRIGGER IF NOT EXISTS agent_admission_cost_unit_insert
		AFTER INSERT ON image_job_units FOR EACH ROW
		WHEN NEW.cost_json IS NOT NULL
		BEGIN
			UPDATE agent_admission_ledger
			SET tracked_cost_usd = MAX(0, tracked_cost_usd + COALESCE(json_extract(NEW.cost_json, '$.estimated_cost_usd'), 0))
			WHERE turn_id = (SELECT agent_turn_id FROM generate_jobs WHERE job_id = NEW.parent_job_id);
		END`,
		`CREATE TRIGGER IF NOT EXISTS agent_admission_cost_unit_update
		AFTER UPDATE OF cost_json ON image_job_units FOR EACH ROW
		WHEN NEW.cost_json IS NOT NULL OR OLD.cost_json IS NOT NULL
		BEGIN
			UPDATE agent_admission_ledger
			SET tracked_cost_usd = MAX(0, tracked_cost_usd
				+ COALESCE(json_extract(NEW.cost_json, '$.estimated_cost_usd'), 0)
				- COALESCE(json_extract(OLD.cost_json, '$.estimated_cost_usd'), 0))
			WHERE turn_id = (SELECT agent_turn_id FROM generate_jobs WHERE job_id = NEW.parent_job_id);
		END`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
