package catalog

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const (
	userVideoSeenBackfillKey   = "user_video_seen_backfilled"
	maxShortsCyclePostponeTail = 30
)

// shortsSeenFilteredModes is the single source of truth for which shorts feed
// modes exclude user_video_seen and must have their active snapshots
// invalidated whenever the user's seen cycle resets.
var shortsSeenFilteredModes = []string{"recommend", "random"}

// IsShortsSeenFilteredMode reports whether mode participates in the shared
// account-scoped current-cycle seen filter.
func IsShortsSeenFilteredMode(mode string) bool {
	return slices.Contains(shortsSeenFilteredModes, mode)
}

func deleteOwnedSeenFilteredSessionsTx(ctx context.Context, tx *sql.Tx, userID int64) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(shortsSeenFilteredModes)), ",")
	args := make([]any, 0, 1+len(shortsSeenFilteredModes))
	args = append(args, userID)
	for _, mode := range shortsSeenFilteredModes {
		args = append(args, mode)
	}
	_, err := tx.ExecContext(ctx, `
DELETE FROM shorts_feed_sessions
 WHERE owner_user_id = ?
   AND mode IN (`+placeholders+`)`, args...)
	return err
}

// ShortsSeenStats summarizes a user's progress through the current shorts
// seen cycle over visible, non-disliked videos.
type ShortsSeenStats struct {
	Seen      int `json:"seen"`
	Eligible  int `json:"eligible"`
	Remaining int `json:"remaining"`
}

// ShortsUnseenSnapshotResult bundles a freshly built unseen SFB1 snapshot
// together with cycle-reset metadata. When CycleReset is true, all eligible
// videos had been seen and the user's current-cycle seen table was cleared
// before building the new round; RecentTailIDs holds the most recently seen
// videos postponed to the tail of the new round to avoid immediate boundary
// repeats.
type ShortsUnseenSnapshotResult struct {
	Snapshot      *ShortsFeedSnapshot
	RecentTailIDs []string
	CycleReset    bool
}

// migrateUserVideoSeen backfills user_video_seen once from existing watch
// events and likes so upgrading users do not immediately replay recently
// watched or already-liked videos.
func (c *Catalog) migrateUserVideoSeen(ctx context.Context) error {
	var migrated string
	err := c.db.QueryRowContext(
		ctx,
		`SELECT value FROM settings WHERE key = ?`,
		userVideoSeenBackfillKey,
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

	// If no users exist yet but legacy anonymous likes are still waiting for
	// migrateUserVideoReactions (which runs on the next Open/restart after the
	// first account is created), defer the backfill until that startup so those
	// likes are included once attributed. Fresh installs have no legacy likes
	// and set the flag immediately so a later restart cannot re-backfill after
	// a seen-cycle reset. (In the narrow legacy-upgrade case, resetting before
	// that first post-setup restart would re-backfill once on restart.)
	var userCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil {
		return err
	}
	if userCount == 0 {
		var hasLegacyLikes int
		if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
    SELECT 1
      FROM video_reaction_visits
     WHERE reaction = 'like'
)`).Scan(&hasLegacyLikes); err != nil {
			return err
		}
		if hasLegacyLikes != 0 {
			return nil
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO user_video_seen (user_id, video_id, seen_at)
SELECT e.user_id, e.video_id, MAX(e.created_at)
  FROM user_video_events AS e
 WHERE EXISTS (
       SELECT 1
         FROM videos
        WHERE videos.id = e.video_id
          AND COALESCE(videos.hidden, 0) = 0
   )
 GROUP BY e.user_id, e.video_id
ON CONFLICT(user_id, video_id) DO UPDATE SET
  seen_at = MAX(user_video_seen.seen_at, excluded.seen_at)`); err != nil {
		return err
	}

	// Keep "r.reaction != 'none'" explicitly so SQLite's partial-index matcher
	// can use idx_user_video_reactions_user_reaction_time (WHERE reaction != 'none').
	if _, err := tx.ExecContext(ctx, `
INSERT INTO user_video_seen (user_id, video_id, seen_at)
SELECT r.user_id, r.video_id, r.updated_at
  FROM user_video_reactions AS r
 WHERE r.reaction = 'like'
   AND r.reaction != 'none'
   AND EXISTS (
       SELECT 1
         FROM videos
        WHERE videos.id = r.video_id
          AND COALESCE(videos.hidden, 0) = 0
   )
ON CONFLICT(user_id, video_id) DO UPDATE SET
  seen_at = MAX(user_video_seen.seen_at, excluded.seen_at)`); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO settings (key, value, updated_at)
VALUES (?, '1', ?)
ON CONFLICT(key) DO UPDATE SET value = '1', updated_at = excluded.updated_at`,
		userVideoSeenBackfillKey, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// GetShortsSeenStats reports how many eligible (visible, non-disliked) videos
// userID has seen in the current cycle and how many remain unseen.
func (c *Catalog) GetShortsSeenStats(ctx context.Context, userID int64) (ShortsSeenStats, error) {
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ShortsSeenStats{}, err
	}
	defer tx.Rollback()

	activeIDs, err := c.activeDriveIDList(ctx, tx)
	if err != nil {
		return ShortsSeenStats{}, err
	}
	allActive, err := hasOnlyActiveDrives(ctx, tx, activeIDs)
	if err != nil {
		return ShortsSeenStats{}, err
	}

	var totalVisible, nonPublic int
	if allActive {
		var totalRows int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM videos WHERE is_canonical != 1 OR COALESCE(hidden, 0) != 0)`).Scan(&totalRows, &nonPublic); err != nil {
			return ShortsSeenStats{}, err
		}
		if totalRows > nonPublic {
			totalVisible = totalRows - nonPublic
		}
	} else {
		totalVisible, err = c.countVisibleVideosQueryer(ctx, tx)
		if err != nil {
			return ShortsSeenStats{}, err
		}
	}
	if userID <= 0 || totalVisible == 0 {
		return ShortsSeenStats{
			Seen:      0,
			Eligible:  totalVisible,
			Remaining: totalVisible,
		}, nil
	}

	// Fast exact path when every row in videos is visible, canonical, and on an
	// active drive: no per-seen-row join to videos is needed (deletions clean up
	// user_video_seen via trigger).
	if allActive && nonPublic == 0 {
		var dislikedVisible, totalSeen, dislikedAndSeen int
		if err := tx.QueryRowContext(ctx, `
SELECT (SELECT COUNT(*) FROM user_video_reactions AS r
         WHERE r.user_id = ? AND r.reaction = 'dislike' AND r.reaction != 'none'
           AND EXISTS (SELECT 1 FROM videos WHERE videos.id = r.video_id)),
       (SELECT COUNT(*) FROM user_video_seen WHERE user_id = ?),
       (SELECT COUNT(*) FROM user_video_reactions AS r
         WHERE r.user_id = ? AND r.reaction = 'dislike' AND r.reaction != 'none'
           AND EXISTS (SELECT 1 FROM user_video_seen AS s WHERE s.user_id = ? AND s.video_id = r.video_id))`,
			userID, userID, userID, userID,
		).Scan(&dislikedVisible, &totalSeen, &dislikedAndSeen); err != nil {
			return ShortsSeenStats{}, err
		}
		eligible := max(0, totalVisible-dislikedVisible)
		seen := max(0, totalSeen-dislikedAndSeen)
		if seen > eligible {
			seen = eligible
		}
		return ShortsSeenStats{
			Seen:      seen,
			Eligible:  eligible,
			Remaining: max(0, eligible-seen),
		}, nil
	}

	driveClause, driveArgs := buildActiveDriveClause(activeIDs)
	// Prefix drive_id with '+' so CROSS JOIN probes videos by id directly
	// for each user reaction/seen row rather than scanning all drive videos.
	visJoinWhere := `COALESCE(videos.hidden, 0) = 0 AND ` + uniqueVideoWhereSQL
	if driveClause != "" {
		visJoinWhere += ` AND +` + driveClause
	}

	// Count visible disliked videos via user's reaction index (typically tiny).
	dislikeArgs := make([]any, 0, 1+len(driveArgs))
	dislikeArgs = append(dislikeArgs, userID)
	dislikeArgs = append(dislikeArgs, driveArgs...)
	var dislikedVisible int
	if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM user_video_reactions AS r
  CROSS JOIN videos ON videos.id = r.video_id
 WHERE r.user_id = ?
   AND r.reaction = 'dislike'
   AND r.reaction != 'none'
   AND `+visJoinWhere, dislikeArgs...).Scan(&dislikedVisible); err != nil {
		return ShortsSeenStats{}, err
	}

	// Count seen videos that are visible and not disliked by driving from
	// user_video_seen(user_id, video_id) into videos by id.
	seenArgs := make([]any, 0, 2+len(driveArgs))
	seenArgs = append(seenArgs, userID)
	seenArgs = append(seenArgs, driveArgs...)
	seenQuery := `
SELECT COUNT(*)
  FROM user_video_seen AS s
  CROSS JOIN videos ON videos.id = s.video_id
 WHERE s.user_id = ?
   AND ` + visJoinWhere
	if dislikedVisible > 0 {
		seenQuery += `
   AND NOT EXISTS (
       SELECT 1
         FROM user_video_reactions AS r
        WHERE r.user_id = ?
          AND r.video_id = s.video_id
          AND r.reaction = 'dislike'
   )`
		seenArgs = append(seenArgs, userID)
	}
	var seen int
	if err := tx.QueryRowContext(ctx, seenQuery, seenArgs...).Scan(&seen); err != nil {
		return ShortsSeenStats{}, err
	}

	eligible := totalVisible - dislikedVisible
	if eligible < 0 {
		eligible = 0
	}
	remaining := eligible - seen
	if remaining < 0 {
		remaining = 0
	}
	return ShortsSeenStats{
		Seen:      seen,
		Eligible:  eligible,
		Remaining: remaining,
	}, nil
}

// ResetUserVideoSeen clears the user's current-cycle seen state and removes
// their persisted recommend/random feed snapshots so stale tokens restart
// cleanly on the new round. Watch history (user_video_events) and reactions
// (user_video_reactions) are preserved untouched.
func (c *Catalog) ResetUserVideoSeen(ctx context.Context, userID int64) (int, error) {
	if userID <= 0 {
		return 0, nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `DELETE FROM user_video_seen WHERE user_id = ?`, userID)
	if err != nil {
		return 0, err
	}
	cleared, _ := res.RowsAffected()

	if err := deleteOwnedSeenFilteredSessionsTx(ctx, tx, userID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(cleared), nil
}

// ListUserLikedVideoIDs returns visible canonical video IDs liked by userID,
// ordered from most recently liked to oldest.
func (c *Catalog) ListUserLikedVideoIDs(ctx context.Context, userID int64) ([]string, error) {
	if userID <= 0 {
		return nil, nil
	}
	// Keep "r.reaction != 'none'" explicitly: SQLite's partial-index planner
	// does not deduce "!= 'none'" from "= 'like'", and drops
	// idx_user_video_reactions_user_reaction_time (falling back to TEMP B-TREE)
	// without it.
	rows, err := c.db.QueryContext(ctx, `
SELECT r.video_id
  FROM user_video_reactions AS r
  JOIN videos ON videos.id = r.video_id
 WHERE r.user_id = ?
   AND r.reaction = 'like'
   AND r.reaction != 'none'
   AND COALESCE(videos.hidden, 0) = 0
   AND `+activeDriveWhereSQL+`
   AND `+uniqueVideoWhereSQL+`
 ORDER BY r.updated_at DESC, r.video_id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// UserSeenVideoIDs returns the subset of videoIDs recorded in user_video_seen
// for userID.
func (c *Catalog) UserSeenVideoIDs(
	ctx context.Context,
	userID int64,
	videoIDs []string,
) (map[string]struct{}, error) {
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
SELECT video_id
  FROM user_video_seen
 WHERE user_id = ?
   AND video_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (c *Catalog) queryUnseenShortsRowIDs(
	ctx context.Context,
	q sqlQueryer,
	userID int64,
	excludeVideoID string,
) ([]int64, error) {
	driveClause, driveArgs, err := c.activeDriveFilter(ctx, q)
	if err != nil {
		return nil, err
	}
	query := `
SELECT videos.rowid
  FROM videos
 WHERE COALESCE(videos.hidden, 0) = 0
   AND ` + uniqueVideoWhereSQL
	args := make([]any, 0, len(driveArgs)+3)
	if driveClause != "" {
		query += ` AND ` + driveClause
		args = append(args, driveArgs...)
	}
	query += `
   AND NOT EXISTS (
       SELECT 1
         FROM user_video_seen AS s
        WHERE s.user_id = ?
          AND s.video_id = videos.id
   )
   AND NOT EXISTS (
       SELECT 1
         FROM user_video_reactions AS r
        WHERE r.user_id = ?
          AND r.video_id = videos.id
          AND r.reaction = 'dislike'
   )`
	args = append(args, userID, userID)
	if excludeVideoID != "" {
		query += ` AND videos.id != ?`
		args = append(args, excludeVideoID)
	}

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rowIDs []int64
	for rows.Next() {
		var rowID int64
		if err := rows.Scan(&rowID); err != nil {
			return nil, err
		}
		rowIDs = append(rowIDs, rowID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return rowIDs, nil
}

// CreateShortsUnseenSnapshot builds a Fisher-Yates shuffled SFB1 rowid snapshot
// for mode ("recommend" or "random") containing videos not yet seen by userID
// and not disliked by userID (and excluding excludeVideoID when provided, e.g.
// the currently playing `after` anchor so a round-boundary request does not
// create a single-item mini-round that immediately empties itself).
//
// The common read-only path executes outside any write transaction so opening
// Shorts never acquires SQLite's IMMEDIATE write lock while unseen videos
// remain. Only when zero unseen videos remain does it acquire a write
// transaction, double-check unseen availability, atomically clear
// user_video_seen plus the user's stale recommend/random persisted sessions,
// postpone the most recently seen tail to the end of the new shuffle, and set
// CycleReset = true.
func (c *Catalog) CreateShortsUnseenSnapshot(
	ctx context.Context,
	userID int64,
	mode string,
	excludeVideoID string,
) (ShortsUnseenSnapshotResult, error) {
	if mode != "random" {
		mode = "recommend"
	}
	excludeVideoID = strings.TrimSpace(excludeVideoID)
	if userID <= 0 {
		snap, err := c.createAllVisibleRowIDSnapshot(ctx, mode)
		if err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
		return ShortsUnseenSnapshotResult{Snapshot: snap}, nil
	}

	// Fast read-only path: single deferred WAL snapshot without taking the IMMEDIATE write lock.
	readTx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	unseenRowIDs, err := c.queryUnseenShortsRowIDs(ctx, readTx, userID, excludeVideoID)
	_ = readTx.Rollback()
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	if len(unseenRowIDs) > 0 {
		rand.Shuffle(len(unseenRowIDs), func(i, j int) {
			unseenRowIDs[i], unseenRowIDs[j] = unseenRowIDs[j], unseenRowIDs[i]
		})
		return ShortsUnseenSnapshotResult{
			Snapshot: &ShortsFeedSnapshot{
				Version:     2,
				Mode:        mode,
				OwnerUserID: userID,
				RowIDs:      encodeRowIDSnapshot(mode, unseenRowIDs),
			},
		}, nil
	}

	// Slow path: zero unseen videos found. Acquire the IMMEDIATE write
	// transaction and double-check in case another tab just reset the cycle or
	// a scan just inserted new videos.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	defer tx.Rollback()

	unseenRowIDs, err = c.queryUnseenShortsRowIDs(ctx, tx, userID, excludeVideoID)
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	if len(unseenRowIDs) > 0 {
		if err := tx.Commit(); err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
		rand.Shuffle(len(unseenRowIDs), func(i, j int) {
			unseenRowIDs[i], unseenRowIDs[j] = unseenRowIDs[j], unseenRowIDs[i]
		})
		return ShortsUnseenSnapshotResult{
			Snapshot: &ShortsFeedSnapshot{
				Version:     2,
				Mode:        mode,
				OwnerUserID: userID,
				RowIDs:      encodeRowIDSnapshot(mode, unseenRowIDs),
			},
		}, nil
	}

	// Distinguish an empty/all-disliked catalog from a completed full-library cycle.
	eligDriveClause, eligDriveArgs, err := c.activeDriveFilter(ctx, tx)
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	eligQuery := `
SELECT videos.rowid, videos.id
  FROM videos
 WHERE COALESCE(videos.hidden, 0) = 0
   AND ` + uniqueVideoWhereSQL
	eligArgs := make([]any, 0, len(eligDriveArgs)+1)
	if eligDriveClause != "" {
		eligQuery += ` AND ` + eligDriveClause
		eligArgs = append(eligArgs, eligDriveArgs...)
	}
	eligQuery += `
   AND NOT EXISTS (
       SELECT 1
         FROM user_video_reactions AS r
        WHERE r.user_id = ?
          AND r.video_id = videos.id
          AND r.reaction = 'dislike'
   )`
	eligArgs = append(eligArgs, userID)
	eligibleRows, err := tx.QueryContext(ctx, eligQuery, eligArgs...)
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	type eligibleEntry struct {
		rowID int64
		id    string
	}
	var eligible []eligibleEntry
	for eligibleRows.Next() {
		var entry eligibleEntry
		if err := eligibleRows.Scan(&entry.rowID, &entry.id); err != nil {
			eligibleRows.Close()
			return ShortsUnseenSnapshotResult{}, err
		}
		eligible = append(eligible, entry)
	}
	if err := eligibleRows.Err(); err != nil {
		eligibleRows.Close()
		return ShortsUnseenSnapshotResult{}, err
	}
	_ = eligibleRows.Close()

	if len(eligible) == 0 {
		if err := tx.Commit(); err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
		return ShortsUnseenSnapshotResult{
			Snapshot: &ShortsFeedSnapshot{
				Version:     2,
				Mode:        mode,
				OwnerUserID: userID,
				RowIDs:      encodeRowIDSnapshot(mode, nil),
			},
		}, nil
	}

	// When only one eligible video exists and it matches excludeVideoID (e.g.
	// the user opened after=<soleVideo> before ever marking it seen), check
	// whether it was actually seen before declaring a cycle reset.
	if excludeVideoID != "" && len(eligible) == 1 && eligible[0].id == excludeVideoID {
		var alreadySeen int
		if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
    SELECT 1
      FROM user_video_seen
     WHERE user_id = ?
       AND video_id = ?
)`, userID, excludeVideoID).Scan(&alreadySeen); err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
		if alreadySeen == 0 {
			if err := tx.Commit(); err != nil {
				return ShortsUnseenSnapshotResult{}, err
			}
			return ShortsUnseenSnapshotResult{
				Snapshot: &ShortsFeedSnapshot{
					Version:     2,
					Mode:        mode,
					OwnerUserID: userID,
					RowIDs:      encodeRowIDSnapshot(mode, []int64{eligible[0].rowID}),
				},
			}, nil
		}
	}

	// Capture the most recently seen tail (plus excludeVideoID when present and
	// more than one eligible video exists) before clearing user_video_seen so
	// the new round avoids immediately repeating the previous round's ending.
	tailLimit := min(maxShortsCyclePostponeTail, len(eligible)/3)
	var recentTailIDs []string
	recentTailSet := make(map[string]struct{}, tailLimit+1)
	if excludeVideoID != "" && len(eligible) > 1 {
		recentTailIDs = append(recentTailIDs, excludeVideoID)
		recentTailSet[excludeVideoID] = struct{}{}
	}
	if len(recentTailIDs) < tailLimit {
		tailRows, err := tx.QueryContext(ctx, `
SELECT video_id
  FROM user_video_seen
 WHERE user_id = ?
 ORDER BY seen_at DESC, video_id ASC
 LIMIT ?`, userID, tailLimit)
		if err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
		for tailRows.Next() {
			var id string
			if err := tailRows.Scan(&id); err != nil {
				tailRows.Close()
				return ShortsUnseenSnapshotResult{}, err
			}
			if _, dup := recentTailSet[id]; dup {
				continue
			}
			recentTailIDs = append(recentTailIDs, id)
			recentTailSet[id] = struct{}{}
			if len(recentTailIDs) >= tailLimit {
				break
			}
		}
		if err := tailRows.Err(); err != nil {
			tailRows.Close()
			return ShortsUnseenSnapshotResult{}, err
		}
		_ = tailRows.Close()
	}

	delRes, err := tx.ExecContext(ctx, `DELETE FROM user_video_seen WHERE user_id = ?`, userID)
	if err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}
	clearedSeen, _ := delRes.RowsAffected()
	cycleReset := clearedSeen > 0
	if cycleReset {
		if err := deleteOwnedSeenFilteredSessionsTx(ctx, tx, userID); err != nil {
			return ShortsUnseenSnapshotResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ShortsUnseenSnapshotResult{}, err
	}

	headRowIDs := make([]int64, 0, len(eligible))
	tailRowIDs := make([]int64, 0, len(recentTailSet))
	for _, entry := range eligible {
		if _, postpone := recentTailSet[entry.id]; postpone {
			tailRowIDs = append(tailRowIDs, entry.rowID)
		} else {
			headRowIDs = append(headRowIDs, entry.rowID)
		}
	}
	rand.Shuffle(len(headRowIDs), func(i, j int) {
		headRowIDs[i], headRowIDs[j] = headRowIDs[j], headRowIDs[i]
	})
	rand.Shuffle(len(tailRowIDs), func(i, j int) {
		tailRowIDs[i], tailRowIDs[j] = tailRowIDs[j], tailRowIDs[i]
	})
	orderedRowIDs := append(headRowIDs, tailRowIDs...)

	return ShortsUnseenSnapshotResult{
		Snapshot: &ShortsFeedSnapshot{
			Version:     2,
			Mode:        mode,
			OwnerUserID: userID,
			RowIDs:      encodeRowIDSnapshot(mode, orderedRowIDs),
		},
		RecentTailIDs: recentTailIDs,
		CycleReset:    cycleReset,
	}, nil
}

// VisibleVideosByRowIDsUnseen fetches currently visible videos matching rowIDs
// while excluding any video recorded in user_video_seen or disliked by userID.
func (c *Catalog) VisibleVideosByRowIDsUnseen(
	ctx context.Context,
	userID int64,
	rowIDs []int64,
) (map[int64]*Video, error) {
	if userID <= 0 {
		return c.VisibleVideosByRowIDs(ctx, rowIDs)
	}
	if len(rowIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rowIDs)), ",")
	args := make([]any, 0, len(rowIDs)+2)
	for _, id := range rowIDs {
		args = append(args, id)
	}
	args = append(args, userID, userID)

	rows, err := c.db.QueryContext(ctx,
		`SELECT videos.rowid, `+allVideoCols+`
		   FROM videos
		  WHERE videos.rowid IN (`+placeholders+`)
		    AND COALESCE(videos.hidden, 0) = 0
		    AND `+activeDriveWhereSQL+`
		    AND `+uniqueVideoWhereSQL+`
		    AND NOT EXISTS (
		        SELECT 1
		          FROM user_video_seen AS s
		         WHERE s.user_id = ?
		           AND s.video_id = videos.id
		    )
		    AND NOT EXISTS (
		        SELECT 1
		          FROM user_video_reactions AS r
		         WHERE r.user_id = ?
		           AND r.video_id = videos.id
		           AND r.reaction = 'dislike'
		    )`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byRowID := make(map[int64]*Video, len(rowIDs))
	for rows.Next() {
		var rowID int64
		video, err := scanVideo(prefixRowScanner{inner: rows, first: &rowID})
		if err != nil {
			return nil, err
		}
		byRowID[rowID] = video
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return byRowID, nil
}
