package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type VideoReaction string

const (
	VideoReactionNone    VideoReaction = "none"
	VideoReactionLike    VideoReaction = "like"
	VideoReactionDislike VideoReaction = "dislike"
)

var (
	ErrInvalidVideoReaction       = errors.New("invalid video reaction")
	ErrInvalidVideoReactionUserID = errors.New("invalid video reaction user id")
)

type VideoReactionResult struct {
	Reaction VideoReaction `json:"reaction"`
	Likes    int           `json:"likes"`
	Dislikes int           `json:"dislikes"`
	Previous VideoReaction `json:"-"`
}

// SetUserReaction sets the account-scoped three-state reaction owned by userID
// for videoID. Repeated requests for the same reaction are idempotent and only
// adjust the aggregate counters on videos when the stored state actually changes.
func (c *Catalog) SetUserReaction(
	ctx context.Context,
	userID int64,
	videoID string,
	reaction VideoReaction,
) (VideoReactionResult, error) {
	videoID = strings.TrimSpace(videoID)
	if userID <= 0 {
		return VideoReactionResult{}, ErrInvalidVideoReactionUserID
	}
	if videoID == "" {
		return VideoReactionResult{}, sql.ErrNoRows
	}
	if !reaction.Valid() {
		return VideoReactionResult{}, ErrInvalidVideoReaction
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return VideoReactionResult{}, err
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO user_video_reactions (
  user_id, video_id, reaction, created_at, updated_at
)
SELECT ?, id, 'none', ?, ?
  FROM videos
 WHERE id = ?
   AND COALESCE(hidden, 0) = 0
ON CONFLICT(user_id, video_id) DO NOTHING`,
		userID, now, now, videoID); err != nil {
		return VideoReactionResult{}, err
	}

	var previous VideoReaction
	if err := tx.QueryRowContext(ctx, `
SELECT reaction
  FROM user_video_reactions
 WHERE user_id = ?
   AND video_id = ?
   AND EXISTS (
       SELECT 1
         FROM videos
        WHERE videos.id = user_video_reactions.video_id
          AND COALESCE(videos.hidden, 0) = 0
   )`, userID, videoID).Scan(&previous); err != nil {
		return VideoReactionResult{}, err
	}

	if previous != reaction {
		likesDelta := reactionContribution(reaction, VideoReactionLike) -
			reactionContribution(previous, VideoReactionLike)
		dislikesDelta := reactionContribution(reaction, VideoReactionDislike) -
			reactionContribution(previous, VideoReactionDislike)

		res, err := tx.ExecContext(ctx, `
UPDATE videos
   SET likes = MAX(likes + ?, 0),
       dislikes = MAX(dislikes + ?, 0),
       last_liked_at = CASE
         WHEN ? > 0 THEN ?
         WHEN ? < 0 AND likes + ? <= 0 THEN 0
         ELSE last_liked_at
       END,
       updated_at = ?
 WHERE id = ?
   AND COALESCE(hidden, 0) = 0`,
			likesDelta,
			dislikesDelta,
			likesDelta,
			now,
			likesDelta,
			likesDelta,
			now,
			videoID,
		)
		if err != nil {
			return VideoReactionResult{}, err
		}
		if rows, err := res.RowsAffected(); err == nil && rows == 0 {
			return VideoReactionResult{}, sql.ErrNoRows
		}

		if _, err := tx.ExecContext(ctx, `
UPDATE user_video_reactions
   SET reaction = ?, updated_at = ?
 WHERE user_id = ?
   AND video_id = ?`,
			reaction, now, userID, videoID); err != nil {
			return VideoReactionResult{}, err
		}
		if reaction == VideoReactionLike {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO user_video_seen (user_id, video_id, seen_at)
VALUES (?, ?, ?)
ON CONFLICT(user_id, video_id) DO UPDATE SET
  seen_at = MAX(user_video_seen.seen_at, excluded.seen_at)`,
				userID, videoID, now); err != nil {
				return VideoReactionResult{}, err
			}
		}
	}

	result := VideoReactionResult{Reaction: reaction, Previous: previous}
	if err := tx.QueryRowContext(ctx,
		`SELECT likes, dislikes FROM videos WHERE id = ? AND COALESCE(hidden, 0) = 0`,
		videoID,
	).Scan(&result.Likes, &result.Dislikes); err != nil {
		return VideoReactionResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VideoReactionResult{}, err
	}
	c.catalogVersion.Add(1)
	return result, nil
}

// ClearUserLike clears an existing account-scoped like for (userID, videoID)
// while leaving a stored dislike untouched so legacy DELETE /like callers
// cannot accidentally erase a user's dislike suppression.
func (c *Catalog) ClearUserLike(
	ctx context.Context,
	userID int64,
	videoID string,
) (VideoReactionResult, error) {
	videoID = strings.TrimSpace(videoID)
	if userID <= 0 {
		return VideoReactionResult{}, ErrInvalidVideoReactionUserID
	}
	if videoID == "" {
		return VideoReactionResult{}, sql.ErrNoRows
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return VideoReactionResult{}, err
	}
	defer tx.Rollback()

	var likes, dislikes int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT likes, dislikes FROM videos WHERE id = ? AND COALESCE(hidden, 0) = 0`,
		videoID,
	).Scan(&likes, &dislikes); err != nil {
		return VideoReactionResult{}, err
	}

	var current VideoReaction
	err = tx.QueryRowContext(ctx, `
SELECT reaction
  FROM user_video_reactions
 WHERE user_id = ?
   AND video_id = ?`, userID, videoID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return VideoReactionResult{Reaction: VideoReactionNone, Previous: VideoReactionNone, Likes: likes, Dislikes: dislikes}, nil
	}
	if err != nil {
		return VideoReactionResult{}, err
	}
	if current != VideoReactionLike {
		if !current.Valid() {
			current = VideoReactionNone
		}
		return VideoReactionResult{Reaction: current, Previous: current, Likes: likes, Dislikes: dislikes}, nil
	}

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
UPDATE videos
   SET likes = MAX(likes - 1, 0),
       last_liked_at = CASE
         WHEN likes - 1 <= 0 THEN 0
         ELSE last_liked_at
       END,
       updated_at = ?
 WHERE id = ?
   AND COALESCE(hidden, 0) = 0`,
		now, videoID,
	); err != nil {
		return VideoReactionResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE user_video_reactions
   SET reaction = 'none', updated_at = ?
 WHERE user_id = ?
   AND video_id = ?`,
		now, userID, videoID,
	); err != nil {
		return VideoReactionResult{}, err
	}

	result := VideoReactionResult{Reaction: VideoReactionNone, Previous: VideoReactionLike}
	if err := tx.QueryRowContext(
		ctx,
		`SELECT likes, dislikes FROM videos WHERE id = ? AND COALESCE(hidden, 0) = 0`,
		videoID,
	).Scan(&result.Likes, &result.Dislikes); err != nil {
		return VideoReactionResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VideoReactionResult{}, err
	}
	c.catalogVersion.Add(1)
	return result, nil
}

// UserReactionByVideoID returns the stored non-none reaction for (userID, videoID),
// or VideoReactionNone when none has been recorded.
func (c *Catalog) UserReactionByVideoID(
	ctx context.Context,
	userID int64,
	videoID string,
) (VideoReaction, error) {
	videoID = strings.TrimSpace(videoID)
	if userID <= 0 || videoID == "" {
		return VideoReactionNone, nil
	}
	var reaction VideoReaction
	err := c.db.QueryRowContext(ctx, `
SELECT reaction
  FROM user_video_reactions
 WHERE user_id = ?
   AND video_id = ?`,
		userID, videoID,
	).Scan(&reaction)
	if errors.Is(err, sql.ErrNoRows) {
		return VideoReactionNone, nil
	}
	if err != nil {
		return VideoReactionNone, err
	}
	if !reaction.Valid() {
		return VideoReactionNone, nil
	}
	return reaction, nil
}

// UserReactionsByVideoIDs returns non-none account reactions recorded for userID
// across the given video IDs.
func (c *Catalog) UserReactionsByVideoIDs(
	ctx context.Context,
	userID int64,
	videoIDs []string,
) (map[string]VideoReaction, error) {
	cleaned := cleanVideoIDs(videoIDs)
	if userID <= 0 || len(cleaned) == 0 {
		return nil, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(cleaned)), ",")
	args := make([]any, 0, len(cleaned)+1)
	args = append(args, userID)
	for _, id := range cleaned {
		args = append(args, id)
	}
	rows, err := c.db.QueryContext(ctx, `
SELECT video_id, reaction
  FROM user_video_reactions
 WHERE user_id = ?
   AND video_id IN (`+placeholders+`)
   AND reaction != 'none'`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]VideoReaction)
	for rows.Next() {
		var videoID string
		var reaction VideoReaction
		if err := rows.Scan(&videoID, &reaction); err != nil {
			return nil, err
		}
		if reaction.Valid() && reaction != VideoReactionNone {
			out[videoID] = reaction
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const userVideoReactionsMigrationKey = "user_video_reactions_migrated"

// migrateUserVideoReactions attributes legacy anonymous visit reactions to the
// sole account on single-user deployments once so existing likes stay lit and
// toggleable after upgrading to account-scoped reactions. Multi-user libraries
// keep aggregate counters untouched without guessing ownership.
func (c *Catalog) migrateUserVideoReactions(ctx context.Context) error {
	var migrated string
	err := c.db.QueryRowContext(
		ctx,
		`SELECT value FROM settings WHERE key = ?`,
		userVideoReactionsMigrationKey,
	).Scan(&migrated)
	if err == nil && migrated == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var userCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil {
		return err
	}
	if userCount == 0 {
		// Wait until initial administrator setup completes before deciding.
		return nil
	}

	var existingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_reactions`).Scan(&existingCount); err != nil {
		return err
	}
	if userCount == 1 && existingCount == 0 {
		var soleUserID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users LIMIT 1`).Scan(&soleUserID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
SELECT ?, vrv.video_id, vrv.reaction, vrv.created_at, vrv.updated_at
  FROM video_reaction_visits AS vrv
 WHERE vrv.reaction != 'none'
   AND NOT EXISTS (
       SELECT 1
         FROM video_reaction_visits AS newer
        WHERE newer.video_id = vrv.video_id
          AND newer.reaction != 'none'
          AND (
              newer.updated_at > vrv.updated_at
              OR (newer.updated_at = vrv.updated_at AND newer.visit_id > vrv.visit_id)
          )
   )`, soleUserID); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO settings (key, value, updated_at)
VALUES (?, '1', ?)
ON CONFLICT(key) DO UPDATE SET value = '1', updated_at = excluded.updated_at`,
		userVideoReactionsMigrationKey, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (r VideoReaction) Valid() bool {
	switch r {
	case VideoReactionNone, VideoReactionLike, VideoReactionDislike:
		return true
	default:
		return false
	}
}

func reactionContribution(current, target VideoReaction) int {
	if current == target {
		return 1
	}
	return 0
}
