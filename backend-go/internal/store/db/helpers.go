package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// DefaultInClauseChunkSize mirrors SQLITE_IN_CLAUSE_CHUNK_SIZE = 900.
const DefaultInClauseChunkSize = 900

// UniqueSQLiteValues deduplicates non-empty/non-whitespace values preserving first-seen order.
func UniqueSQLiteValues(values []string) []string {
	unique := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if _, exists := seen[v]; exists {
			continue
		}
		seen[v] = struct{}{}
		unique = append(unique, v)
	}
	return unique
}

// IterSQLiteInChunks splits deduplicated values into chunks bounded by chunkSize.
func IterSQLiteInChunks(values []string, chunkSize int) [][]string {
	unique := UniqueSQLiteValues(values)
	if len(unique) == 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = DefaultInClauseChunkSize
	}
	chunks := make([][]string, 0, (len(unique)+chunkSize-1)/chunkSize)
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunks = append(chunks, unique[start:end])
	}
	return chunks
}

var isoLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

// CoerceISODatetime parses Python isoformat() timestamps (treating naive timestamps as UTC).
func CoerceISODatetime(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range isoLayouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// GetGalleryVersion reads gallery_meta['gallery_version'] on conn (returning 0 if absent).
func GetGalleryVersion(ctx context.Context, conn *sql.Conn) (int64, error) {
	var val sql.NullInt64
	err := conn.QueryRowContext(
		ctx,
		`SELECT CAST(value AS INTEGER) FROM gallery_meta WHERE key = 'gallery_version'`,
	).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !val.Valid {
		return 0, nil
	}
	return val.Int64, nil
}
