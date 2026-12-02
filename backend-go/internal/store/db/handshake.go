package db

import (
	"context"
	"database/sql"
	"fmt"
)

// ExpectedSchemaVersion is the exact schema_migrations version shared with Python v2.0.1.
const ExpectedSchemaVersion = 43

// HandshakeSchema verifies that schema_migrations contains versions 1..ExpectedSchemaVersion
// and probes FTS5 availability on gallery_entries_fts.
func (d *DB) HandshakeSchema(ctx context.Context) error {
	var ftsOK bool
	err := d.Read(ctx, func(conn *sql.Conn) error {
		var tableExists int
		err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`,
		).Scan(&tableExists)
		if err != nil {
			return fmt.Errorf("check schema_migrations table: %w", err)
		}
		if tableExists == 0 {
			return fmt.Errorf("schema_migrations table does not exist (Python must initialize schema)")
		}

		rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version ASC`)
		if err != nil {
			return fmt.Errorf("query schema_migrations: %w", err)
		}
		defer func() { _ = rows.Close() }()

		seen := make(map[int]bool, ExpectedSchemaVersion)
		maxVer := 0
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				return fmt.Errorf("scan schema_migrations version: %w", err)
			}
			seen[v] = true
			if v > maxVer {
				maxVer = v
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate schema_migrations: %w", err)
		}
		if maxVer != ExpectedSchemaVersion {
			return fmt.Errorf("schema_migrations max version mismatch: got %d, want %d", maxVer, ExpectedSchemaVersion)
		}
		for v := 1; v <= ExpectedSchemaVersion; v++ {
			if !seen[v] {
				return fmt.Errorf("schema_migrations missing version %d (expected 1..%d)", v, ExpectedSchemaVersion)
			}
		}

		var ftsTable int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'gallery_entries_fts'`,
		).Scan(&ftsTable); err != nil {
			return fmt.Errorf("check gallery_entries_fts: %w", err)
		}
		if ftsTable > 0 {
			var dummy int
			if err := conn.QueryRowContext(
				ctx,
				`SELECT COUNT(*) FROM gallery_entries_fts WHERE gallery_entries_fts MATCH '"probe"'`,
			).Scan(&dummy); err == nil {
				ftsOK = true
			}
		}
		return nil
	}, WithMetricName("handshake_schema"), WithNoRetry())
	if err != nil {
		return err
	}
	d.ftsAvailable.Store(ftsOK)
	return nil
}
