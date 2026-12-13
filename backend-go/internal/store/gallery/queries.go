package gallery

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	galleryColumnsSQL = `id, prompt, size, filename, thumbnail_filename, created_at, completed_at,
		image_width, image_height, sent_prompt, revised_prompt, reported_size, reported_quality,
		upstream_duration_ms, chroma_status, diagnostics, model, quality, output_format,
		output_compression, complexity, frame_count, frame_duration_ms, markup_applied,
		background, response_format, n, api_path, api_preset_name, duration, favorite,
		bytes, sha256, sort_seq, mask_coverage, paste_back, paste_back_scale, safety_identifier`

	galleryCountCacheSeconds          = 2 * time.Second
	galleryCountCacheMaxSize          = 512
	galleryTotalBytesCacheSeconds     = 2 * time.Second
	galleryTotalBytesCacheMaxSize     = 512
	galleryPageAnchorIntervalPages    = 100
	galleryPageAnchorSmallOffsetLimit = 10000
	galleryPageAnchorMaxPerQuery      = 256
	galleryBoundedWindowLimit         = 800
	galleryBoundedWindowMinKnownTotal = 150
)

var (
	// ErrInvalidCursorDirection indicates direction is neither "next" nor "prev".
	ErrInvalidCursorDirection = errors.New("Invalid gallery cursor direction")
	// ErrCursorRequired indicates empty cursor string.
	ErrCursorRequired = errors.New("Gallery cursor is required")
	// ErrInvalidCursor indicates malformed base64/JSON cursor.
	ErrInvalidCursor = errors.New("Invalid gallery cursor")
)

// Store provides gallery read, pagination, path resolution, and collection queries.
type Store struct {
	db *db.DB

	mu                   sync.Mutex
	countCache           map[string]cachedInt64
	countCacheOrder      []string
	totalBytesCache      map[string]cachedInt64
	totalBytesCacheOrder []string
	filterCacheVer       int64
	filterCacheSet       bool
	filterCacheOpts      galleryschema.GalleryFilterOptions
}

type cachedInt64 struct {
	expiresAt time.Time
	value     int64
}

// storeCachedInt64 inserts or refreshes an entry in an insertion-ordered
// int64 cache, evicting the oldest half once maxSize is exceeded. Eviction
// keeps hot recent filters alive instead of dropping the whole cache.
func storeCachedInt64(
	cache map[string]cachedInt64,
	order *[]string,
	maxSize int,
	key string,
	ttl time.Duration,
	value int64,
) {
	if _, exists := cache[key]; !exists {
		*order = append(*order, key)
	}
	cache[key] = cachedInt64{expiresAt: time.Now().Add(ttl), value: value}
	if len(cache) > maxSize {
		drop := len(*order) / 2
		for _, k := range (*order)[:drop] {
			delete(cache, k)
		}
		*order = append((*order)[:0], (*order)[drop:]...)
	}
}

// NewStore creates a gallery Store.
func NewStore(database *db.DB) *Store {
	return &Store{
		db:              database,
		countCache:      make(map[string]cachedInt64),
		totalBytesCache: make(map[string]cachedInt64),
	}
}

type galleryRow struct {
	entry   galleryschema.GalleryEntry
	sortSeq int64
}

type galleryRowScanner struct {
	id                 string
	prompt             string
	size               string
	filename           string
	thumbFilename      sql.NullString
	createdAt          string
	completedAt        sql.NullString
	imageWidth         sql.NullInt64
	imageHeight        sql.NullInt64
	sentPrompt         sql.NullString
	revisedPrompt      sql.NullString
	reportedSize       sql.NullString
	reportedQuality    sql.NullString
	upstreamDurationMs sql.NullInt64
	chromaStatus       sql.NullString
	diagnosticsJSON    sql.NullString
	model              sql.NullString
	quality            sql.NullString
	outputFormat       sql.NullString
	outputCompression  sql.NullInt64
	complexity         sql.NullString
	frameCount         sql.NullInt64
	frameDurationMs    sql.NullInt64
	markupApplied      sql.NullInt64
	background         sql.NullString
	responseFormat     sql.NullString
	nVal               sql.NullString
	apiPath            sql.NullString
	apiPresetName      sql.NullString
	duration           sql.NullString
	favorite           sql.NullInt64
	bytesVal           sql.NullInt64
	sha256Val          sql.NullString
	sortSeq            sql.NullInt64
	maskCoverage       sql.NullFloat64
	pasteBack          sql.NullString
	pasteBackScale     sql.NullFloat64
	safetyIdentifier   sql.NullString
	dest               [38]any
}

func (s *galleryRowScanner) bind() []any {
	s.dest = [38]any{
		&s.id,
		&s.prompt,
		&s.size,
		&s.filename,
		&s.thumbFilename,
		&s.createdAt,
		&s.completedAt,
		&s.imageWidth,
		&s.imageHeight,
		&s.sentPrompt,
		&s.revisedPrompt,
		&s.reportedSize,
		&s.reportedQuality,
		&s.upstreamDurationMs,
		&s.chromaStatus,
		&s.diagnosticsJSON,
		&s.model,
		&s.quality,
		&s.outputFormat,
		&s.outputCompression,
		&s.complexity,
		&s.frameCount,
		&s.frameDurationMs,
		&s.markupApplied,
		&s.background,
		&s.responseFormat,
		&s.nVal,
		&s.apiPath,
		&s.apiPresetName,
		&s.duration,
		&s.favorite,
		&s.bytesVal,
		&s.sha256Val,
		&s.sortSeq,
		&s.maskCoverage,
		&s.pasteBack,
		&s.pasteBackScale,
		&s.safetyIdentifier,
	}
	return s.dest[:]
}

func (s *galleryRowScanner) materialize() galleryRow {
	r := galleryRow{
		entry: galleryschema.GalleryEntry{
			ID:                 s.id,
			Prompt:             s.prompt,
			Size:               s.size,
			Filename:           s.filename,
			ThumbnailFilename:  nullStrPtr(s.thumbFilename),
			CreatedAt:          s.createdAt,
			CompletedAt:        nullStrPtr(s.completedAt),
			ImageWidth:         nullIntPtr(s.imageWidth),
			ImageHeight:        nullIntPtr(s.imageHeight),
			SentPrompt:         nullStrPtr(s.sentPrompt),
			RevisedPrompt:      nullStrPtr(s.revisedPrompt),
			ReportedSize:       nullStrPtr(s.reportedSize),
			ReportedQuality:    nullStrPtr(s.reportedQuality),
			UpstreamDurationMs: nullIntPtr(s.upstreamDurationMs),
			ChromaStatus:       nullStrPtr(s.chromaStatus),
			Diagnostics:        normalizeDiagnostics(s.diagnosticsJSON),
			Model:              nullStrPtr(s.model),
			Quality:            nullStrPtr(s.quality),
			OutputFormat:       nullStrPtr(s.outputFormat),
			OutputCompression:  nullIntPtr(s.outputCompression),
			Complexity:         nullStrPtr(s.complexity),
			FrameCount:         nullIntPtr(s.frameCount),
			FrameDurationMs:    nullIntPtr(s.frameDurationMs),
			Background:         nullStrPtr(s.background),
			ResponseFormat:     nullStrPtr(s.responseFormat),
			APIPath:            nullStrPtr(s.apiPath),
			APIPresetName:      nullStrPtr(s.apiPresetName),
			Duration:           nullStrPtr(s.duration),
			Favorite:           s.favorite.Int64 != 0,
			PasteBack:          nullStrPtr(s.pasteBack),
			SafetyIdentifier:   nullStrPtr(s.safetyIdentifier),
		},
		sortSeq: s.sortSeq.Int64,
	}
	if s.markupApplied.Valid {
		b := s.markupApplied.Int64 != 0
		r.entry.MarkupApplied = &b
	}
	if s.nVal.Valid {
		if parsed, err := strconv.Atoi(s.nVal.String); err == nil {
			r.entry.N = &parsed
		}
	}
	if s.bytesVal.Valid {
		v := s.bytesVal.Int64
		r.entry.Bytes = &v
	}
	if s.maskCoverage.Valid {
		v := s.maskCoverage.Float64
		r.entry.MaskCoverage = &v
	}
	if s.pasteBackScale.Valid {
		v := s.pasteBackScale.Float64
		r.entry.PasteBackScale = &v
	}
	return r
}

func scanGalleryRow(scanner interface{ Scan(...any) error }) (galleryRow, error) {
	var s galleryRowScanner
	if err := scanner.Scan(s.bind()...); err != nil {
		return galleryRow{}, err
	}
	return s.materialize(), nil
}

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	i := int(v.Int64)
	return &i
}

func normalizeDiagnostics(raw sql.NullString) []string {
	if !raw.Valid || raw.String == "" {
		return []string{}
	}
	var parsed []any
	if err := json.Unmarshal([]byte(raw.String), &parsed); err != nil {
		return []string{}
	}
	out := make([]string, 0, min(16, len(parsed)))
	for _, item := range parsed {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
			if len(out) >= 16 {
				break
			}
		}
	}
	return out
}

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func hydrateEntry(cfg *config.Config, entry *galleryschema.GalleryEntry, thumbStatusMap map[string]string, now time.Time) {
	resolvedImagesDir, resolvedThumbsDir := media.ResolvedMediaDirs(cfg)
	hydrateEntryWithResolvedDirs(cfg, entry, thumbStatusMap, now, resolvedImagesDir, resolvedThumbsDir)
}

func resolveEntryThumbnailAndURLs(
	cfg *config.Config,
	entry *galleryschema.GalleryEntry,
	now time.Time,
	resolvedImagesDir string,
	resolvedThumbsDir string,
) bool {
	thumbReady := false
	thumbName := ""
	if entry.ThumbnailFilename != nil {
		if _, ok, isReg := media.SafeThumbnailPathInResolvedDir(resolvedThumbsDir, *entry.ThumbnailFilename); !ok {
			entry.ThumbnailFilename = nil
		} else {
			thumbName = strings.TrimSpace(*entry.ThumbnailFilename)
			thumbReady = isReg
		}
	}

	if thumbName == "" {
		if derived, ok := media.ThumbnailFilenameForImage(entry.Filename); ok {
			thumbName = derived
			if _, ok, isReg := media.SafeThumbnailPathInResolvedDir(resolvedThumbsDir, thumbName); ok {
				thumbReady = isReg
			}
		}
	}

	if thumbReady {
		entry.ThumbnailStatus = "ready"
	} else {
		entry.ThumbnailStatus = "missing"
	}

	if _, ok := media.SafeImagePathInResolvedDir(resolvedImagesDir, entry.Filename); ok {
		entry.ImageURL, entry.ThumbnailURL = media.MediaURLsForValidatedFilename(cfg, entry.Filename, now)
	}
	return thumbReady
}

func hydrateEntryWithResolvedDirs(
	cfg *config.Config,
	entry *galleryschema.GalleryEntry,
	thumbStatusMap map[string]string,
	now time.Time,
	resolvedImagesDir string,
	resolvedThumbsDir string,
) {
	thumbReady := resolveEntryThumbnailAndURLs(cfg, entry, now, resolvedImagesDir, resolvedThumbsDir)
	if !thumbReady && entry.Filename != "" && thumbStatusMap != nil {
		if status, ok := thumbStatusMap[entry.Filename]; ok && status != "" {
			entry.ThumbnailStatus = status
		}
	}
}

// EncodeGalleryCursor encodes (sort_seq, id) as unpadded urlsafe base64 JSON matching Python encode_gallery_cursor.
func EncodeGalleryCursor(sortSeq int64, imageID string) string {
	payload, _ := json.Marshal(struct {
		SortSeq int64  `json:"sort_seq"`
		ID      string `json:"id"`
	}{
		SortSeq: sortSeq,
		ID:      imageID,
	})
	return base64.RawURLEncoding.EncodeToString(payload)
}

// DecodeGalleryCursor decodes an encoded gallery pagination cursor.
func DecodeGalleryCursor(cursor string) (int64, string, error) {
	raw := strings.TrimSpace(cursor)
	if raw == "" {
		return 0, "", ErrCursorRequired
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		// Also accept padded base64url just in case a caller pads it.
		decoded, err = base64.URLEncoding.DecodeString(raw)
		if err != nil {
			return 0, "", ErrInvalidCursor
		}
	}
	var payload struct {
		SortSeq *int64  `json:"sort_seq"`
		ID      *string `json:"id"`
	}
	if err := json.Unmarshal(decoded, &payload); err != nil || payload.SortSeq == nil || payload.ID == nil || *payload.ID == "" {
		return 0, "", ErrInvalidCursor
	}
	return *payload.SortSeq, *payload.ID, nil
}

func combineWhere(whereSQL, clause string) string {
	if whereSQL != "" {
		return whereSQL + " AND " + clause
	}
	return " WHERE " + clause
}

func cacheKey(dbFile string, galleryVersion int64, queryKey string) string {
	return fmt.Sprintf("%s|%d|%s", dbFile, galleryVersion, queryKey)
}

func (s *Store) getThumbnailStatusMapOnConn(ctx context.Context, conn *sql.Conn, rows []galleryRow) (map[string]string, error) {
	filenames := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.entry.Filename != "" {
			filenames = append(filenames, r.entry.Filename)
		}
	}
	return s.getThumbnailStatusMapForFilenamesOnConn(ctx, conn, filenames)
}

func (s *Store) getThumbnailStatusMapForFilenamesOnConn(ctx context.Context, conn *sql.Conn, filenames []string) (map[string]string, error) {
	if len(filenames) == 0 {
		return nil, nil
	}

	nowStr := utils.UTCNow(time.Now().UTC())
	out := make(map[string]string)
	for _, chunk := range db.IterSQLiteInChunks(filenames, db.DefaultInClauseChunkSize) {
		placeholders := strings.Repeat("?, ", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, fn := range chunk {
			args[i] = fn
		}
		qRows, err := conn.QueryContext(
			ctx,
			`SELECT filename, status, lease_expires_at FROM thumbnail_jobs WHERE filename IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for qRows.Next() {
			var fn, status string
			var leaseExpires sql.NullString
			if err := qRows.Scan(&fn, &status, &leaseExpires); err != nil {
				_ = qRows.Close()
				return nil, err
			}
			if status == "queued" || (status == "running" && leaseExpires.String > nowStr) {
				out[fn] = "queued"
			}
		}
		if err := qRows.Err(); err != nil {
			_ = qRows.Close()
			return nil, err
		}
		_ = qRows.Close()
	}
	return out, nil
}

func (s *Store) getGalleryCountOnConn(
	ctx context.Context,
	conn *sql.Conn,
	dbFile string,
	galleryVersion int64,
	whereSQL string,
	params []any,
	queryKey string,
) (int, error) {
	ck := cacheKey(dbFile, galleryVersion, queryKey)
	now := time.Now()
	s.mu.Lock()
	if entry, ok := s.countCache[ck]; ok && now.Before(entry.expiresAt) {
		s.mu.Unlock()
		return int(entry.value), nil
	}
	s.mu.Unlock()

	var total int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`+whereSQL, params...).Scan(&total); err != nil {
		return 0, err
	}

	s.mu.Lock()
	storeCachedInt64(s.countCache, &s.countCacheOrder, galleryCountCacheMaxSize, ck, galleryCountCacheSeconds, total)
	s.mu.Unlock()
	return int(total), nil
}

func (s *Store) getGalleryTotalBytesOnConn(
	ctx context.Context,
	conn *sql.Conn,
	dbFile string,
	galleryVersion int64,
	whereSQL string,
	params []any,
	queryKey string,
) (int64, error) {
	ck := cacheKey(dbFile, galleryVersion, queryKey)
	now := time.Now()
	s.mu.Lock()
	if entry, ok := s.totalBytesCache[ck]; ok && now.Before(entry.expiresAt) {
		s.mu.Unlock()
		return entry.value, nil
	}
	s.mu.Unlock()

	innerWhere := combineWhere(whereSQL, "bytes IS NOT NULL")
	var totalBytes int64
	err := conn.QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(bytes), 0) AS total_bytes
		 FROM (
		   SELECT filename, MAX(bytes) AS bytes
		   FROM gallery_entries
		   `+innerWhere+`
		   GROUP BY filename
		 )`,
		params...,
	).Scan(&totalBytes)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	storeCachedInt64(s.totalBytesCache, &s.totalBytesCacheOrder, galleryTotalBytesCacheMaxSize, ck, galleryTotalBytesCacheSeconds, totalBytes)
	s.mu.Unlock()
	return totalBytes, nil
}

func (s *Store) getFilterOptionsOnConn(
	ctx context.Context,
	conn *sql.Conn,
	galleryVersion int64,
) (galleryschema.GalleryFilterOptions, error) {
	s.mu.Lock()
	if s.filterCacheSet && s.filterCacheVer == galleryVersion {
		cached := s.filterCacheOpts
		s.mu.Unlock()
		return cached, nil
	}
	s.mu.Unlock()

	opts := galleryschema.GalleryFilterOptions{
		Models:  []string{},
		Presets: []string{},
		Sizes:   []string{},
	}
	for _, pair := range []struct {
		kind   string
		target *[]string
	}{
		{"model", &opts.Models},
		{"preset", &opts.Presets},
		{"size", &opts.Sizes},
	} {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT value FROM gallery_filter_options
			 WHERE kind = ? AND ref_count > 0
			 ORDER BY LOWER(value) ASC`,
			pair.kind,
		)
		if err != nil {
			return opts, err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				_ = rows.Close()
				return opts, err
			}
			if v != "" {
				*pair.target = append(*pair.target, v)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return opts, err
		}
		_ = rows.Close()
	}

	s.mu.Lock()
	s.filterCacheVer = galleryVersion
	s.filterCacheSet = true
	s.filterCacheOpts = opts
	s.mu.Unlock()
	return opts, nil
}

func queryGalleryRowsOnConn(
	ctx context.Context,
	conn *sql.Conn,
	sqlStr string,
	args []any,
	capHint int,
) ([]galleryRow, error) {
	rows, err := conn.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var (
		out  []galleryRow
		scan *galleryRowScanner
		dest []any
	)
	for rows.Next() {
		if scan == nil {
			scan = new(galleryRowScanner)
			dest = scan.bind()
			if capHint > 0 {
				out = make([]galleryRow, 0, capHint)
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, scan.materialize())
	}
	return out, rows.Err()
}

func (s *Store) storeGalleryPageAnchorBestEffort(
	ctx context.Context,
	queryKey string,
	pageSize int,
	galleryVersion int64,
	page int,
	row galleryRow,
) {
	if page < 1 {
		return
	}
	_ = s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		curVer, err := db.GetGalleryVersion(ctx, conn)
		if err != nil {
			return err
		}
		if curVer != galleryVersion {
			return nil
		}
		nowStr := utils.UTCNow(time.Now().UTC())
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_page_anchors (
			   query_key, page_size, page, sort_seq, image_id, created_at, updated_at, gallery_version
			 )
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(query_key, page_size, page) DO UPDATE SET
			   sort_seq = excluded.sort_seq,
			   image_id = excluded.image_id,
			   updated_at = excluded.updated_at,
			   gallery_version = excluded.gallery_version`,
			queryKey, pageSize, page, row.sortSeq, row.entry.ID, nowStr, nowStr, galleryVersion,
		); err != nil {
			return err
		}

		staleRows, err := conn.QueryContext(
			ctx,
			`SELECT page FROM gallery_page_anchors
			 WHERE query_key = ? AND page_size = ? AND gallery_version = ?
			 ORDER BY updated_at DESC, page DESC
			 LIMIT -1 OFFSET ?`,
			queryKey, pageSize, galleryVersion, galleryPageAnchorMaxPerQuery,
		)
		if err != nil {
			return err
		}
		var stalePages []any
		for staleRows.Next() {
			var p int
			if err := staleRows.Scan(&p); err != nil {
				_ = staleRows.Close()
				return err
			}
			stalePages = append(stalePages, p)
		}
		_ = staleRows.Close()

		if len(stalePages) > 0 {
			placeholders := strings.Repeat("?, ", len(stalePages)-1) + "?"
			delArgs := append([]any{queryKey, pageSize, galleryVersion}, stalePages...)
			_, _ = conn.ExecContext(
				ctx,
				`DELETE FROM gallery_page_anchors
				 WHERE query_key = ? AND page_size = ? AND gallery_version = ?
				   AND page IN (`+placeholders+`)`,
				delArgs...,
			)
		}
		return nil
	})
}

func shouldTryBoundedWindow(plan galleryFilterPlan, countsKnown bool, total int) bool {
	if !plan.canUseBoundedWindow {
		return false
	}
	if countsKnown {
		return total >= galleryBoundedWindowMinKnownTotal
	}
	return true
}

func queryPromptBoundedWindowOnConn(
	ctx context.Context,
	conn *sql.Conn,
	plan galleryFilterPlan,
	extraClause string,
	extraArgs []any,
	orderBySQL string,
	windowLimit int,
	need int,
) ([]galleryRow, bool, error) {
	windowWhere := plan.baseWhereSQL
	if extraClause != "" {
		windowWhere = combineWhere(windowWhere, extraClause)
	}
	args := make([]any, 0, len(plan.baseParams)+len(extraArgs)+3)
	args = append(args, plan.baseParams...)
	args = append(args, extraArgs...)
	args = append(args, windowLimit, plan.promptLikeParam, need)

	sqlStr := `WITH w AS (
		SELECT ` + galleryColumnsSQL + `
		FROM gallery_entries ` + windowWhere + `
		ORDER BY ` + orderBySQL + `
		LIMIT ?
	)
	SELECT ` + galleryColumnsSQL + `
	FROM w
	WHERE prompt COLLATE NOCASE LIKE ? ESCAPE '\'
	LIMIT ?`

	rows, err := queryGalleryRowsOnConn(ctx, conn, sqlStr, args, need)
	if err != nil {
		return nil, false, err
	}
	if len(rows) < need {
		return nil, false, nil
	}
	return rows, true, nil
}

func (s *Store) getGalleryPageRowsByAnchorOnConn(
	ctx context.Context,
	conn *sql.Conn,
	plan galleryFilterPlan,
	countsKnown bool,
	total int,
	queryKey string,
	page, pageSize, limit int,
	galleryVersion int64,
	timingsMs map[string]float64,
) ([]galleryRow, error) {
	started := time.Now()
	var anchorPage int
	var anchorSortSeq int64
	var anchorID string
	err := conn.QueryRowContext(
		ctx,
		`SELECT page, sort_seq, image_id
		 FROM gallery_page_anchors
		 WHERE query_key = ? AND page_size = ? AND gallery_version = ? AND page <= ?
		 ORDER BY page DESC
		 LIMIT 1`,
		queryKey, pageSize, galleryVersion, page,
	).Scan(&anchorPage, &anchorSortSeq, &anchorID)

	hasAnchor := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	interval := galleryPageAnchorIntervalPages
	anchorGap := interval + 1
	if hasAnchor {
		anchorGap = page - anchorPage
	}
	anchoredByOffset := false

	if !hasAnchor || anchorGap > interval {
		seedPage := max(1, ((page-1)/interval)*interval)
		if seedPage >= page {
			seedPage = max(1, page-1)
		}
		seedOffset := (seedPage - 1) * pageSize
		seedArgs := append(append([]any{}, plan.execParams...), 1, seedOffset)
		seedRows, err := queryGalleryRowsOnConn(
			ctx,
			conn,
			`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+plan.execWhereSQL+` ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			seedArgs,
			1,
		)
		if err != nil {
			return nil, err
		}
		if len(seedRows) == 0 {
			timingsMs["anchor_ms"] = roundMs(time.Since(started))
			timingsMs["anchor_scan_rows"] = 0
			return nil, nil
		}
		s.storeGalleryPageAnchorBestEffort(ctx, queryKey, pageSize, galleryVersion, seedPage, seedRows[0])
		anchorPage = seedPage
		anchorSortSeq = seedRows[0].sortSeq
		anchorID = seedRows[0].entry.ID
		anchoredByOffset = true
	}

	pageDelta := max(0, page-anchorPage)
	var scanned []galleryRow
	var result []galleryRow
	keysetWhere := combineWhere(plan.execWhereSQL, "(sort_seq, id) < (?, ?)")

	if pageDelta == 0 {
		usedWindow := false
		if shouldTryBoundedWindow(plan, countsKnown, total) {
			wRows, ok, err := queryPromptBoundedWindowOnConn(
				ctx, conn, plan,
				"(sort_seq, id) <= (?, ?)", []any{anchorSortSeq, anchorID},
				"sort_seq DESC, id DESC",
				galleryBoundedWindowLimit, limit,
			)
			if err != nil {
				return nil, err
			}
			if ok {
				scanned = wRows
				result = scanned
				if len(result) > limit {
					result = result[:limit]
				}
				usedWindow = true
			}
		}
		if !usedWindow {
			exactWhere := combineWhere(plan.execWhereSQL, "sort_seq = ? AND id = ?")
			exactArgs := append(append([]any{}, plan.execParams...), anchorSortSeq, anchorID)
			exactRows, err := queryGalleryRowsOnConn(
				ctx,
				conn,
				`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+exactWhere+` LIMIT 1`,
				exactArgs,
				1,
			)
			if err != nil {
				return nil, err
			}
			afterLimit := max(0, limit-len(exactRows))
			afterArgs := append(append([]any{}, plan.execParams...), anchorSortSeq, anchorID, afterLimit)
			afterRows, err := queryGalleryRowsOnConn(
				ctx,
				conn,
				`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+keysetWhere+` ORDER BY sort_seq DESC, id DESC LIMIT ?`,
				afterArgs,
				afterLimit,
			)
			if err != nil {
				return nil, err
			}
			scanned = append(exactRows, afterRows...)
			if len(scanned) > limit {
				result = scanned[:limit]
			} else {
				result = scanned
			}
		}
	} else {
		rowsToSkip := pageDelta*pageSize - 1
		afterArgs := append(append([]any{}, plan.execParams...), anchorSortSeq, anchorID, limit, rowsToSkip)
		var err error
		scanned, err = queryGalleryRowsOnConn(
			ctx,
			conn,
			`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+keysetWhere+` ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			afterArgs,
			limit,
		)
		if err != nil {
			return nil, err
		}
		result = scanned
	}

	if len(result) > 0 {
		s.storeGalleryPageAnchorBestEffort(ctx, queryKey, pageSize, galleryVersion, page, result[0])
	}

	timingsMs["anchor_ms"] = roundMs(time.Since(started))
	// anchor_scan_rows reports rows materialized into Go; SQLite still traverses OFFSET within the anchored range.
	timingsMs["anchor_scan_rows"] = float64(len(scanned))
	if anchoredByOffset {
		timingsMs["anchor_seeded_by_offset"] = 1
	}
	return result, nil
}

func roundMs(d time.Duration) float64 {
	return float64(int64(d.Seconds()*100000+0.5)) / 100
}

// PageOptions configures GetGalleryPage.
type PageOptions struct {
	Page                 int
	PageSize             int
	Filters              *Filters
	IncludeTotalBytes    bool
	IncludeCounts        bool
	IncludeFilterOptions bool
	Cursor               string
	Direction            string
}

// PageResult returns the response payload and query diagnostics.
type PageResult struct {
	Response              galleryschema.GalleryResponse
	QueryElapsedMs        float64
	TimingsMs             map[string]float64
	CountsIncluded        bool
	FilterOptionsIncluded bool
}

// GetGalleryPage executes gallery pagination with keyset cursors, deep-page anchors,
// optional counts, optional total_bytes, and materialized filter options.
func (s *Store) GetGalleryPage(ctx context.Context, opts PageOptions) (*PageResult, error) {
	reqPage := max(1, opts.Page)
	pageSize := max(1, opts.PageSize)
	dir := strings.ToLower(strings.TrimSpace(opts.Direction))
	if dir == "" {
		dir = "next"
	}
	if dir != "next" && dir != "prev" {
		return nil, ErrInvalidCursorDirection
	}

	var hasCursor bool
	var cursorSortSeq int64
	var cursorID string
	if trimmedCursor := strings.TrimSpace(opts.Cursor); trimmedCursor != "" {
		var err error
		cursorSortSeq, cursorID, err = DecodeGalleryCursor(trimmedCursor)
		if err != nil {
			return nil, err
		}
		hasCursor = true
	}

	plan := buildGalleryFilterPlan(opts.Filters, s.db.FTSAvailable())
	queryKey := GalleryQueryKeyFromComponents(plan.canonicalWhereSQL, plan.canonicalParams)
	hasFilters := plan.canonicalWhereSQL != ""

	timingsMs := map[string]float64{
		"rows_ms":           0,
		"count_ms":          0,
		"total_bytes_ms":    0,
		"filter_options_ms": 0,
	}

	started := time.Now()
	dbFile := s.db.DatabaseFile()
	cfg := s.db.Config()
	resolvedImagesDir, resolvedThumbsDir := media.ResolvedMediaDirs(cfg)

	var (
		rows   []galleryRow
		result *PageResult
	)
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		galleryVersion, err := db.GetGalleryVersion(ctx, conn)
		if err != nil {
			return err
		}

		effectivePage := reqPage
		total := 0
		totalPages := 1
		pageHasSentinel := false

		if opts.IncludeCounts {
			cStart := time.Now()
			total, err = s.getGalleryCountOnConn(ctx, conn, dbFile, galleryVersion, plan.execWhereSQL, plan.execParams, queryKey)
			if err != nil {
				return err
			}
			timingsMs["count_ms"] = roundMs(time.Since(cStart))
			totalPages = max((total+pageSize-1)/pageSize, 1)
			effectivePage = min(reqPage, totalPages)
		}

		rows = nil
		var hasPrev, hasNext bool

		if opts.IncludeCounts && total == 0 {
			hasPrev = false
			hasNext = false
		} else {
			rStart := time.Now()
			if !hasCursor {
				offset := (effectivePage - 1) * pageSize
				if effectivePage > 1 && offset > galleryPageAnchorSmallOffsetLimit {
					rows, err = s.getGalleryPageRowsByAnchorOnConn(
						ctx, conn, plan, opts.IncludeCounts, total, queryKey,
						effectivePage, pageSize, pageSize+1, galleryVersion, timingsMs,
					)
				} else {
					usedWindow := false
					if effectivePage == 1 && shouldTryBoundedWindow(plan, opts.IncludeCounts, total) {
						var wRows []galleryRow
						wRows, usedWindow, err = queryPromptBoundedWindowOnConn(
							ctx, conn, plan, "", nil,
							"sort_seq DESC, id DESC",
							galleryBoundedWindowLimit, pageSize+1,
						)
						if err != nil {
							return err
						}
						if usedWindow {
							rows = wRows
						}
					}
					if !usedWindow {
						rowCap := pageSize + 1
						if opts.IncludeCounts && total < rowCap {
							rowCap = total
						}
						args := append(append([]any{}, plan.execParams...), pageSize+1, offset)
						rows, err = queryGalleryRowsOnConn(
							ctx, conn,
							`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+plan.execWhereSQL+` ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
							args,
							rowCap,
						)
					}
				}
				if err != nil {
					return err
				}
				pageHasSentinel = len(rows) > pageSize
				hasNext = pageHasSentinel
				if hasNext {
					rows = rows[:pageSize]
				}
				if opts.IncludeCounts {
					hasNext = effectivePage < totalPages
				}
				hasPrev = effectivePage > 1
			} else if dir == "prev" {
				need := pageSize + 2
				var fetched []galleryRow
				usedWindow := false
				if shouldTryBoundedWindow(plan, opts.IncludeCounts, total) {
					fetched, usedWindow, err = queryPromptBoundedWindowOnConn(
						ctx, conn, plan,
						"(sort_seq, id) >= (?, ?)", []any{cursorSortSeq, cursorID},
						"sort_seq ASC, id ASC",
						galleryBoundedWindowLimit, need,
					)
					if err != nil {
						return err
					}
				}
				if !usedWindow {
					cWhere := combineWhere(plan.execWhereSQL, "(sort_seq, id) >= (?, ?)")
					args := append(append([]any{}, plan.execParams...), cursorSortSeq, cursorID, need)
					fetched, err = queryGalleryRowsOnConn(
						ctx, conn,
						`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+cWhere+` ORDER BY sort_seq ASC, id ASC LIMIT ?`,
						args,
						need,
					)
					if err != nil {
						return err
					}
				}

				var rawRows []galleryRow
				needFallbackHasNext := false
				if len(fetched) > 0 && fetched[0].sortSeq == cursorSortSeq && fetched[0].entry.ID == cursorID {
					hasNext = true
					rawRows = fetched[1:]
				} else {
					rawRows = fetched
					needFallbackHasNext = true
				}
				hasPrev = len(rawRows) > pageSize
				if hasPrev {
					rawRows = rawRows[:pageSize]
				}
				// Reverse rows in place to DESC order; fetched has no other consumers.
				slices.Reverse(rawRows)
				rows = rawRows
				if needFallbackHasNext && len(rows) > 0 {
					last := rows[len(rows)-1]
					afterWhere := combineWhere(plan.execWhereSQL, "(sort_seq, id) < (?, ?)")
					afterArgs := append(append([]any{}, plan.execParams...), last.sortSeq, last.entry.ID)
					var dummy int
					err := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries `+afterWhere+` LIMIT 1`, afterArgs...).Scan(&dummy)
					hasNext = err == nil
				}
			} else {
				need := pageSize + 2
				var fetched []galleryRow
				usedWindow := false
				if shouldTryBoundedWindow(plan, opts.IncludeCounts, total) {
					fetched, usedWindow, err = queryPromptBoundedWindowOnConn(
						ctx, conn, plan,
						"(sort_seq, id) <= (?, ?)", []any{cursorSortSeq, cursorID},
						"sort_seq DESC, id DESC",
						galleryBoundedWindowLimit, need,
					)
					if err != nil {
						return err
					}
				}
				if !usedWindow {
					cWhere := combineWhere(plan.execWhereSQL, "(sort_seq, id) <= (?, ?)")
					args := append(append([]any{}, plan.execParams...), cursorSortSeq, cursorID, need)
					fetched, err = queryGalleryRowsOnConn(
						ctx, conn,
						`SELECT `+galleryColumnsSQL+` FROM gallery_entries `+cWhere+` ORDER BY sort_seq DESC, id DESC LIMIT ?`,
						args,
						need,
					)
					if err != nil {
						return err
					}
				}

				if len(fetched) > 0 && fetched[0].sortSeq == cursorSortSeq && fetched[0].entry.ID == cursorID {
					hasPrev = true
					rows = fetched[1:]
				} else {
					rows = fetched
					if len(rows) > 0 {
						first := rows[0]
						beforeWhere := combineWhere(plan.execWhereSQL, "(sort_seq, id) > (?, ?)")
						beforeArgs := append(append([]any{}, plan.execParams...), first.sortSeq, first.entry.ID)
						var dummy int
						err := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries `+beforeWhere+` LIMIT 1`, beforeArgs...).Scan(&dummy)
						hasPrev = err == nil
					}
				}
				hasNext = len(rows) > pageSize
				if hasNext {
					rows = rows[:pageSize]
				}
			}
			timingsMs["rows_ms"] = roundMs(time.Since(rStart))
		}

		if !opts.IncludeCounts {
			add := 0
			if hasNext {
				add = 1
			}
			totalPages = max(reqPage+add, 1)
			effectivePage = reqPage
		}

		if !hasCursor && reqPage == 1 && !hasFilters {
			hasPrev = false
			if !opts.IncludeCounts {
				hasNext = pageHasSentinel
			}
		}

		var totalBytes int64
		if opts.IncludeTotalBytes && !(opts.IncludeCounts && total == 0) {
			bStart := time.Now()
			totalBytes, err = s.getGalleryTotalBytesOnConn(ctx, conn, dbFile, galleryVersion, plan.execWhereSQL, plan.execParams, queryKey)
			if err != nil {
				return err
			}
			timingsMs["total_bytes_ms"] = roundMs(time.Since(bStart))
		}

		filterOpts := galleryschema.GalleryFilterOptions{
			Models:  []string{},
			Presets: []string{},
			Sizes:   []string{},
		}
		if opts.IncludeFilterOptions {
			fStart := time.Now()
			filterOpts, err = s.getFilterOptionsOnConn(ctx, conn, galleryVersion)
			if err != nil {
				return err
			}
			timingsMs["filter_options_ms"] = roundMs(time.Since(fStart))
		}

		var prevCursor, nextCursor *string
		if len(rows) > 0 && hasPrev {
			c := EncodeGalleryCursor(rows[0].sortSeq, rows[0].entry.ID)
			prevCursor = &c
		}
		if len(rows) > 0 && hasNext {
			last := rows[len(rows)-1]
			c := EncodeGalleryCursor(last.sortSeq, last.entry.ID)
			nextCursor = &c
		}

		result = &PageResult{
			Response: galleryschema.GalleryResponse{
				Total:         total,
				TotalBytes:    totalBytes,
				Page:          effectivePage,
				PageSize:      pageSize,
				TotalPages:    totalPages,
				HasPrev:       hasPrev,
				HasNext:       hasNext,
				NextCursor:    nextCursor,
				PrevCursor:    prevCursor,
				FilterOptions: filterOpts,
			},
			TimingsMs:             timingsMs,
			CountsIncluded:        opts.IncludeCounts,
			FilterOptionsIncluded: opts.IncludeFilterOptions,
		}
		return nil
	}, db.WithMetricName("get_gallery_page"))
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	images := make([]galleryschema.GalleryEntry, len(rows))
	var pendingFilenames []string
	var pendingIdx []int
	for i := range rows {
		e := rows[i].entry
		if !resolveEntryThumbnailAndURLs(cfg, &e, now, resolvedImagesDir, resolvedThumbsDir) && e.Filename != "" {
			pendingFilenames = append(pendingFilenames, e.Filename)
			pendingIdx = append(pendingIdx, i)
		}
		images[i] = e
	}
	if len(pendingFilenames) > 0 {
		var thumbStatusMap map[string]string
		if err := s.db.Read(ctx, func(conn *sql.Conn) error {
			var qErr error
			thumbStatusMap, qErr = s.getThumbnailStatusMapForFilenamesOnConn(ctx, conn, pendingFilenames)
			return qErr
		}, db.WithMetricName("get_gallery_thumbnail_status")); err != nil {
			return nil, err
		}
		for _, idx := range pendingIdx {
			if status := thumbStatusMap[images[idx].Filename]; status != "" {
				images[idx].ThumbnailStatus = status
			}
		}
	}
	result.Response.Images = images
	result.QueryElapsedMs = roundMs(time.Since(started))
	return result, nil
}

// GetGalleryEntry fetches a single gallery entry by ID. Returns (nil, nil) if not found.
func (s *Store) GetGalleryEntry(ctx context.Context, imageID string) (*galleryschema.GalleryEntry, error) {
	cfg := s.db.Config()
	var entry *galleryschema.GalleryEntry
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+galleryColumnsSQL+` FROM gallery_entries WHERE id = ?`,
			imageID,
		)
		r, err := scanGalleryRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		thumbStatusMap, err := s.getThumbnailStatusMapOnConn(ctx, conn, []galleryRow{r})
		if err != nil {
			return err
		}
		hydrateEntry(cfg, &r.entry, thumbStatusMap, time.Now().UTC())
		entry = &r.entry
		return nil
	}, db.WithMetricName("get_gallery_entry"))
	return entry, err
}

// GetGalleryEntriesByIDs fetches entries in a chunked query, preserving input order and dropping missing/duplicate IDs.
func (s *Store) GetGalleryEntriesByIDs(ctx context.Context, imageIDs []string) ([]galleryschema.GalleryEntry, error) {
	uniqueIDs := db.UniqueSQLiteValues(imageIDs)
	if len(uniqueIDs) == 0 {
		return []galleryschema.GalleryEntry{}, nil
	}

	cfg := s.db.Config()
	byID := make(map[string]galleryRow, len(uniqueIDs))
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		for _, chunk := range db.IterSQLiteInChunks(uniqueIDs, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?, ", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := queryGalleryRowsOnConn(
				ctx,
				conn,
				`SELECT `+galleryColumnsSQL+` FROM gallery_entries WHERE id IN (`+placeholders+`)`,
				args,
				min(len(chunk), 128),
			)
			if err != nil {
				return err
			}
			for _, r := range rows {
				byID[r.entry.ID] = r
			}
		}
		return nil
	}, db.WithMetricName("get_gallery_entries_by_ids"))
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	resolvedImagesDir, resolvedThumbsDir := media.ResolvedMediaDirs(cfg)
	out := make([]galleryschema.GalleryEntry, 0, len(byID))
	var pendingFilenames []string
	var pendingIdx []int
	for _, id := range uniqueIDs {
		if r, ok := byID[id]; ok {
			e := r.entry
			if !resolveEntryThumbnailAndURLs(cfg, &e, now, resolvedImagesDir, resolvedThumbsDir) && e.Filename != "" {
				pendingFilenames = append(pendingFilenames, e.Filename)
				pendingIdx = append(pendingIdx, len(out))
			}
			out = append(out, e)
		}
	}
	if len(pendingFilenames) > 0 {
		var thumbStatusMap map[string]string
		if err := s.db.Read(ctx, func(conn *sql.Conn) error {
			var qErr error
			thumbStatusMap, qErr = s.getThumbnailStatusMapForFilenamesOnConn(ctx, conn, pendingFilenames)
			return qErr
		}, db.WithMetricName("get_gallery_thumbnail_status")); err != nil {
			return nil, err
		}
		for _, idx := range pendingIdx {
			if status := thumbStatusMap[out[idx].Filename]; status != "" {
				out[idx].ThumbnailStatus = status
			}
		}
	}
	return out, nil
}

// IsGalleryFilenameReferenced checks that filename is a valid image path and referenced in gallery_entries.
func (s *Store) IsGalleryFilenameReferenced(ctx context.Context, filename string) (bool, error) {
	cfg := s.db.Config()
	normalized := strings.TrimSpace(filename)
	if normalized == "" {
		return false, nil
	}
	if _, ok := media.SafeImagePathForConfig(cfg, normalized); !ok {
		return false, nil
	}
	var referenced bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var dummy int
		err := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM gallery_entries WHERE filename = ? LIMIT 1`,
			normalized,
		).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		referenced = true
		return nil
	}, db.WithMetricName("is_gallery_filename_referenced"))
	return referenced, err
}

// ResolveGalleryImagePath validates filename on disk and in gallery_entries.
func (s *Store) ResolveGalleryImagePath(ctx context.Context, filename string) (string, bool, error) {
	cfg := s.db.Config()
	path, ok, regular := media.SafeImageFileForConfig(cfg, filename)
	if !ok || !regular {
		return "", false, nil
	}
	normalized := strings.TrimSpace(filename)
	var referenced bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var dummy int
		err := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM gallery_entries WHERE filename = ? LIMIT 1`,
			normalized,
		).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		referenced = true
		return nil
	}, db.WithMetricName("is_gallery_filename_referenced"))
	if err != nil || !referenced {
		return "", false, err
	}
	return path, true, nil
}

// EnqueueThumbnailJob enqueues a thumbnail_jobs row matching Python _enqueue_thumbnail_job_on_conn.
func (s *Store) EnqueueThumbnailJob(ctx context.Context, filename string, force bool) (bool, error) {
	cfg := s.db.Config()
	normalized := strings.TrimSpace(filename)
	imgPath, ok := media.SafeImagePathForConfig(cfg, normalized)
	if normalized == "" || !ok || !isRegularFile(imgPath) {
		return false, nil
	}

	var enqueued bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		nowStr := utils.UTCNow(time.Now().UTC())
		if !force {
			var status string
			var leaseExpires sql.NullString
			err := conn.QueryRowContext(
				ctx,
				`SELECT status, lease_expires_at FROM thumbnail_jobs WHERE filename = ?`,
				normalized,
			).Scan(&status, &leaseExpires)
			if err == nil {
				if status == "success" || (status == "running" && leaseExpires.String > nowStr) {
					return nil
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO thumbnail_jobs (
			   filename, status, attempts, lease_owner, lease_expires_at, created_at, updated_at, error
			 )
			 VALUES (?, 'queued', 0, NULL, NULL, ?, ?, NULL)
			 ON CONFLICT(filename) DO UPDATE SET
			   status = 'queued',
			   lease_owner = NULL,
			   lease_expires_at = NULL,
			   updated_at = excluded.updated_at,
			   error = NULL`,
			normalized, nowStr, nowStr,
		); err != nil {
			return err
		}
		enqueued = true
		return nil
	}, db.WithMetricName("enqueue_thumbnail_job"))
	return enqueued, err
}

// ResolveGalleryThumbnailPathWithEnqueue resolves a ready thumbnail on disk, or enqueues thumbnail generation when missing.
func (s *Store) ResolveGalleryThumbnailPathWithEnqueue(ctx context.Context, filename string) (string, bool, bool, error) {
	cfg := s.db.Config()
	normalized := strings.TrimSpace(filename)
	if normalized == "" {
		return "", false, false, nil
	}
	imgPath, imgOK, imgRegular := media.SafeImageFileForConfig(cfg, normalized)
	if !imgOK {
		return "", false, false, nil
	}

	var (
		referenced  bool
		storedThumb sql.NullString
	)
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(
			ctx,
			`SELECT thumbnail_filename FROM gallery_entries WHERE filename = ? LIMIT 1`,
			normalized,
		).Scan(&storedThumb)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		referenced = true
		return nil
	}, db.WithMetricName("resolve_gallery_thumbnail"))
	if err != nil || !referenced {
		return "", false, false, err
	}

	thumbFilename, ok := media.ThumbnailFilenameForImage(normalized)
	if !ok {
		return "", false, false, nil
	}
	thumbPath, ok, regular := media.SafeThumbnailPathForConfig(cfg, thumbFilename)
	if ok && regular {
		if !storedThumb.Valid || storedThumb.String != thumbFilename {
			// Ensure gallery_entries.thumbnail_filename is populated (best-effort, matches Python ensure_thumbnail_for_image).
			_ = s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(
					ctx,
					`UPDATE gallery_entries SET thumbnail_filename = ? WHERE filename = ? AND (thumbnail_filename IS NULL OR thumbnail_filename != ?)`,
					thumbFilename, normalized, thumbFilename,
				)
				return err
			})
		}
		return thumbPath, true, false, nil
	}

	// Thumbnail not on disk yet: enqueue thumbnail job if source image exists so dispatcher builds it.
	if imgPath != "" && imgRegular {
		enqueued, err := s.EnqueueThumbnailJob(ctx, normalized, true)
		return "", false, enqueued && err == nil, nil
	}
	return "", false, false, nil
}

// ResolveGalleryThumbnailPath resolves a ready thumbnail on disk, or enqueues thumbnail generation when missing.
func (s *Store) ResolveGalleryThumbnailPath(ctx context.Context, filename string) (string, bool, error) {
	p, ok, _, err := s.ResolveGalleryThumbnailPathWithEnqueue(ctx, filename)
	return p, ok, err
}

// GetGalleryFilterOptions reads materialized filter options from SQLite.
func (s *Store) GetGalleryFilterOptions(ctx context.Context) (galleryschema.GalleryFilterOptions, error) {
	var out galleryschema.GalleryFilterOptions
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		ver, err := db.GetGalleryVersion(ctx, conn)
		if err != nil {
			return err
		}
		out, err = s.getFilterOptionsOnConn(ctx, conn, ver)
		return err
	}, db.WithMetricName("get_gallery_filter_options"))
	return out, err
}

// EnsureGalleryDirHelper keeps filepath import cleanly used when resolving paths.
var _ = filepath.Base
var _ = sort.Strings
