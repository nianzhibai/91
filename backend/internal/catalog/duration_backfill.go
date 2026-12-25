package catalog

import (
	"context"
	"time"
)

// Older duration-only failures were written into thumbnail_status. Repair that
// legacy state once; missing duration itself is sufficient to admit backfill.
func (c *Catalog) migrateLegacyDurationBackfill(ctx context.Context) error {
	value, err := c.GetSetting(ctx, durationBackfillFinishRoundMarker, "")
	if err != nil || value == "1" {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE videos SET thumbnail_status = 'ready', thumbnail_failures = 0
        WHERE COALESCE(thumbnail_url, '') != '' AND thumbnail_status IN ('failed', 'skipped')`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at) VALUES (?, '1', ?)
        ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, durationBackfillFinishRoundMarker, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
