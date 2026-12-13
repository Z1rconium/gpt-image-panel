package gallery

import (
	"context"
	"database/sql"
)

const (
	// galleryAnchorRecycleBatch bounds each opportunistic recycle pass so a
	// version bump never pays for a large delete in one statement.
	galleryAnchorRecycleBatch = 256
	// galleryAnchorTotalCap bounds the anchor table across versions: stale
	// rows accumulate because lookups only ever match the current version and
	// insert-like mutations bump the version without clearing the table.
	galleryAnchorTotalCap = 4096
)

// recycleStaleGalleryPageAnchorsOnConn opportunistically reclaims stale deep-page
// anchors on the connection of an in-flight write transaction: one small batch of
// rows anchored under older gallery versions plus a total-capacity trim. Stale rows
// are unreachable for lookups (they match the current version only), so early
// recycling never changes query results; reseeded anchors recompute on demand.
// Cheap and bounded; invoked on version bumps. Best-effort: failures are ignored.
func recycleStaleGalleryPageAnchorsOnConn(ctx context.Context, conn *sql.Conn, galleryVersion int64) {
	_ = recycleGalleryPageAnchorsWithLimits(ctx, conn, galleryVersion, galleryAnchorRecycleBatch, galleryAnchorTotalCap)
}

// recycleGalleryPageAnchorsWithLimits deletes up to batch stale-version rows
// (oldest updated first) and, when the table exceeds totalCap, trims the same
// batch size. Returns the first error encountered.
func recycleGalleryPageAnchorsWithLimits(ctx context.Context, conn *sql.Conn, galleryVersion int64, batch, totalCap int) error {
	if batch <= 0 {
		return nil
	}
	if _, err := conn.ExecContext(
		ctx,
		`DELETE FROM gallery_page_anchors WHERE rowid IN (
		   SELECT rowid FROM gallery_page_anchors
		   WHERE gallery_version != ?
		   ORDER BY updated_at ASC, page DESC
		   LIMIT ?
		 )`,
		galleryVersion, batch,
	); err != nil {
		return err
	}
	if totalCap <= 0 {
		return nil
	}
	var total int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_page_anchors`).Scan(&total); err != nil {
		return err
	}
	excess := int(total) - totalCap
	if excess <= 0 {
		return nil
	}
	if excess > batch {
		excess = batch
	}
	_, err := conn.ExecContext(
		ctx,
		`DELETE FROM gallery_page_anchors WHERE rowid IN (
		   SELECT rowid FROM gallery_page_anchors
		   ORDER BY updated_at ASC, page DESC
		   LIMIT ?
		 )`,
		excess,
	)
	return err
}
