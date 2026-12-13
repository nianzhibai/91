package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	ImportSourceHTTP     = "http"
	ImportSourceTelegram = "telegram"
	ImportSourceYTDLP    = "ytdlp"

	YTDLPOriginTelegram = "telegram"
	YTDLPOriginWeb      = "web"

	TelegramResponseFirstLink = "first_link"
)

// YTDLPSource stores metadata for an external video link imported through yt-dlp.
// Sensitive URL details are cleared from completed/expired jobs and backups.
type YTDLPSource struct {
	Origin        string `json:"origin"`
	BotID         int64  `json:"botId,omitempty"`
	SenderID      int64  `json:"senderId,omitempty"`
	URL           string `json:"url"`
	Extractor     string `json:"extractor,omitempty"`
	ExternalID    string `json:"externalId,omitempty"`
	EntryIndex    int    `json:"entryIndex,omitempty"`
	EntryCount    int    `json:"entryCount,omitempty"`
	GroupKey      string `json:"groupKey,omitempty"`
	GroupTitle    string `json:"groupTitle,omitempty"`
	GroupDate     int64  `json:"groupDate,omitempty"`
	StorageTarget string `json:"storageTarget,omitempty"`
	CustomTitle   string `json:"customTitle,omitempty"`
}

// ExternalMediaEntry describes one resolved video inside a multi-video external post.
type ExternalMediaEntry struct {
	JobID       string
	URL         string
	Extractor   string
	ExternalID  string
	Title       string
	SourceLabel string
}

// ExternalMediaClaimResult reports the outcome of claiming a canonical external identity.
type ExternalMediaClaimResult struct {
	Duplicate        bool
	DuplicateVideoID string
	ActiveJobID      string
}

func (c *Catalog) migrateExternalMediaSources(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS external_media_sources (
  extractor_key TEXT NOT NULL,
  external_id   TEXT NOT NULL,
  job_id        TEXT NOT NULL DEFAULT '',
  video_id      TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL DEFAULT 0,
  updated_at    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (extractor_key, external_id)
 );
 CREATE INDEX IF NOT EXISTS idx_external_media_sources_job
  ON external_media_sources(job_id);
 CREATE INDEX IF NOT EXISTS idx_external_media_sources_video
  ON external_media_sources(video_id);
 `)
	return err
}

func DecodeYTDLPSource(j *RemoteUploadJob) (YTDLPSource, error) {
	var s YTDLPSource
	if j == nil || strings.TrimSpace(j.SourcePayload) == "" {
		return s, errors.New("empty yt-dlp source payload")
	}
	if err := json.Unmarshal([]byte(j.SourcePayload), &s); err != nil {
		return s, err
	}
	if strings.TrimSpace(s.URL) == "" && strings.TrimSpace(j.SourceURL) != "" {
		s.URL = strings.TrimSpace(j.SourceURL)
	}
	if strings.TrimSpace(s.URL) == "" {
		return s, errors.New("invalid yt-dlp source")
	}
	return s, nil
}

func normalizeExternalKey(extractor, externalID string) (string, string) {
	return strings.ToLower(strings.TrimSpace(extractor)), strings.TrimSpace(externalID)
}

// AcceptTelegramExternalLink atomically persists a Telegram receipt and queues a
// yt-dlp import job without blocking the MTProto update loop.
func (c *Catalog) AcceptTelegramExternalLink(
	ctx context.Context,
	receipt TelegramReceipt,
	source *YTDLPSource,
	jobID, sourceLabel string,
	limit int,
) error {
	if source == nil || strings.TrimSpace(source.URL) == "" {
		return errors.New("catalog: yt-dlp source URL is required")
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM telegram_receipts WHERE bot_id=? AND (update_id=? OR (chat_id=? AND message_id=?))`,
		receipt.BotID, receipt.UpdateID, receipt.ChatID, receipt.MessageID,
	).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return tx.Commit()
	}

	if receipt.Response == "" || receipt.Response == TelegramResponseFirstLink {
		var pending int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM remote_upload_jobs WHERE source_kind IN ('telegram','ytdlp') AND state IN ('queued','downloading','validating','saving')`,
		).Scan(&pending); err != nil {
			return err
		}
		if limit > 0 && pending >= limit {
			receipt.Response = TelegramResponseQueueFull
		} else {
			payload, err := json.Marshal(source)
			if err != nil {
				return err
			}
			now := time.Now().UnixMilli()
			label := strings.TrimSpace(sourceLabel)
			if label == "" {
				label = "外部链接"
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO remote_upload_jobs(id,source_kind,source_url,source_payload,source_label,requested_title,tags,state,stage,created_at,updated_at)
				 VALUES(?,?,?,?,?,?,?,'queued','ytdlp_queued',?,?)`,
				jobID, ImportSourceYTDLP, strings.TrimSpace(source.URL), string(payload),
				label, strings.TrimSpace(source.CustomTitle), "[]", now, now,
			); err != nil {
				return err
			}
			receipt.JobID = jobID
		}
	}

	if err := acceptTelegramUpdate(ctx, tx, receipt, nil, "", "", limit); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateYTDLPJobMetadata updates the resolved title, source label, and source
// payload on an active yt-dlp job (for example after metadata probing).
func (c *Catalog) UpdateYTDLPJobMetadata(
	ctx context.Context,
	jobID, resolvedTitle, sourceLabel string,
	source *YTDLPSource,
) error {
	now := time.Now().UnixMilli()
	var payload string
	if source != nil {
		data, err := json.Marshal(source)
		if err != nil {
			return err
		}
		payload = string(data)
	}
	setSQL := `updated_at = ?`
	args := []any{now}
	if strings.TrimSpace(resolvedTitle) != "" {
		setSQL += `, resolved_title = ?`
		args = append(args, strings.TrimSpace(resolvedTitle))
	}
	if strings.TrimSpace(sourceLabel) != "" {
		setSQL += `, source_label = ?`
		args = append(args, strings.TrimSpace(sourceLabel))
	}
	if payload != "" {
		setSQL += `, source_payload = ?`
		args = append(args, payload)
	}
	return c.updateActiveRemoteUpload(ctx, jobID, setSQL, args...)
}

// ClaimExternalMediaSource registers (extractor, externalID) for jobID.
// If the same external item is already saved in videos, jobID is completed as a
// duplicate and its Telegram receipt marks it in duplicate_job_ids.
// If another active job is already downloading the same external item, jobID is
// canceled and its single-job receipt is redirected to the active job.
func (c *Catalog) ClaimExternalMediaSource(
	ctx context.Context,
	jobID, extractor, externalID, resolvedTitle, sourceLabel string,
	source *YTDLPSource,
) (ExternalMediaClaimResult, error) {
	extKey, extID := normalizeExternalKey(extractor, externalID)
	if extKey == "" || extID == "" {
		if err := c.UpdateYTDLPJobMetadata(ctx, jobID, resolvedTitle, sourceLabel, source); err != nil {
			return ExternalMediaClaimResult{}, err
		}
		return ExternalMediaClaimResult{}, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return ExternalMediaClaimResult{}, err
	}
	defer tx.Rollback()

	var currentState string
	var cancelRequested int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT state, cancel_requested FROM remote_upload_jobs WHERE id = ?`,
		jobID,
	).Scan(&currentState, &cancelRequested); err != nil {
		return ExternalMediaClaimResult{}, err
	}
	if cancelRequested != 0 || currentState == RemoteUploadCanceled {
		return ExternalMediaClaimResult{}, ErrRemoteUploadCanceled
	}
	if currentState != RemoteUploadDownloading && currentState != RemoteUploadValidating && currentState != RemoteUploadSaving {
		return ExternalMediaClaimResult{}, ErrRemoteUploadInvalidTransition
	}

	var existingJobID, existingVideoID string
	err = tx.QueryRowContext(
		ctx,
		`SELECT job_id, video_id FROM external_media_sources WHERE extractor_key=? AND external_id=?`,
		extKey, extID,
	).Scan(&existingJobID, &existingVideoID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ExternalMediaClaimResult{}, err
	}

	now := time.Now().UnixMilli()
	if existingVideoID != "" {
		var existingTitle string
		verr := tx.QueryRowContext(ctx, `SELECT title FROM videos WHERE id = ?`, existingVideoID).Scan(&existingTitle)
		if verr == nil {
			title := strings.TrimSpace(existingTitle)
			if title == "" {
				title = strings.TrimSpace(resolvedTitle)
			}
			if err := markJobDuplicateTx(ctx, tx, jobID, existingVideoID, title, sourceLabel, now); err != nil {
				return ExternalMediaClaimResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return ExternalMediaClaimResult{}, err
			}
			return ExternalMediaClaimResult{Duplicate: true, DuplicateVideoID: existingVideoID}, nil
		} else if !errors.Is(verr, sql.ErrNoRows) {
			return ExternalMediaClaimResult{}, verr
		}
	}

	if existingJobID != "" && existingJobID != jobID {
		var otherState string
		jerr := tx.QueryRowContext(ctx, `SELECT state FROM remote_upload_jobs WHERE id = ?`, existingJobID).Scan(&otherState)
		if jerr == nil && (otherState == RemoteUploadQueued || otherState == RemoteUploadDownloading || otherState == RemoteUploadValidating || otherState == RemoteUploadSaving) {
			// Redirect receipts watching this job to the already active job.
			if err := redirectReceiptJobTx(ctx, tx, jobID, existingJobID); err != nil {
				return ExternalMediaClaimResult{}, err
			}
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE remote_upload_jobs
				    SET state = ?, stage = 'deduped', source_url = '', cancel_requested = 0,
				        error_message = '', temp_file = '', final_file = '', completed_video_id = '',
				        updated_at = ?, finished_at = ?
				  WHERE id = ?`,
				RemoteUploadCanceled, now, now, jobID,
			); err != nil {
				return ExternalMediaClaimResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return ExternalMediaClaimResult{}, err
			}
			return ExternalMediaClaimResult{Duplicate: true, ActiveJobID: existingJobID}, nil
		} else if jerr != nil && !errors.Is(jerr, sql.ErrNoRows) {
			return ExternalMediaClaimResult{}, jerr
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO external_media_sources(extractor_key, external_id, job_id, video_id, created_at, updated_at)
		 VALUES(?, ?, ?, '', ?, ?)
		 ON CONFLICT(extractor_key, external_id) DO UPDATE
		   SET job_id = excluded.job_id, video_id = '', updated_at = excluded.updated_at`,
		extKey, extID, jobID, now, now,
	); err != nil {
		return ExternalMediaClaimResult{}, err
	}

	var payload string
	if source != nil {
		source.Extractor = extKey
		source.ExternalID = extID
		data, err := json.Marshal(source)
		if err != nil {
			return ExternalMediaClaimResult{}, err
		}
		payload = string(data)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE remote_upload_jobs
		    SET resolved_title = CASE WHEN ? != '' THEN ? ELSE resolved_title END,
		        source_label = CASE WHEN ? != '' THEN ? ELSE source_label END,
		        source_payload = CASE WHEN ? != '' THEN ? ELSE source_payload END,
		        updated_at = ?
		  WHERE id = ?`,
		strings.TrimSpace(resolvedTitle), strings.TrimSpace(resolvedTitle),
		strings.TrimSpace(sourceLabel), strings.TrimSpace(sourceLabel),
		payload, payload, now, jobID,
	); err != nil {
		return ExternalMediaClaimResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return ExternalMediaClaimResult{}, err
	}
	return ExternalMediaClaimResult{}, nil
}

// MarkImportDuplicateVideo resolves an active job as a duplicate of an existing
// library video (for example after computing sampled_sha256).
func (c *Catalog) MarkImportDuplicateVideo(ctx context.Context, jobID, videoID, resolvedTitle string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if err := markJobDuplicateTx(ctx, tx, jobID, videoID, resolvedTitle, "", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE external_media_sources SET video_id = ?, updated_at = ? WHERE job_id = ? AND video_id = ''`,
		videoID, now, jobID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func markJobDuplicateTx(ctx context.Context, tx *sql.Tx, jobID, videoID, title, sourceLabel string, now int64) error {
	res, err := tx.ExecContext(
		ctx,
		`UPDATE remote_upload_jobs
		    SET state = ?, stage = 'duplicate', source_url = '',
		        resolved_title = CASE WHEN ? != '' THEN ? ELSE resolved_title END,
		        source_label = CASE WHEN ? != '' THEN ? ELSE source_label END,
		        cancel_requested = 0, error_message = '', temp_file = '', final_file = '',
		        completed_video_id = ?, updated_at = ?, finished_at = ?
		  WHERE id = ? AND state IN ('queued','downloading','validating','saving')`,
		RemoteUploadCompleted,
		strings.TrimSpace(title), strings.TrimSpace(title),
		strings.TrimSpace(sourceLabel), strings.TrimSpace(sourceLabel),
		videoID, now, now, jobID,
	)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return ErrRemoteUploadInvalidTransition
	}
	return appendReceiptDuplicateJobTx(ctx, tx, jobID)
}

func appendReceiptDuplicateJobTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT bot_id, update_id, duplicate_job_ids FROM telegram_receipts
		  WHERE job_id = ? OR EXISTS (SELECT 1 FROM json_each(job_ids) WHERE value = ?)`,
		jobID, jobID,
	)
	if err != nil {
		return err
	}
	type receiptRow struct {
		botID    int64
		updateID int64
		dupJSON  string
	}
	var targets []receiptRow
	for rows.Next() {
		var r receiptRow
		if err := rows.Scan(&r.botID, &r.updateID, &r.dupJSON); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, r := range targets {
		var dups []string
		if err := json.Unmarshal([]byte(r.dupJSON), &dups); err != nil {
			dups = nil
		}
		if !slices.Contains(dups, jobID) {
			dups = append(dups, jobID)
		}
		encoded, err := json.Marshal(dups)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE telegram_receipts SET duplicate_job_ids = ?, delivered = '', next_attempt = 0 WHERE bot_id = ? AND update_id = ?`,
			string(encoded), r.botID, r.updateID,
		); err != nil {
			return err
		}
	}
	return nil
}

func redirectReceiptJobTx(ctx context.Context, tx *sql.Tx, oldJobID, newJobID string) error {
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE telegram_receipts SET job_id = ?, delivered = '', next_attempt = 0 WHERE job_id = ?`,
		newJobID, oldJobID,
	); err != nil {
		return err
	}
	rows, err := tx.QueryContext(
		ctx,
		`SELECT bot_id, update_id, job_ids FROM telegram_receipts
		  WHERE EXISTS (SELECT 1 FROM json_each(job_ids) WHERE value = ?)`,
		oldJobID,
	)
	if err != nil {
		return err
	}
	type row struct {
		botID    int64
		updateID int64
		jobIDs   string
	}
	var updates []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.botID, &r.updateID, &r.jobIDs); err != nil {
			rows.Close()
			return err
		}
		updates = append(updates, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, r := range updates {
		var ids []string
		if err := json.Unmarshal([]byte(r.jobIDs), &ids); err != nil {
			continue
		}
		replaced := make([]string, 0, len(ids))
		for _, id := range ids {
			if id == oldJobID {
				id = newJobID
			}
			if !slices.Contains(replaced, id) {
				replaced = append(replaced, id)
			}
		}
		encoded, err := json.Marshal(replaced)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE telegram_receipts SET job_ids = ?, delivered = '', next_attempt = 0 WHERE bot_id = ? AND update_id = ?`,
			string(encoded), r.botID, r.updateID,
		); err != nil {
			return err
		}
	}
	return nil
}

// ExpandYTDLPJob turns a single queued/running yt-dlp job into entry #1 of a
// multi-video group, queues entries #2..#N, and converts its Telegram receipt
// into a multi-job summary receipt.
func (c *Catalog) ExpandYTDLPJob(
	ctx context.Context,
	parentJobID string,
	baseSource YTDLPSource,
	groupKey, groupTitle string,
	groupDate int64,
	entries []ExternalMediaEntry,
	limit int,
) ([]string, error) {
	if len(entries) < 2 {
		return nil, errors.New("catalog: expand requires at least two entries")
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var state string
	var cancelRequested int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT state, cancel_requested FROM remote_upload_jobs WHERE id = ? AND source_kind = 'ytdlp'`,
		parentJobID,
	).Scan(&state, &cancelRequested); err != nil {
		return nil, err
	}
	if cancelRequested != 0 || state == RemoteUploadCanceled {
		return nil, ErrRemoteUploadCanceled
	}
	if state != RemoteUploadDownloading && state != RemoteUploadValidating && state != RemoteUploadSaving {
		return nil, ErrRemoteUploadInvalidTransition
	}

	if limit > 0 {
		var pending int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM remote_upload_jobs WHERE source_kind IN ('telegram','ytdlp') AND state IN ('queued','downloading','validating','saving')`,
		).Scan(&pending); err != nil {
			return nil, err
		}
		if pending+len(entries)-1 > limit {
			return nil, errors.New("导入队列已满，无法展开多视频链接")
		}
	}

	now := time.Now().UnixMilli()
	total := len(entries)
	jobIDs := make([]string, 0, total)
	jobIDs = append(jobIDs, parentJobID)

	first := entries[0]
	firstSource := baseSource
	firstSource.URL = strings.TrimSpace(first.URL)
	firstSource.Extractor, firstSource.ExternalID = normalizeExternalKey(first.Extractor, first.ExternalID)
	firstSource.EntryIndex = 1
	firstSource.EntryCount = total
	firstSource.GroupKey = groupKey
	firstSource.GroupTitle = groupTitle
	firstSource.GroupDate = groupDate
	firstPayload, err := json.Marshal(firstSource)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE remote_upload_jobs
		    SET source_url = ?, source_payload = ?,
		        source_label = CASE WHEN ? != '' THEN ? ELSE source_label END,
		        resolved_title = CASE WHEN ? != '' THEN ? ELSE resolved_title END,
		        updated_at = ?
		  WHERE id = ?`,
		firstSource.URL, string(firstPayload),
		strings.TrimSpace(first.SourceLabel), strings.TrimSpace(first.SourceLabel),
		strings.TrimSpace(first.Title), strings.TrimSpace(first.Title),
		now, parentJobID,
	); err != nil {
		return nil, err
	}

	for i := 1; i < total; i++ {
		entry := entries[i]
		childID := strings.TrimSpace(entry.JobID)
		if childID == "" {
			return nil, fmt.Errorf("catalog: missing child job id for entry %d", i+1)
		}
		childSource := baseSource
		childSource.URL = strings.TrimSpace(entry.URL)
		childSource.Extractor, childSource.ExternalID = normalizeExternalKey(entry.Extractor, entry.ExternalID)
		childSource.EntryIndex = i + 1
		childSource.EntryCount = total
		childSource.GroupKey = groupKey
		childSource.GroupTitle = groupTitle
		childSource.GroupDate = groupDate
		childPayload, err := json.Marshal(childSource)
		if err != nil {
			return nil, err
		}
		label := strings.TrimSpace(entry.SourceLabel)
		if label == "" {
			label = "外部链接"
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO remote_upload_jobs(id,source_kind,source_url,source_payload,source_label,requested_title,resolved_title,tags,state,stage,created_at,updated_at)
			 VALUES(?,?,?,?,?,?,?,'[]','queued','ytdlp_queued',?,?)`,
			childID, ImportSourceYTDLP, childSource.URL, string(childPayload),
			label, strings.TrimSpace(entry.Title), strings.TrimSpace(entry.Title), now, now,
		); err != nil {
			return nil, err
		}
		jobIDs = append(jobIDs, childID)
	}

	encodedIDs, err := json.Marshal(jobIDs)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE telegram_receipts
		    SET job_id = '', job_ids = ?, delivered = '', next_attempt = 0
		  WHERE job_id = ?`,
		string(encodedIDs), parentJobID,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return jobIDs, nil
}

// RetryYTDLPImport requeues a failed or canceled yt-dlp job and re-enables its
// Telegram receipt notifications.
func (c *Catalog) RetryYTDLPImport(ctx context.Context, id string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var state, payload string
	err = tx.QueryRowContext(
		ctx,
		`SELECT state, source_payload FROM remote_upload_jobs WHERE id = ? AND source_kind = 'ytdlp'`,
		id,
	).Scan(&state, &payload)
	if err != nil {
		return err
	}
	if state != RemoteUploadFailed && state != RemoteUploadCanceled {
		return ErrRemoteUploadInvalidTransition
	}
	var src YTDLPSource
	if err := json.Unmarshal([]byte(payload), &src); err != nil || strings.TrimSpace(src.URL) == "" {
		return errors.New("该任务已过期或缺少原始链接，请重新发送链接")
	}
	if src.Extractor != "" && src.ExternalID != "" {
		var existingVideo string
		err := tx.QueryRowContext(
			ctx,
			`SELECT video_id FROM external_media_sources WHERE extractor_key = ? AND external_id = ?`,
			src.Extractor, src.ExternalID,
		).Scan(&existingVideo)
		if err == nil && existingVideo != "" {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM videos WHERE id = ?`, existingVideo).Scan(&count); err == nil && count > 0 {
				return errors.New("该视频已经保存，无需重试")
			}
		}
	}

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE remote_upload_jobs
		    SET state = 'queued', stage = 'ytdlp_queued', source_url = ?, retry_count = 0,
		        next_attempt = 0, cancel_requested = 0, error_message = '', finished_at = 0,
		        bytes_downloaded = 0, total_bytes = 0, updated_at = ?
		  WHERE id = ?`,
		strings.TrimSpace(src.URL), now, id,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE telegram_receipts
		    SET delivered = '', attempts = 0, next_attempt = 0
		  WHERE job_id = ? OR EXISTS (SELECT 1 FROM json_each(job_ids) WHERE value = ?)`,
		id, id,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Catalog) ExternalMediaVideoID(ctx context.Context, extractor, externalID string) (string, error) {
	extKey, extID := normalizeExternalKey(extractor, externalID)
	var id string
	err := c.db.QueryRowContext(
		ctx,
		`SELECT video_id FROM external_media_sources WHERE extractor_key = ? AND external_id = ?`,
		extKey, extID,
	).Scan(&id)
	return id, err
}
