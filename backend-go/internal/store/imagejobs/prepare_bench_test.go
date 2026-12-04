package imagejobs

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

// claimProbeSQL mirrors the real claim statement (5 CTEs + UPDATE ... RETURNING).
var claimProbeSQL = `
	WITH
		running_count(value) AS (
			SELECT COUNT(*) FROM image_job_units
			WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
		),
		expired_candidate(unit_id, priority) AS (
			SELECT unit_id, 0 FROM image_job_units
			WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
			  AND (attempts < ? OR (checkpointed = 1 AND recovery_count < ?))
			ORDER BY claim_expires_at ASC, created_at ASC, unit_index ASC
			LIMIT 1
		),
		queued_candidate(unit_id, priority) AS (
			SELECT unit_id, 1 FROM image_job_units
			WHERE status = 'queued'
			ORDER BY created_at ASC, unit_index ASC
			LIMIT 1
		),
		candidate(unit_id, priority) AS (
			SELECT unit_id, priority FROM expired_candidate
			UNION ALL
			SELECT unit_id, priority FROM queued_candidate
			ORDER BY priority ASC
			LIMIT 1
		)
	UPDATE image_job_units
	SET status = 'running',
		claimed_by = ?,
		claim_token = ?,
		attempts = attempts + 1,
		recovery_count = recovery_count + CASE WHEN status = 'running' THEN 1 ELSE 0 END,
		claim_expires_at = ?,
		stage = COALESCE(NULLIF(stage, 'queued'), stage),
		message = COALESCE(message, 'Running image unit'),
		started_at = COALESCE(started_at, ?),
		updated_at = ?
	WHERE unit_id = (SELECT unit_id FROM candidate)
	  AND (SELECT value FROM running_count) < ?
	RETURNING ` + imageJobUnitColumnsSQL

func openClaimBenchConn(b *testing.B) *sql.Conn {
	b.Helper()
	raw, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(1)
	conn, err := raw.Conn(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "schema.sql"))
	if err != nil {
		b.Fatal(err)
	}
	var cleanLines []string
	for _, line := range strings.Split(string(schemaBytes), "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "--") || (strings.HasPrefix(tr, "CREATE TABLE") && strings.Contains(tr, "gallery_entries_fts_")) {
			continue
		}
		cleanLines = append(cleanLines, line)
	}
	if _, err := conn.ExecContext(context.Background(), strings.Join(cleanLines, "\n")); err != nil {
		b.Fatal(err)
	}
	return conn
}

func BenchmarkPrepareClaimStatement(b *testing.B) {
	conn := openClaimBenchConn(b)
	ctx := context.Background()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		stmt, err := conn.PrepareContext(ctx, claimProbeSQL)
		if err != nil {
			b.Fatal(err)
		}
		_ = stmt.Close()
	}
}

func BenchmarkExecClaimStatementMiss(b *testing.B) {
	conn := openClaimBenchConn(b)
	ctx := context.Background()
	const now = "2026-12-04T00:00:00.000000+00:00"
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := conn.ExecContext(ctx, claimProbeSQL, now, now, 2, 3, "w", "tok", now, now, now, 10)
		if err != nil {
			b.Fatal(err)
		}
	}
}
