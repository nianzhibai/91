package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

// RecallUserFilter pushes account-scoped exclusions (current-cycle seen videos,
// explicit dislikes, and self-liked hot suppression) directly into SQL recall
// queries via indexed NOT EXISTS predicates so large seen sets never starve
// bounded recall channels or inflate SQL NOT IN lists.
type RecallUserFilter struct {
	UserID              int64
	ExcludeSeen         bool
	ExcludeDisliked     bool
	ExcludeSelfLikedHot bool
}

func appendRecallUserFilter(
	where []string,
	args []any,
	filter RecallUserFilter,
	applySelfLikedHot bool,
) ([]string, []any) {
	if filter.UserID <= 0 {
		return where, args
	}
	if filter.ExcludeSeen {
		where = append(where, `NOT EXISTS (
			SELECT 1
			  FROM user_video_seen AS s
			 WHERE s.user_id = ?
			   AND s.video_id = videos.id
		)`)
		args = append(args, filter.UserID)
	}
	if filter.ExcludeDisliked {
		where = append(where, `NOT EXISTS (
			SELECT 1
			  FROM user_video_reactions AS r
			 WHERE r.user_id = ?
			   AND r.video_id = videos.id
			   AND r.reaction = 'dislike'
		)`)
		args = append(args, filter.UserID)
	}
	if applySelfLikedHot && filter.ExcludeSelfLikedHot {
		where = append(where, `NOT EXISTS (
			SELECT 1
			  FROM user_video_reactions AS r
			 WHERE r.user_id = ?
			   AND r.video_id = videos.id
			   AND r.reaction = 'like'
		)`)
		args = append(args, filter.UserID)
	}
	return where, args
}

// RecommendationItem pairs a card-ready VideoSummary with the lightweight
// metadata needed for multi-signal recommendation scoring and diversity control.
type RecommendationItem struct {
	Summary   *VideoSummary
	DriveID   string
	ParentID  string
	DirPath   string
	FileName  string
	Tags      []string
	CreatedAt time.Time
}

const recommendationItemCols = videoSummaryCols + `,
videos.drive_id, COALESCE(videos.parent_id, ''), COALESCE(videos.dir_path, ''),
COALESCE(videos.file_name, ''), COALESCE(videos.tags, '[]'), videos.created_at`

func scanRecommendationItem(scanner rowScanner) (*RecommendationItem, error) {
	var v VideoSummary
	var thumbUpdatedAt, previewUpdatedAt, publishedAt, createdAt int64
	var badgesJSON, tagsJSON string
	var item RecommendationItem

	if err := scanner.Scan(
		&v.ID, &v.Title, &v.Author, &v.DurationSeconds, &v.ThumbnailURL,
		&thumbUpdatedAt, &previewUpdatedAt,
		&v.Views, &v.Favorites, &v.Comments, &v.Likes, &v.Dislikes,
		&badgesJSON, &publishedAt,
		&item.DriveID, &item.ParentID, &item.DirPath, &item.FileName, &tagsJSON, &createdAt,
	); err != nil {
		return nil, err
	}
	if badgesJSON != "" && badgesJSON != "[]" {
		_ = json.Unmarshal([]byte(badgesJSON), &v.Badges)
	}
	if v.Badges == nil {
		v.Badges = []string{}
	}
	if thumbUpdatedAt > 0 {
		v.ThumbnailUpdatedAt = time.UnixMilli(thumbUpdatedAt)
	}
	if previewUpdatedAt > 0 {
		v.PreviewUpdatedAt = time.UnixMilli(previewUpdatedAt)
	}
	v.PublishedAt = time.UnixMilli(publishedAt)
	item.Summary = &v
	if tagsJSON != "" && tagsJSON != "[]" {
		_ = json.Unmarshal([]byte(tagsJSON), &item.Tags)
	} else {
		item.Tags = []string{}
	}
	if createdAt > 0 {
		item.CreatedAt = time.UnixMilli(createdAt)
	}
	return &item, nil
}

const (
	// tagRecallExactScanLimit is the per-tag video_tags row threshold below
	// which RecallRecommendationsByTags scans every matching row for exact
	// Top-K newest + Algorithm R reservoir sampling. Broad tags exceeding this
	// threshold switch to O(1) bounded rowid-window sampling on idx_video_tags_tag
	// so a single ubiquitous tag never triggers a full-corpus join.
	tagRecallExactScanLimit = 2000
	tagRecallBroadWindows   = 4
)

// RecallRecommendationsByTags fetches visible videos matching any tag in tags
// (including tags projected from deduplicated source rows). Tags with at most
// tagRecallExactScanLimit assignments are scanned completely through a bounded
// min-heap (newest) + Algorithm R reservoir (older); broad tags exceeding that
// threshold are sampled via bounded rowid windows over idx_video_tags_tag.
func (c *Catalog) RecallRecommendationsByTags(
	ctx context.Context,
	tags []string,
	excludeIDs []string,
	readyOnly bool,
	recentLimit int,
	sampleLimit int,
	rng *rand.Rand,
	filter RecallUserFilter,
) ([]*RecommendationItem, error) {
	cleanedTags := uniqueStrings(cleanLabels(tags))
	if len(cleanedTags) == 0 || (recentLimit <= 0 && sampleLimit <= 0) {
		return nil, nil
	}
	recentLimit = max(0, recentLimit)
	sampleLimit = max(0, sampleLimit)

	tagIDs, err := c.resolveTagIDsByLabels(ctx, cleanedTags)
	if err != nil || len(tagIDs) == 0 {
		return nil, err
	}

	excludeSet := makeExcludeSet(excludeIDs)

	var exactTagIDs, broadTagIDs []int64
	for _, tagID := range tagIDs {
		broad, err := c.tagExceedsExactScanLimit(ctx, tagID, tagRecallExactScanLimit)
		if err != nil {
			return nil, err
		}
		if broad {
			broadTagIDs = append(broadTagIDs, tagID)
		} else {
			exactTagIDs = append(exactTagIDs, tagID)
		}
	}

	recentHeap := make([]taggedRow, 0, recentLimit)
	reservoir := make([]string, 0, sampleLimit)
	olderSeen := 0
	offerOlder := func(id string) {
		if sampleLimit <= 0 {
			return
		}
		olderSeen++
		if len(reservoir) < sampleLimit {
			reservoir = append(reservoir, id)
			return
		}
		var idx int
		if rng != nil {
			idx = rng.IntN(olderSeen)
		} else {
			idx = rand.IntN(olderSeen)
		}
		if idx < sampleLimit {
			reservoir[idx] = id
		}
	}

	seen := make(map[string]struct{}, recentLimit+sampleLimit)
	consumeRows := func(querySQL string, args ...any) (int, error) {
		rows, err := c.db.QueryContext(ctx, querySQL, args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()

		count := 0
		for rows.Next() {
			var row taggedRow
			if err := rows.Scan(&row.id, &row.publishedAt); err != nil {
				return count, err
			}
			count++
			if _, skip := excludeSet[row.id]; skip {
				continue
			}
			if _, dup := seen[row.id]; dup {
				continue
			}
			seen[row.id] = struct{}{}

			if recentLimit == 0 {
				offerOlder(row.id)
				continue
			}
			if len(recentHeap) < recentLimit {
				recentHeap = pushRecentMinHeap(recentHeap, row)
				continue
			}
			if taggedRowNewer(row, recentHeap[0]) {
				evicted := recentHeap[0]
				recentHeap[0] = row
				siftDownRecentMinHeap(recentHeap, 0)
				offerOlder(evicted.id)
			} else {
				offerOlder(row.id)
			}
		}
		return count, rows.Err()
	}

	nonSelfDedup, err := c.hasNonSelfDedup(ctx)
	if err != nil {
		return nil, err
	}
	driveClause, driveArgs, err := c.recommendationDriveClause(ctx)
	if err != nil {
		return nil, err
	}

	if len(exactTagIDs) > 0 {
		querySQL, args := tagRecallExactByIDsSQL(exactTagIDs, readyOnly, nonSelfDedup, driveClause, driveArgs, filter)
		if _, err := consumeRows(querySQL, args...); err != nil {
			return nil, err
		}
	}

	for _, tagID := range broadTagIDs {
		if err := c.scanBroadTagWindows(ctx, tagID, readyOnly, nonSelfDedup, driveClause, driveArgs, recentLimit, sampleLimit, rng, filter, consumeRows); err != nil {
			return nil, err
		}
	}

	if len(recentHeap) == 0 && len(reservoir) == 0 {
		return nil, nil
	}

	slices.SortFunc(recentHeap, func(a, b taggedRow) int {
		if a.publishedAt != b.publishedAt {
			if a.publishedAt > b.publishedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})

	selectedIDs := make([]string, 0, len(recentHeap)+len(reservoir))
	for _, row := range recentHeap {
		selectedIDs = append(selectedIDs, row.id)
	}
	selectedIDs = append(selectedIDs, reservoir...)

	return c.recommendationItemsByIDsOrdered(ctx, selectedIDs)
}

func (c *Catalog) resolveTagIDsByLabels(ctx context.Context, cleanedTags []string) ([]int64, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(cleanedTags)), ",")
	args := make([]any, len(cleanedTags))
	for i, tag := range cleanedTags {
		args[i] = tag
	}
	rows, err := c.db.QueryContext(
		ctx,
		`SELECT id FROM tags WHERE label COLLATE NOCASE IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// tagExceedsExactScanLimit probes idx_video_tags_tag without touching the table
// heap to decide whether tagID has more than limit assignments.
func (c *Catalog) tagExceedsExactScanLimit(ctx context.Context, tagID int64, limit int) (bool, error) {
	var rowID int64
	err := c.db.QueryRowContext(
		ctx,
		`SELECT rowid FROM video_tags WHERE tag_id = ? ORDER BY rowid ASC LIMIT 1 OFFSET ?`,
		tagID, limit,
	).Scan(&rowID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

const broadTagRowIDBoundsSQL = `SELECT (SELECT MIN(rowid) FROM video_tags WHERE tag_id = ?), (SELECT MAX(rowid) FROM video_tags WHERE tag_id = ?)`

func (c *Catalog) hasNonSelfDedup(ctx context.Context) (bool, error) {
	var has int
	if err := c.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM video_dedup_representatives WHERE representative_id != video_id)`).Scan(&has); err != nil {
		return false, err
	}
	return has != 0, nil
}

// recommendationDriveClause returns an empty clause when every video belongs
// to an active drive, otherwise a covering-index-friendly +videos.drive_id IN (...)
// filter avoiding per-row correlated EXISTS (SELECT 1 FROM drives) probes.
func (c *Catalog) recommendationDriveClause(ctx context.Context) (string, []any, error) {
	driveIDs, err := c.activeDriveIDList(ctx, c.db)
	if err != nil {
		return "", nil, err
	}
	if len(driveIDs) == 0 {
		return "", nil, nil
	}
	onlyActive, err := hasOnlyActiveDrives(ctx, c.db, driveIDs)
	if err != nil {
		return "", nil, err
	}
	if onlyActive {
		return "", nil, nil
	}
	clause, args := buildActiveDriveClause(driveIDs)
	return "+" + clause, args, nil
}

func (c *Catalog) scanBroadTagWindows(
	ctx context.Context,
	tagID int64,
	readyOnly bool,
	nonSelfDedup bool,
	driveClause string,
	driveArgs []any,
	recentLimit int,
	sampleLimit int,
	rng *rand.Rand,
	filter RecallUserFilter,
	consume func(querySQL string, args ...any) (int, error),
) error {
	var minRowID, maxRowID sql.NullInt64
	if err := c.db.QueryRowContext(ctx, broadTagRowIDBoundsSQL, tagID, tagID).Scan(&minRowID, &maxRowID); err != nil {
		return err
	}
	if !minRowID.Valid || !maxRowID.Valid || maxRowID.Int64 < minRowID.Int64 {
		return nil
	}

	// 1) Tail window over idx_video_tags_tag captures recently tagged/inserted items.
	tailLimit := max(recentLimit*4, 96)
	tailSQL, tailFilterArgs := broadTagRecallTailSQL(readyOnly, nonSelfDedup, driveClause, driveArgs, filter)
	tailArgs := append([]any{tagID}, tailFilterArgs...)
	tailArgs = append(tailArgs, tailLimit)
	tailGot, err := consume(tailSQL, tailArgs...)
	if err != nil {
		return err
	}
	if tailGot < tailLimit {
		// The tail query scanned the entire tag down to minRowID without
		// hitting LIMIT, so every remaining eligible row has already been
		// visited; random pivot windows would only re-scan the same rows.
		return nil
	}

	// 2) Random rowid pivot windows reach older back-catalog entries in O(1) per window.
	span := maxRowID.Int64 - minRowID.Int64 + 1
	perWindow := max(sampleLimit*2, 48)
	windowSQL, windowFilterArgs := broadTagRecallWindowSQL(readyOnly, nonSelfDedup, driveClause, driveArgs, false, filter)
	wrapSQL, wrapFilterArgs := broadTagRecallWindowSQL(readyOnly, nonSelfDedup, driveClause, driveArgs, true, filter)
	for w := 0; w < tagRecallBroadWindows; w++ {
		var offset int64
		if rng != nil {
			offset = rng.Int64N(span)
		} else {
			offset = rand.Int64N(span)
		}
		pivot := minRowID.Int64 + offset
		windowArgs := append([]any{tagID, pivot}, windowFilterArgs...)
		windowArgs = append(windowArgs, perWindow)
		got, err := consume(windowSQL, windowArgs...)
		if err != nil {
			return err
		}
		if got < perWindow {
			wrapArgs := append([]any{tagID, pivot}, wrapFilterArgs...)
			wrapArgs = append(wrapArgs, perWindow-got)
			if _, err := consume(wrapSQL, wrapArgs...); err != nil {
				return err
			}
		}
	}
	return nil
}

func tagRecallVisibleWhere(readyOnly bool, driveClause string, driveArgs []any, filter RecallUserFilter) (string, []any) {
	where := []string{
		"videos.is_canonical = 1",
		"COALESCE(videos.hidden, 0) = 0",
	}
	var args []any
	if readyOnly {
		// Match idx_videos_canonical_id_ready's expression column directly so
		// tag recall stays a covering index-only join without table heap reads.
		where = append(where, "CASE WHEN COALESCE(videos.thumbnail_url, '') != '' THEN 1 ELSE 0 END = 1")
	}
	if driveClause != "" {
		where = append(where, driveClause)
		args = append(args, driveArgs...)
	}
	where, args = appendRecallUserFilter(where, args, filter, false)
	return strings.Join(where, " AND "), args
}

func tagRecallExactByIDsSQL(tagIDs []int64, readyOnly, nonSelfDedup bool, driveClause string, driveArgs []any, filter RecallUserFilter) (string, []any) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(tagIDs)), ",")
	args := make([]any, len(tagIDs))
	for i, id := range tagIDs {
		args[i] = id
	}
	visibleWhere, filterArgs := tagRecallVisibleWhere(readyOnly, driveClause, driveArgs, filter)
	args = append(args, filterArgs...)
	if !nonSelfDedup {
		// Every canonical video represents only itself: probe the covering
		// idx_videos_canonical_id_ready directly from idx_video_tags_tag_video
		// with zero videos heap lookups.
		return `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  CROSS JOIN videos ON videos.id = vt.video_id
 WHERE vt.tag_id IN (` + placeholders + `)
   AND ` + visibleWhere, args
	}
	querySQL := `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  JOIN videos tagged ON tagged.id = vt.video_id
   AND COALESCE(tagged.hidden, 0) = 0
  JOIN video_dedup_representatives representative
    ON representative.video_id = tagged.id
  JOIN videos ON videos.id = representative.representative_id
 WHERE vt.tag_id IN (` + placeholders + `)
   AND ` + visibleWhere
	return querySQL, args
}

func broadTagRecallTailSQL(readyOnly, nonSelfDedup bool, driveClause string, driveArgs []any, filter RecallUserFilter) (string, []any) {
	visibleWhere, filterArgs := tagRecallVisibleWhere(readyOnly, driveClause, driveArgs, filter)
	if !nonSelfDedup {
		return `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  CROSS JOIN videos ON videos.id = vt.video_id
 WHERE vt.tag_id = ?
   AND ` + visibleWhere + `
 ORDER BY vt.rowid DESC
 LIMIT ?`, filterArgs
	}
	return `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  CROSS JOIN videos tagged ON tagged.id = vt.video_id
   AND COALESCE(tagged.hidden, 0) = 0
  CROSS JOIN video_dedup_representatives representative
    ON representative.video_id = tagged.id
  CROSS JOIN videos ON videos.id = representative.representative_id
 WHERE vt.tag_id = ?
   AND ` + visibleWhere + `
 ORDER BY vt.rowid DESC
 LIMIT ?`, filterArgs
}

func broadTagRecallWindowSQL(readyOnly, nonSelfDedup bool, driveClause string, driveArgs []any, wrap bool, filter RecallUserFilter) (string, []any) {
	op := ">="
	if wrap {
		op = "<"
	}
	visibleWhere, filterArgs := tagRecallVisibleWhere(readyOnly, driveClause, driveArgs, filter)
	if !nonSelfDedup {
		return `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  CROSS JOIN videos ON videos.id = vt.video_id
 WHERE vt.tag_id = ?
   AND vt.rowid ` + op + ` ?
   AND ` + visibleWhere + `
 ORDER BY vt.rowid ASC
 LIMIT ?`, filterArgs
	}
	return `
SELECT videos.id, videos.published_at
  FROM video_tags vt
  CROSS JOIN videos tagged ON tagged.id = vt.video_id
   AND COALESCE(tagged.hidden, 0) = 0
  CROSS JOIN video_dedup_representatives representative
    ON representative.video_id = tagged.id
  CROSS JOIN videos ON videos.id = representative.representative_id
 WHERE vt.tag_id = ?
   AND vt.rowid ` + op + ` ?
   AND ` + visibleWhere + `
 ORDER BY vt.rowid ASC
 LIMIT ?`, filterArgs
}

type taggedRow struct {
	id          string
	publishedAt int64
}

func taggedRowNewer(a, b taggedRow) bool {
	if a.publishedAt != b.publishedAt {
		return a.publishedAt > b.publishedAt
	}
	return a.id < b.id
}

func taggedRowOlder(a, b taggedRow) bool {
	if a.publishedAt != b.publishedAt {
		return a.publishedAt < b.publishedAt
	}
	return a.id > b.id
}

func pushRecentMinHeap(h []taggedRow, row taggedRow) []taggedRow {
	h = append(h, row)
	idx := len(h) - 1
	for idx > 0 {
		parent := (idx - 1) / 2
		if !taggedRowOlder(h[idx], h[parent]) {
			break
		}
		h[idx], h[parent] = h[parent], h[idx]
		idx = parent
	}
	return h
}

func siftDownRecentMinHeap(h []taggedRow, idx int) {
	n := len(h)
	for {
		left := 2*idx + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && taggedRowOlder(h[right], h[left]) {
			smallest = right
		}
		if !taggedRowOlder(h[smallest], h[idx]) {
			break
		}
		h[idx], h[smallest] = h[smallest], h[idx]
		idx = smallest
	}
}

func (c *Catalog) recommendationItemsByIDsOrdered(
	ctx context.Context,
	ids []string,
) ([]*RecommendationItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	const chunkSize = 200
	byID := make(map[string]*RecommendationItem, len(ids))
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		items, err := c.queryRecommendationItems(
			ctx,
			`SELECT `+recommendationItemCols+` FROM videos
			  WHERE videos.id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			byID[item.Summary.ID] = item
		}
	}
	out := make([]*RecommendationItem, 0, len(ids))
	for _, id := range ids {
		if item := byID[id]; item != nil {
			out = append(out, item)
		}
	}
	return out, nil
}

// RecallRecommendationsByAuthor fetches visible videos by the same author,
// combining recent items with a rowid-pivoted sample when the author has a
// large back catalog. Excluded IDs are filtered in Go while streaming from
// idx_videos_canonical_author so unbounded dislike sets never grow SQL NOT IN
// parameter lists.
func (c *Catalog) RecallRecommendationsByAuthor(
	ctx context.Context,
	author string,
	excludeIDs []string,
	readyOnly bool,
	limit int,
	rng *rand.Rand,
	filter RecallUserFilter,
) ([]*RecommendationItem, error) {
	author = strings.TrimSpace(author)
	if author == "" || limit <= 0 {
		return nil, nil
	}
	excludeSet := makeExcludeSet(excludeIDs)
	driveClause, driveArgs, err := c.recommendationDriveClause(ctx)
	if err != nil {
		return nil, err
	}
	baseWhere, baseArgs := authorRecallFilter(author, readyOnly, driveClause, driveArgs)
	baseWhere, baseArgs = appendRecallUserFilter(baseWhere, baseArgs, filter, false)
	whereSQL := strings.Join(baseWhere, " AND ")

	recentLimit := limit
	sampleLimit := 0
	if limit >= 6 {
		recentLimit = (limit + 1) / 2
		sampleLimit = limit - recentLimit
	}

	out := make([]*RecommendationItem, 0, limit)
	seen := make(map[string]struct{}, limit)

	recentArgs := append(append([]any(nil), baseArgs...), recommendationScanLimit(recentLimit, len(excludeSet), maxRecommendationStreamScanCap))
	recent, err := c.queryRecommendationItemsFiltered(
		ctx,
		latestRecommendationItemsSQL(whereSQL),
		recentLimit,
		excludeSet,
		seen,
		recentArgs...,
	)
	if err != nil {
		return nil, err
	}
	out = append(out, recent...)

	if sampleLimit > 0 && len(recent) >= recentLimit {
		sampled, err := c.sampleRecommendationItemsByRowID(ctx, whereSQL, baseArgs, sampleLimit, 1, excludeSet, seen, rng)
		if err != nil {
			return nil, err
		}
		out = append(out, sampled...)
	}
	return out, nil
}

// RecallRecommendationsBySiblingDirectory fetches visible videos on the same
// drive living under the same parent directory prefix (dir_path) but in a
// different direct directory than parentID.
//
// It skip-scans distinct descendant dir_path values via the covering index
// idx_videos_canonical_drive_dirpath and pulls a small newest slice per sibling
// directory via equality on dir_path. The scan expands outward from
// excludeDirPath (the anchor's own directory), alternating the next and the
// previous directory in path order, so adjacent folders such as the previous
// and next season are reached first instead of whichever folders sort first
// under the parent. Without an anchor directory it walks forward from the
// start of the parent prefix.
func (c *Catalog) RecallRecommendationsBySiblingDirectory(
	ctx context.Context,
	driveID string,
	parentID string,
	parentDirPrefix string,
	excludeDirPath string,
	excludeIDs []string,
	readyOnly bool,
	limit int,
) ([]*RecommendationItem, error) {
	driveID = strings.TrimSpace(driveID)
	parentDirPrefix = strings.Trim(strings.TrimSpace(parentDirPrefix), "/")
	excludeDirPath = strings.Trim(strings.TrimSpace(excludeDirPath), "/")
	if driveID == "" || parentDirPrefix == "" || limit <= 0 {
		return nil, nil
	}
	active, err := c.isActiveDrive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, nil
	}

	excludeSet := makeExcludeSet(excludeIDs)
	lower := parentDirPrefix + "/"
	upper := parentDirPrefix + "0"

	// Both cursors are exclusive bounds. Starting both at the anchor directory
	// skips it in each direction; without one the forward cursor starts at the
	// prefix itself and there is nothing before it.
	forward, backward := lower, ""
	forwardDone, backwardDone := false, true
	if excludeDirPath > lower && excludeDirPath < upper {
		forward, backward = excludeDirPath, excludeDirPath
		backwardDone = false
	}

	perDir := max(3, (limit+3)/4)
	maxProbes := max(8, limit)

	out := make([]*RecommendationItem, 0, limit)
	seen := make(map[string]struct{}, limit)

	for probes, useForward := 0, true; probes < maxProbes && len(out) < limit && !(forwardDone && backwardDone); probes++ {
		if forwardDone {
			useForward = false
		} else if backwardDone {
			useForward = true
		}
		var dirPath string
		var err error
		if useForward {
			err = c.db.QueryRowContext(ctx, siblingDirectoryNextDirSQL, driveID, forward, upper).Scan(&dirPath)
		} else {
			err = c.db.QueryRowContext(ctx, siblingDirectoryPrevDirSQL, driveID, lower, backward).Scan(&dirPath)
		}
		if errors.Is(err, sql.ErrNoRows) {
			if useForward {
				forwardDone = true
			} else {
				backwardDone = true
			}
			useForward = !useForward
			continue
		}
		if err != nil {
			return nil, err
		}
		if useForward {
			forward = dirPath
		} else {
			backward = dirPath
		}
		useForward = !useForward

		need := min(perDir, limit-len(out))
		where, args := siblingDirectoryExactFilter(driveID, dirPath, parentID, readyOnly)
		args = append(args, recommendationScanLimit(need, len(excludeSet)+len(seen), maxRecommendationStreamScanCap))
		items, err := c.queryRecommendationItemsFiltered(
			ctx,
			latestRecommendationItemsSQL(strings.Join(where, " AND ")),
			need,
			excludeSet,
			seen,
			args...,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}

	slices.SortFunc(out, func(a, b *RecommendationItem) int {
		if !a.Summary.PublishedAt.Equal(b.Summary.PublishedAt) {
			if a.Summary.PublishedAt.After(b.Summary.PublishedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Summary.ID, b.Summary.ID)
	})
	return out, nil
}

// siblingDirectoryNextDirSQL advances to the next distinct descendant dir_path
// after an exclusive lower bound using the covering index
// idx_videos_canonical_drive_dirpath without touching the main videos table or
// sorting.
const siblingDirectoryNextDirSQL = `
SELECT videos.dir_path
  FROM videos
 WHERE videos.drive_id = ?
   AND videos.dir_path != ''
   AND videos.dir_path > ?
   AND videos.dir_path < ?
   AND COALESCE(videos.hidden, 0) = 0
   AND ` + uniqueVideoWhereSQL + `
 ORDER BY videos.dir_path ASC
 LIMIT 1`

// siblingDirectoryPrevDirSQL steps back to the previous distinct descendant
// dir_path before an exclusive upper bound, reading the same index in reverse.
const siblingDirectoryPrevDirSQL = `
SELECT videos.dir_path
  FROM videos
 WHERE videos.drive_id = ?
   AND videos.dir_path != ''
   AND videos.dir_path >= ?
   AND videos.dir_path < ?
   AND COALESCE(videos.hidden, 0) = 0
   AND ` + uniqueVideoWhereSQL + `
 ORDER BY videos.dir_path DESC
 LIMIT 1`

// siblingDirectoryExactFilter restricts recall to one exact descendant dir_path
// on driveID outside parentID. Equality on (drive_id, dir_path) lets SQLite
// read published_at DESC, id ASC directly from idx_videos_canonical_drive_dirpath
// with no TEMP B-TREE sort.
func siblingDirectoryExactFilter(
	driveID string,
	dirPath string,
	parentID string,
	readyOnly bool,
) ([]string, []any) {
	where := recommendationBaseFilterFast(readyOnly, "")
	where = append(where,
		"videos.drive_id = ?",
		"videos.dir_path != ''",
		"videos.dir_path = ?",
	)
	args := []any{driveID, dirPath}
	if strings.TrimSpace(parentID) != "" {
		where = append(where, "COALESCE(videos.parent_id, '') != ?")
		args = append(args, parentID)
	}
	return where, args
}

// authorRecallFilter restricts recall to one author. The non-empty author
// term repeats idx_videos_canonical_author's partial-index predicate: SQLite
// only uses a partial index when the query states its WHERE terms, and cannot
// infer them from author = ?.
func authorRecallFilter(author string, readyOnly bool, driveClause string, driveArgs []any) ([]string, []any) {
	where := recommendationBaseFilterFast(readyOnly, driveClause)
	where = append(where,
		"COALESCE(videos.author, '') != ''",
		"videos.author COLLATE NOCASE = ?",
	)
	args := make([]any, 0, len(driveArgs)+1)
	args = append(args, driveArgs...)
	args = append(args, author)
	return where, args
}

// latestRecommendationItemsSQL selects the newest recommendation items
// matching whereSQL; the caller appends the LIMIT argument.
func latestRecommendationItemsSQL(whereSQL string) string {
	return `SELECT ` + recommendationItemCols + ` FROM videos
		  WHERE ` + whereSQL + `
		  ORDER BY videos.published_at DESC, videos.id ASC
		  LIMIT ?`
}

// RecallRecommendationsRandom samples visible videos across the full catalog
// using random rowid pivots (no ORDER BY RANDOM, no latest-only truncation).
func (c *Catalog) RecallRecommendationsRandom(
	ctx context.Context,
	excludeIDs []string,
	readyOnly bool,
	limit int,
	rng *rand.Rand,
) ([]*RecommendationItem, error) {
	if limit <= 0 {
		return nil, nil
	}
	driveClause, driveArgs, err := c.recommendationDriveClause(ctx)
	if err != nil {
		return nil, err
	}
	whereSQL := strings.Join(recommendationBaseFilterFast(readyOnly, driveClause), " AND ")
	return c.sampleRecommendationItemsByRowID(ctx, whereSQL, driveArgs, limit, 3, makeExcludeSet(excludeIDs), nil, rng)
}

// HydrateRecommendationItemTags enriches recalled items with all effective tags
// projected onto each canonical representative via video_dedup_representatives.
func (c *Catalog) HydrateRecommendationItemTags(ctx context.Context, items []*RecommendationItem) error {
	if len(items) == 0 {
		return nil
	}
	// Separate recall channels can return distinct items for the same video;
	// every one of them must receive the projected tags, not only the first.
	byID := make(map[string][]*RecommendationItem, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || item.Summary == nil || item.Summary.ID == "" {
			continue
		}
		id := item.Summary.ID
		if _, seen := byID[id]; !seen {
			ids = append(ids, id)
		}
		byID[id] = append(byID[id], item)
	}
	if len(ids) == 0 {
		return nil
	}

	projected, err := c.projectedTagsByRepresentative(ctx, ids)
	if err != nil {
		return err
	}
	for id, labels := range projected {
		if len(labels) == 0 {
			continue
		}
		for _, item := range byID[id] {
			item.Tags = uniqueStrings(cleanLabels(append(item.Tags, labels...)))
		}
	}
	return nil
}

// projectedTagsByRepresentative returns, for each canonical representative ID,
// the tag labels of every visible video it represents, so recommendation
// scoring sees tags assigned to any deduplicated copy.
func (c *Catalog) projectedTagsByRepresentative(ctx context.Context, representativeIDs []string) (map[string][]string, error) {
	nonSelfDedup, err := c.hasNonSelfDedup(ctx)
	if err != nil {
		return nil, err
	}
	const chunkSize = 200
	projected := make(map[string][]string, len(representativeIDs))
	for start := 0; start < len(representativeIDs); start += chunkSize {
		chunk := representativeIDs[start:min(start+chunkSize, len(representativeIDs))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var querySQL string
		if !nonSelfDedup {
			querySQL = `
SELECT vt.video_id, t.label
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
  JOIN videos tagged ON tagged.id = vt.video_id
 WHERE vt.video_id IN (` + placeholders + `)
   AND COALESCE(tagged.hidden, 0) = 0`
		} else {
			querySQL = `
SELECT DISTINCT representative.representative_id, t.label
  FROM video_dedup_representatives representative
  JOIN videos tagged ON tagged.id = representative.video_id
  JOIN video_tags vt ON vt.video_id = tagged.id
  JOIN tags t ON t.id = vt.tag_id
 WHERE representative.representative_id IN (` + placeholders + `)
   AND COALESCE(tagged.hidden, 0) = 0`
		}
		rows, err := c.db.QueryContext(ctx, querySQL, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var repID, label string
			if err := rows.Scan(&repID, &label); err != nil {
				rows.Close()
				return nil, err
			}
			projected[repID] = append(projected[repID], label)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return projected, nil
}

// DirectoryTagCounts returns per-tag video counts and the number of distinct
// tagged visible videos inside one directory for semantic-vs-archive
// classification.
func (c *Catalog) DirectoryTagCounts(ctx context.Context, driveID, parentID string) (map[string]int, int, error) {
	driveID = strings.TrimSpace(driveID)
	parentID = strings.TrimSpace(parentID)
	if driveID == "" || parentID == "" {
		return nil, 0, nil
	}
	rows, err := c.db.QueryContext(ctx, `
WITH dir_tags AS (
  SELECT DISTINCT videos.id AS video_id, lower(trim(t.label)) AS label
    FROM videos
    JOIN video_dedup_representatives representative
      ON representative.representative_id = videos.id
    JOIN videos tagged ON tagged.id = representative.video_id
     AND COALESCE(tagged.hidden, 0) = 0
    JOIN video_tags vt ON vt.video_id = tagged.id
    JOIN tags t ON t.id = vt.tag_id
   WHERE videos.drive_id = ?
     AND videos.parent_id = ?
     AND COALESCE(videos.hidden, 0) = 0
     AND `+activeDriveWhereSQL+`
     AND `+uniqueVideoWhereSQL+`
     AND trim(t.label) != ''
)
SELECT label, COUNT(*)
  FROM dir_tags
 GROUP BY label
UNION ALL
SELECT '', COUNT(DISTINCT video_id)
  FROM dir_tags
`, driveID, parentID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	counts := make(map[string]int)
	taggedVideos := 0
	for rows.Next() {
		var label string
		var count int
		if err := rows.Scan(&label, &count); err != nil {
			return nil, 0, err
		}
		if label == "" {
			taggedVideos = count
			continue
		}
		if count > 0 {
			counts[label] = count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return counts, taggedVideos, nil
}

const (
	// maxRecommendationStreamScanCap bounds indexed streaming queries (author,
	// latest, sibling, rowid) where SQLite yields rows lazily without TEMP B-TREE
	// sorting and stops immediately once want unexcluded rows are found.
	maxRecommendationStreamScanCap = 10_000
	// maxRecommendationSortScanCap bounds ORDER BY likes DESC Top-K heap queries
	// so large dislike sets cannot inflate the sort heap.
	maxRecommendationSortScanCap = 2_000
)

func makeExcludeSet(excludeIDs []string) map[string]struct{} {
	cleaned := cleanVideoIDs(excludeIDs)
	if len(cleaned) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(cleaned))
	for _, id := range cleaned {
		set[id] = struct{}{}
	}
	return set
}

// recommendationScanLimit returns a bounded SQL LIMIT large enough to absorb
// excluded/already-seen rows during Go-side streaming filtering without
// building unbounded SQL NOT IN lists or growing Top-K sort heaps indefinitely.
func recommendationScanLimit(want int, skipBudget int, capLimit int) int {
	if want <= 0 {
		return 0
	}
	budget := want + max(0, skipBudget)
	if floor := max(want*4, 64); budget < floor {
		budget = floor
	}
	if capLimit > 0 && budget > capLimit {
		budget = capLimit
	}
	return budget
}

func recommendationBaseFilter(readyOnly bool) []string {
	where := []string{
		"COALESCE(videos.hidden, 0) = 0",
		activeDriveWhereSQL,
		uniqueVideoWhereSQL,
	}
	if readyOnly {
		where = append(where, "COALESCE(videos.thumbnail_url, '') != ''")
	}
	return where
}

func recommendationBaseFilterFast(readyOnly bool, driveClause string) []string {
	where := []string{
		"COALESCE(videos.hidden, 0) = 0",
		uniqueVideoWhereSQL,
	}
	if driveClause != "" {
		where = append(where, driveClause)
	}
	if readyOnly {
		where = append(where, "COALESCE(videos.thumbnail_url, '') != ''")
	}
	return where
}

// recommendationRowIDBoundsSQL reads the first and last videos rowid.
const recommendationRowIDBoundsSQL = `SELECT (SELECT MIN(rowid) FROM videos), (SELECT MAX(rowid) FROM videos)`

func (c *Catalog) sampleRecommendationItemsByRowID(
	ctx context.Context,
	whereSQL string,
	baseArgs []any,
	limit int,
	windows int,
	exclude map[string]struct{},
	seen map[string]struct{},
	rng *rand.Rand,
) ([]*RecommendationItem, error) {
	if limit <= 0 {
		return nil, nil
	}
	// Pivot bounds come from the whole table and the windows below apply
	// whereSQL from each pivot. Each bound is its own subquery because SQLite
	// only reads a B-tree end for a lone MIN or MAX; both in one SELECT, or
	// either under whereSQL, scans every matching row.
	var minRowID, maxRowID sql.NullInt64
	if err := c.db.QueryRowContext(ctx, recommendationRowIDBoundsSQL).Scan(&minRowID, &maxRowID); err != nil {
		return nil, err
	}
	if !minRowID.Valid || !maxRowID.Valid || maxRowID.Int64 < minRowID.Int64 {
		return nil, nil
	}

	if seen == nil {
		seen = make(map[string]struct{}, limit)
	}
	span := maxRowID.Int64 - minRowID.Int64 + 1
	if span <= int64(limit+len(exclude)+len(seen)) {
		args := append(append([]any(nil), baseArgs...), recommendationScanLimit(limit, len(exclude)+len(seen), maxRecommendationStreamScanCap))
		return c.queryRecommendationItemsFiltered(
			ctx,
			`SELECT `+recommendationItemCols+` FROM videos
			  WHERE `+whereSQL+`
			  ORDER BY videos.rowid ASC
			  LIMIT ?`,
			limit,
			exclude,
			seen,
			args...,
		)
	}

	if windows < 1 {
		windows = 1
	}
	if windows > limit {
		windows = limit
	}

	perWindow := (limit + windows - 1) / windows
	out := make([]*RecommendationItem, 0, limit)

	for w := 0; w < windows && len(out) < limit; w++ {
		var offset int64
		if rng != nil {
			offset = rng.Int64N(span)
		} else {
			offset = rand.Int64N(span)
		}
		pivot := minRowID.Int64 + offset
		need := min(perWindow, limit-len(out))

		args := append(append([]any(nil), baseArgs...), pivot, recommendationScanLimit(need, len(exclude)+len(seen), maxRecommendationStreamScanCap))
		batch, err := c.queryRecommendationItemsFiltered(
			ctx,
			`SELECT `+recommendationItemCols+` FROM videos
			  WHERE `+whereSQL+` AND videos.rowid >= ?
			  ORDER BY videos.rowid ASC
			  LIMIT ?`,
			need,
			exclude,
			seen,
			args...,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)

		if len(batch) < need && len(out) < limit {
			wrapNeed := min(need-len(batch), limit-len(out))
			wrapArgs := append(append([]any(nil), baseArgs...), pivot, recommendationScanLimit(wrapNeed, len(exclude)+len(seen), maxRecommendationStreamScanCap))
			wrapped, err := c.queryRecommendationItemsFiltered(
				ctx,
				`SELECT `+recommendationItemCols+` FROM videos
				  WHERE `+whereSQL+` AND videos.rowid < ?
				  ORDER BY videos.rowid ASC
				  LIMIT ?`,
				wrapNeed,
				exclude,
				seen,
				wrapArgs...,
			)
			if err != nil {
				return nil, err
			}
			out = append(out, wrapped...)
		}
	}

	return out, nil
}

// queryRecommendationItemsFiltered streams rows from an indexed query, skips
// IDs present in exclude or seen in Go memory (avoiding unbounded SQL NOT IN
// lists), and closes the cursor as soon as want items are collected.
func (c *Catalog) queryRecommendationItemsFiltered(
	ctx context.Context,
	querySQL string,
	want int,
	exclude map[string]struct{},
	seen map[string]struct{},
	args ...any,
) ([]*RecommendationItem, error) {
	if want <= 0 {
		return nil, nil
	}
	rows, err := c.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*RecommendationItem, 0, want)
	for rows.Next() {
		item, err := scanRecommendationItem(rows)
		if err != nil {
			return nil, err
		}
		id := item.Summary.ID
		if _, skip := exclude[id]; skip {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if seen != nil {
			seen[id] = struct{}{}
		}
		out = append(out, item)
		if len(out) >= want {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Catalog) queryRecommendationItems(
	ctx context.Context,
	querySQL string,
	args ...any,
) ([]*RecommendationItem, error) {
	rows, err := c.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*RecommendationItem
	for rows.Next() {
		item, err := scanRecommendationItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
