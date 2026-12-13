package catalog

import (
	"context"
	"time"
)

type TelegramImportStats struct {
	Active, Queued                            int64
	TodayCompleted, TodayFailed, TodaySkipped int64
	TotalCompleted                            int64
}

// CountTelegramImports counts tasks across all senders and bot identities.
// Repeated forwards can share a job, so count duplicate skips on receipts.
func (c *Catalog) CountTelegramImports(ctx context.Context, now time.Time) (TelegramImportStats, error) {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	end := start.AddDate(0, 0, 1)
	var stats TelegramImportStats
	err := c.db.QueryRowContext(ctx, `
SELECT COUNT(CASE WHEN state IN ('queued','downloading','validating','saving') THEN 1 END),
       COUNT(CASE WHEN state='queued' THEN 1 END),
       COUNT(CASE WHEN state='completed' AND stage!='duplicate' AND finished_at>=?1 AND finished_at<?2 THEN 1 END),
       COUNT(CASE WHEN state='failed' AND finished_at>=?1 AND finished_at<?2 THEN 1 END),
       COUNT(CASE WHEN state='completed' AND stage!='duplicate' THEN 1 END),
       (SELECT COALESCE(SUM(json_array_length(duplicate_job_ids)),0)
        FROM telegram_receipts WHERE created_at>=?1 AND created_at<?2 AND duplicate_job_ids!='[]')
FROM remote_upload_jobs
WHERE `+telegramImportFilter, start.UnixMilli(), end.UnixMilli()).Scan(
		&stats.Active, &stats.Queued, &stats.TodayCompleted, &stats.TodayFailed, &stats.TotalCompleted, &stats.TodaySkipped,
	)
	return stats, err
}

// TelegramQueueAhead uses the same source lane and eligibility as ClaimNextImportJobByKind.
func (c *Catalog) TelegramQueueAhead(ctx context.Context, job *RemoteUploadJob) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM remote_upload_jobs
        WHERE source_kind=? AND sequence<? AND cancel_requested=0 AND
        (state IN ('downloading','validating','saving') OR (state='queued' AND next_attempt<=?))`,
		job.SourceKind, job.Sequence, time.Now().UnixMilli()).Scan(&count)
	return count, err
}
