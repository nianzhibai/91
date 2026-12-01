package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type UserVideoEventKind string

const (
	UserVideoEventComplete UserVideoEventKind = "complete"
	UserVideoEventPartial  UserVideoEventKind = "partial"
	UserVideoEventSkip     UserVideoEventKind = "skip"
)

const (
	userVideoEventRetentionDays = 90
	maxUserVideoEventsPerUser   = 10_000
	userProfileEventWindowDays  = 30
	userProfileEventLimit       = 1000
	userProfileReactionLimit    = 500
)

var (
	ErrInvalidUserVideoEventKind = errors.New("invalid user video event kind")
)

func (k UserVideoEventKind) Valid() bool {
	switch k {
	case UserVideoEventComplete, UserVideoEventPartial, UserVideoEventSkip:
		return true
	default:
		return false
	}
}

// UserVideoEventInput is one client-reported playback telemetry record.
type UserVideoEventInput struct {
	VideoID    string
	Source     string
	Kind       UserVideoEventKind
	WatchMS    int64
	DurationMS int64
	LoopCount  int
	CreatedAt  time.Time
}

// UserWatchEvent is a stored watch event hydrated with its target video's
// lightweight recommendation metadata.
type UserWatchEvent struct {
	VideoID    string
	Kind       UserVideoEventKind
	WatchMS    int64
	DurationMS int64
	LoopCount  int
	CreatedAt  time.Time
}

// UserReactionSignal is an account-scoped like/dislike entry consumed by the
// recommendation engine.
type UserReactionSignal struct {
	VideoID   string
	Reaction  VideoReaction
	UpdatedAt time.Time
}

// VideoProfileMeta holds only the fields needed to accumulate a user's
// recommendation profile (tags, author, directory), avoiding scanning and
// decoding full card/detail metadata for hundreds of historical rows.
type VideoProfileMeta struct {
	ID       string
	Author   string
	DriveID  string
	ParentID string
	Tags     []string
}

// UserWatchSignals bundles a user's recent watch events, account reactions,
// and lightweight metadata for every referenced video so the pure recommend
// package can construct a profile without touching SQLite.
type UserWatchSignals struct {
	Events    []UserWatchEvent
	Reactions []UserReactionSignal
	Videos    map[string]*VideoProfileMeta
}

// RecordUserVideoEvents persists valid watch events for userID, silently
// skipping unknown or hidden video IDs so deleted videos never fail a batch.
// It enforces retention and per-user row bounds and returns the normalized
// events that were actually stored.
func (c *Catalog) RecordUserVideoEvents(
	ctx context.Context,
	userID int64,
	events []UserVideoEventInput,
	now time.Time,
) ([]UserVideoEventInput, error) {
	if userID <= 0 || len(events) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}

	videoIDSet := make([]string, 0, len(events))
	for _, ev := range events {
		if !ev.Kind.Valid() {
			return nil, ErrInvalidUserVideoEventKind
		}
		if id := strings.TrimSpace(ev.VideoID); id != "" {
			videoIDSet = append(videoIDSet, id)
		}
	}
	cleanedIDs := cleanVideoIDs(videoIDSet)
	if len(cleanedIDs) == 0 {
		return nil, nil
	}

	// Verify which referenced videos currently exist and are visible.
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(cleanedIDs)), ",")
	checkArgs := make([]any, len(cleanedIDs))
	for i, id := range cleanedIDs {
		checkArgs[i] = id
	}
	rows, err := c.db.QueryContext(ctx, `
SELECT id
  FROM videos
 WHERE id IN (`+placeholders+`)
   AND COALESCE(hidden, 0) = 0`, checkArgs...)
	if err != nil {
		return nil, err
	}
	validIDs := make(map[string]struct{}, len(cleanedIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		validIDs[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(validIDs) == 0 {
		return nil, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO user_video_events (
  user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	persisted := make([]UserVideoEventInput, 0, len(events))
	for _, ev := range events {
		videoID := strings.TrimSpace(ev.VideoID)
		if _, ok := validIDs[videoID]; !ok {
			continue
		}
		source := strings.TrimSpace(ev.Source)
		if source == "" {
			source = "shorts"
		}
		watchMS := max(int64(0), ev.WatchMS)
		durationMS := max(int64(0), ev.DurationMS)
		loopCount := max(0, ev.LoopCount)
		createdAt := ev.CreatedAt
		if createdAt.IsZero() {
			createdAt = now
		}
		if _, err := stmt.ExecContext(
			ctx,
			userID,
			videoID,
			source,
			string(ev.Kind),
			watchMS,
			durationMS,
			loopCount,
			createdAt.UnixMilli(),
		); err != nil {
			return nil, err
		}
		persisted = append(persisted, UserVideoEventInput{
			VideoID:    videoID,
			Source:     source,
			Kind:       ev.Kind,
			WatchMS:    watchMS,
			DurationMS: durationMS,
			LoopCount:  loopCount,
			CreatedAt:  createdAt,
		})
	}

	if len(persisted) > 0 {
		cutoff := now.AddDate(0, 0, -userVideoEventRetentionDays).UnixMilli()
		if err := pruneUserVideoEventsTx(ctx, tx, userID, cutoff, maxUserVideoEventsPerUser); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return persisted, nil
}

// pruneUserVideoEventsTx removes watch events older than cutoffMS and enforces
// the per-user cap using an indexed boundary lookup rather than NOT IN over
// thousands of rows.
func pruneUserVideoEventsTx(
	ctx context.Context,
	tx *sql.Tx,
	userID int64,
	cutoffMS int64,
	maxRows int,
) error {
	if _, err := tx.ExecContext(ctx, `
DELETE FROM user_video_events
 WHERE user_id = ?
   AND created_at < ?`, userID, cutoffMS); err != nil {
		return err
	}
	if maxRows <= 0 {
		return nil
	}
	var cutCreatedAt, cutID int64
	err := tx.QueryRowContext(ctx, `
SELECT created_at, id
  FROM user_video_events
 WHERE user_id = ?
 ORDER BY created_at DESC, id DESC
 LIMIT 1 OFFSET ?`, userID, maxRows).Scan(&cutCreatedAt, &cutID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
DELETE FROM user_video_events
 WHERE user_id = ?
   AND (created_at < ? OR (created_at = ? AND id <= ?))`,
		userID, cutCreatedAt, cutCreatedAt, cutID)
	return err
}

// LoadUserWatchSignals fetches a user's recent watch events and account
// reactions together with lightweight metadata (including projected dedup tags)
// for every referenced video.
func (c *Catalog) LoadUserWatchSignals(
	ctx context.Context,
	userID int64,
	now time.Time,
) (*UserWatchSignals, error) {
	if userID <= 0 {
		return &UserWatchSignals{Videos: map[string]*VideoProfileMeta{}}, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	sinceMS := now.AddDate(0, 0, -userProfileEventWindowDays).UnixMilli()

	eventRows, err := c.db.QueryContext(ctx, `
SELECT video_id, kind, watch_ms, duration_ms, loop_count, created_at
  FROM user_video_events
 WHERE user_id = ?
   AND created_at >= ?
 ORDER BY created_at DESC, id DESC
 LIMIT ?`, userID, sinceMS, userProfileEventLimit)
	if err != nil {
		return nil, err
	}
	var events []UserWatchEvent
	videoIDs := make([]string, 0, 128)
	for eventRows.Next() {
		var ev UserWatchEvent
		var kind string
		var createdMS int64
		if err := eventRows.Scan(&ev.VideoID, &kind, &ev.WatchMS, &ev.DurationMS, &ev.LoopCount, &createdMS); err != nil {
			eventRows.Close()
			return nil, err
		}
		ev.Kind = UserVideoEventKind(kind)
		ev.CreatedAt = time.UnixMilli(createdMS)
		events = append(events, ev)
		if ev.Kind != UserVideoEventSkip {
			videoIDs = append(videoIDs, ev.VideoID)
		}
	}
	if err := eventRows.Err(); err != nil {
		eventRows.Close()
		return nil, err
	}
	_ = eventRows.Close()

	// Likes are bounded by userProfileReactionLimit (older likes decay toward 0
	// in the positive profile), whereas dislikes are loaded separately without
	// competing for the like budget so explicit video suppressions never expire
	// when a user accumulates many likes.
	likeRows, err := c.db.QueryContext(ctx, `
SELECT video_id, updated_at
  FROM user_video_reactions
 WHERE user_id = ?
   AND reaction = 'like'
   AND reaction != 'none'
 ORDER BY updated_at DESC
 LIMIT ?`, userID, userProfileReactionLimit)
	if err != nil {
		return nil, err
	}
	var reactions []UserReactionSignal
	for likeRows.Next() {
		var videoID string
		var updatedMS int64
		if err := likeRows.Scan(&videoID, &updatedMS); err != nil {
			likeRows.Close()
			return nil, err
		}
		reactions = append(reactions, UserReactionSignal{
			VideoID:   videoID,
			Reaction:  VideoReactionLike,
			UpdatedAt: time.UnixMilli(updatedMS),
		})
		videoIDs = append(videoIDs, videoID)
	}
	if err := likeRows.Err(); err != nil {
		likeRows.Close()
		return nil, err
	}
	_ = likeRows.Close()

	dislikeRows, err := c.db.QueryContext(ctx, `
SELECT video_id, updated_at
  FROM user_video_reactions
 WHERE user_id = ?
   AND reaction = 'dislike'
   AND reaction != 'none'`, userID)
	if err != nil {
		return nil, err
	}
	for dislikeRows.Next() {
		var videoID string
		var updatedMS int64
		if err := dislikeRows.Scan(&videoID, &updatedMS); err != nil {
			dislikeRows.Close()
			return nil, err
		}
		reactions = append(reactions, UserReactionSignal{
			VideoID:   videoID,
			Reaction:  VideoReactionDislike,
			UpdatedAt: time.UnixMilli(updatedMS),
		})
	}
	if err := dislikeRows.Err(); err != nil {
		dislikeRows.Close()
		return nil, err
	}
	_ = dislikeRows.Close()

	videosByID, err := c.VideoProfileMetaByIDs(ctx, videoIDs)
	if err != nil {
		return nil, err
	}

	return &UserWatchSignals{
		Events:    events,
		Reactions: reactions,
		Videos:    videosByID,
	}, nil
}

// ListVisibleDirectoryRecommendationItems loads visible videos inside one
// directory for semantic-folder / series-next recommendations.
func (c *Catalog) ListVisibleDirectoryRecommendationItems(
	ctx context.Context,
	driveID string,
	parentID string,
	limit int,
) ([]*RecommendationItem, error) {
	driveID = strings.TrimSpace(driveID)
	parentID = strings.TrimSpace(parentID)
	if driveID == "" || parentID == "" || limit <= 0 {
		return nil, nil
	}
	return c.queryRecommendationItems(
		ctx,
		`SELECT `+recommendationItemCols+` FROM videos
		  WHERE videos.drive_id = ?
		    AND videos.parent_id = ?
		    AND COALESCE(videos.hidden, 0) = 0
		    AND `+activeDriveWhereSQL+`
		    AND `+uniqueVideoWhereSQL+`
		  ORDER BY videos.created_at ASC, videos.id ASC
		  LIMIT ?`,
		driveID, parentID, limit,
	)
}

// RecallRecommendationsHotAndLatest fetches a small pool of high-like and
// newly published visible videos for shorts discovery. Excluded IDs are
// filtered in Go memory using bounded SQL limits so large dislike sets never
// expand SQL NOT IN lists.
func (c *Catalog) RecallRecommendationsHotAndLatest(
	ctx context.Context,
	excludeIDs []string,
	hotLimit int,
	latestLimit int,
) ([]*RecommendationItem, error) {
	if hotLimit <= 0 && latestLimit <= 0 {
		return nil, nil
	}
	excludeSet := makeExcludeSet(excludeIDs)
	whereSQL := strings.Join(recommendationBaseFilter(false), " AND ")

	out := make([]*RecommendationItem, 0, max(0, hotLimit)+max(0, latestLimit))
	seen := make(map[string]struct{}, max(0, hotLimit)+max(0, latestLimit))

	if hotLimit > 0 {
		hot, err := c.queryRecommendationItemsFiltered(
			ctx,
			`SELECT `+recommendationItemCols+` FROM videos
			  WHERE `+whereSQL+` AND videos.likes > 0
			  ORDER BY videos.likes DESC, COALESCE(videos.last_liked_at, 0) DESC, videos.published_at DESC, videos.id ASC
			  LIMIT ?`,
			hotLimit,
			excludeSet,
			seen,
			recommendationScanLimit(hotLimit, len(excludeSet), maxRecommendationSortScanCap),
		)
		if err != nil {
			return nil, err
		}
		out = append(out, hot...)
	}

	if latestLimit > 0 {
		latest, err := c.queryRecommendationItemsFiltered(
			ctx,
			latestRecommendationItemsSQL(whereSQL),
			latestLimit,
			excludeSet,
			seen,
			recommendationScanLimit(latestLimit, len(excludeSet)+len(seen), maxRecommendationStreamScanCap),
		)
		if err != nil {
			return nil, err
		}
		out = append(out, latest...)
	}

	return out, nil
}

// RecommendationItemsByRowIDs fetches lightweight recommendation items matching
// a slice of SQLite rowids (used by shorts recommend exploration over SFB1).
func (c *Catalog) RecommendationItemsByRowIDs(
	ctx context.Context,
	rowIDs []int64,
) (map[int64]*RecommendationItem, error) {
	if len(rowIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rowIDs)), ",")
	args := make([]any, len(rowIDs))
	for i, id := range rowIDs {
		args[i] = id
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT videos.rowid, `+recommendationItemCols+`
		   FROM videos
		  WHERE videos.rowid IN (`+placeholders+`)
		    AND COALESCE(videos.hidden, 0) = 0
		    AND `+activeDriveWhereSQL+`
		    AND `+uniqueVideoWhereSQL,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byRowID := make(map[int64]*RecommendationItem, len(rowIDs))
	for rows.Next() {
		var rowID int64
		item, err := scanRecommendationItem(prefixRowScanner{inner: rows, first: &rowID})
		if err != nil {
			return nil, err
		}
		byRowID[rowID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return byRowID, nil
}

// VideoProfileMetaByIDs loads only the columns needed for recommendation
// profiling and enriches each entry with projected deduplication tags.
func (c *Catalog) VideoProfileMetaByIDs(
	ctx context.Context,
	videoIDs []string,
) (map[string]*VideoProfileMeta, error) {
	cleaned := cleanVideoIDs(videoIDs)
	out := make(map[string]*VideoProfileMeta, len(cleaned))
	if len(cleaned) == 0 {
		return out, nil
	}

	const chunkSize = 200
	foundIDs := make([]string, 0, len(cleaned))
	for start := 0; start < len(cleaned); start += chunkSize {
		end := min(start+chunkSize, len(cleaned))
		chunk := cleaned[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := c.db.QueryContext(
			ctx,
			`SELECT videos.id, COALESCE(videos.author, ''), videos.drive_id,
			        COALESCE(videos.parent_id, ''), COALESCE(videos.tags, '[]')
			   FROM videos
			  WHERE videos.id IN (`+placeholders+`)
			    AND COALESCE(videos.hidden, 0) = 0`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var meta VideoProfileMeta
			var tagsJSON string
			if err := rows.Scan(&meta.ID, &meta.Author, &meta.DriveID, &meta.ParentID, &tagsJSON); err != nil {
				rows.Close()
				return nil, err
			}
			_ = json.Unmarshal([]byte(tagsJSON), &meta.Tags)
			out[meta.ID] = &meta
			foundIDs = append(foundIDs, meta.ID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if len(foundIDs) == 0 {
		return out, nil
	}

	projected, err := c.projectedTagsByRepresentative(ctx, foundIDs)
	if err != nil {
		return nil, err
	}
	for id, labels := range projected {
		if meta := out[id]; meta != nil && len(labels) > 0 {
			meta.Tags = uniqueStrings(cleanLabels(append(meta.Tags, labels...)))
		}
	}
	return out, nil
}
