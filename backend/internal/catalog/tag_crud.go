package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/tagging"
)

func (c *Catalog) CreateTagAndClassify(ctx context.Context, label string, source string) (int, error) {
	tag, err := c.ensureTag(ctx, label, source)
	if err != nil {
		return 0, err
	}
	return c.classifyTag(ctx, tag)
}

// UpdateTag 更新管理后台"编辑标签"内容。普通标签保存完整匹配规则；
// AV 标签只保存车牌前缀规则。
func (c *Catalog) UpdateTag(ctx context.Context, tagID int64, rule tagging.Rule) (Tag, error) {
	tag, err := c.getTagByID(ctx, tagID)
	if err != nil {
		return Tag{}, err
	}
	if strings.EqualFold(tag.Label, avTagLabel) {
		prefixes := tagging.CleanAVCodePrefixes(rule.AVCodePrefixes)
		rule = avRuleFromPrefixes(prefixes)
		rulesJSON, _ := json.Marshal(rule)
		if _, err := c.db.ExecContext(ctx,
			`UPDATE tags SET match_rules = ?, updated_at = ? WHERE id = ?`,
			string(rulesJSON), time.Now().UnixMilli(), tagID); err != nil {
			return Tag{}, err
		}
		if err := c.bumpTagRulesVersion(ctx); err != nil {
			return Tag{}, err
		}
		return c.getTagByID(ctx, tagID)
	}
	rule = cleanTagRule(rule)
	rulesJSON, _ := json.Marshal(rule)
	if _, err := c.db.ExecContext(ctx,
		`UPDATE tags SET match_rules = ?, updated_at = ? WHERE id = ?`,
		string(rulesJSON), time.Now().UnixMilli(), tagID); err != nil {
		return Tag{}, err
	}
	if err := c.bumpTagRulesVersion(ctx); err != nil {
		return Tag{}, err
	}
	return c.getTagByID(ctx, tagID)
}

// UpdateTagAndReconcile saves one rule and refreshes only assignments owned by
// that rule, including AV. It does not run unrelated tag rules or startup cleanup.
func (c *Catalog) UpdateTagAndReconcile(ctx context.Context, tagID int64, rule tagging.Rule) (Tag, int, error) {
	c.tagMaintenanceMu.Lock()
	defer c.tagMaintenanceMu.Unlock()

	tag, err := c.UpdateTag(ctx, tagID, rule)
	if err != nil {
		return Tag{}, 0, err
	}
	changed, err := c.reconcileTagAssignments(ctx, tag)
	return tag, changed, err
}

// ClassifyTagByID applies an existing tag's current rule to matching unlocked
// videos. It never creates new tag definitions.
func (c *Catalog) ClassifyTagByID(ctx context.Context, tagID int64) (int, error) {
	tag, err := c.getTagByID(ctx, tagID)
	if err != nil {
		return 0, err
	}
	return c.classifyTag(ctx, tag)
}

func (c *Catalog) EnsureCrawlerTagForVideoIDPrefix(ctx context.Context, prefix, label string) (int, error) {
	hasVideos, err := c.videoIDPrefixExists(ctx, prefix)
	if err != nil || !hasVideos {
		return 0, err
	}
	tag, err := c.EnsureCrawlerTag(ctx, label)
	if err != nil {
		return 0, err
	}
	return c.addTagForVideoIDPrefix(ctx, prefix, tag)
}

func (c *Catalog) videoIDPrefixExists(ctx context.Context, prefix string) (bool, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return false, errors.New("video id prefix is required")
	}
	cond, args := crawlerPrefixMatchSQL("videos.id", prefix, "")
	var n int
	err := c.db.QueryRowContext(ctx, `
SELECT 1
  FROM videos
 WHERE `+cond+`
 LIMIT 1`, args...).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (c *Catalog) addTagForVideoIDPrefix(ctx context.Context, prefix string, tag Tag) (int, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return 0, errors.New("video id prefix is required")
	}
	cond, args := crawlerPrefixMatchSQL("v.id", prefix, "")
	args = append(args, tag.ID)
	rows, err := c.db.QueryContext(ctx, `
SELECT v.id
  FROM videos v
 WHERE `+cond+`
   AND NOT EXISTS (
	 SELECT 1
	   FROM video_tags vt
	  WHERE vt.video_id = v.id
	    AND vt.tag_id = ?
   )
 ORDER BY v.id ASC`, args...)
	if err != nil {
		return 0, err
	}
	var videoIDs []string
	for rows.Next() {
		var videoID string
		if err := rows.Scan(&videoID); err != nil {
			rows.Close()
			return 0, err
		}
		videoIDs = append(videoIDs, videoID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	const chunkSize = 500
	now := time.Now().UnixMilli()
	evidence := "爬虫:" + tag.Label
	for start := 0; start < len(videoIDs); start += chunkSize {
		chunk := videoIDs[start:min(start+chunkSize, len(videoIDs))]
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		insStmt, err := tx.PrepareContext(ctx, `
INSERT INTO video_tags (video_id, tag_id, source, evidence, created_at)
VALUES (?, ?, 'crawler', ?, ?)
ON CONFLICT(video_id, tag_id) DO UPDATE SET
  source = CASE WHEN video_tags.source = 'manual' THEN video_tags.source ELSE 'crawler' END,
  evidence = CASE WHEN video_tags.source = 'manual' THEN video_tags.evidence ELSE excluded.evidence END`)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		for _, videoID := range chunk {
			if _, err := insStmt.ExecContext(ctx, videoID, tag.ID, evidence, now); err != nil {
				insStmt.Close()
				tx.Rollback()
				return 0, err
			}
		}
		insStmt.Close()
		if err := syncVideoTagsJSONBatchTx(ctx, tx, chunk, nil); err != nil {
			tx.Rollback()
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		c.catalogVersion.Add(1)
	}
	return len(videoIDs), nil
}

func (c *Catalog) DeleteTag(ctx context.Context, tagID int64) (int, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	_, err = c.getTagByIDTx(ctx, tx, tagID)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT video_id FROM video_tags WHERE tag_id = ?`, tagID)
	if err != nil {
		return 0, err
	}
	var videoIDs []string
	for rows.Next() {
		var videoID string
		if err := rows.Scan(&videoID); err != nil {
			rows.Close()
			return 0, err
		}
		videoIDs = append(videoIDs, videoID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM video_tags WHERE tag_id = ?`, tagID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID); err != nil {
		return 0, err
	}

	affectedVideoIDs := uniqueExactStrings(videoIDs)
	if err := syncVideoTagsJSONBatchTx(ctx, tx, affectedVideoIDs, nil); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	c.catalogVersion.Add(1)
	if err := c.bumpTagRulesVersion(ctx); err != nil {
		return 0, err
	}
	return len(affectedVideoIDs), nil
}

func (c *Catalog) ListTags(ctx context.Context) ([]Tag, error) {
	// Fast exact inclusion-exclusion path:
	// Partition videos into Normal (visible, canonical, self-only rep) vs
	// Exceptional S (non-public videos + endpoints of any non-self dedup rep).
	// For all videos in Normal, every (tag_id, video_id) row in video_tags maps
	// 1-to-1 to a distinct visible canonical video disjoint from S. Thus:
	//   exact(tag) = total_video_tags(tag) - video_tags_in_S(tag) + distinct_canonical_reps_from_S(tag).
	// Only tiny partial indexes idx_videos_non_public & idx_video_dedup_non_self
	// are consulted for S; fall back to the general 4-table query only if S is huge.
	const maxExceptionalVideos = 2000

	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	exceptional := make(map[string]struct{})
	loadIDs := func(query string) (bool, error) {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return false, err
			}
			exceptional[id] = struct{}{}
			if len(exceptional) > maxExceptionalVideos {
				return true, nil
			}
		}
		return false, rows.Err()
	}

	tooLarge, err := loadIDs(`SELECT id FROM videos WHERE is_canonical != 1 OR COALESCE(hidden, 0) != 0 LIMIT 2001`)
	if err != nil {
		return nil, err
	}
	if !tooLarge {
		rows, err := tx.QueryContext(ctx, `SELECT video_id, representative_id FROM video_dedup_representatives WHERE representative_id != video_id LIMIT 2001`)
		if err != nil {
			return nil, err
		}
		rowCount := 0
		for rows.Next() {
			var vid, rep string
			if err := rows.Scan(&vid, &rep); err != nil {
				rows.Close()
				return nil, err
			}
			rowCount++
			exceptional[vid] = struct{}{}
			exceptional[rep] = struct{}{}
			if rowCount > maxExceptionalVideos || len(exceptional) > maxExceptionalVideos {
				tooLarge = true
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if tooLarge {
		return listTagsFullJoinTx(ctx, tx)
	}

	// 1) Load tag definitions + crawler_owned via tiny idx_video_tags_crawler.
	tagRows, err := tx.QueryContext(ctx, `
SELECT t.id,
       t.label,
       COALESCE(t.match_rules, '{}'),
       t.source,
       CASE
         WHEN COALESCE(t.origin, '') = 'crawler'
           OR EXISTS (
             SELECT 1
               FROM video_tags vt_origin
              WHERE vt_origin.tag_id = t.id
                AND lower(trim(COALESCE(vt_origin.source, ''))) = 'crawler'
           )
         THEN 1 ELSE 0
       END AS crawler_owned
  FROM tags t
 ORDER BY CASE WHEN t.source = 'user' THEN 0 ELSE 1 END,
          t.label COLLATE NOCASE ASC`)
	if err != nil {
		return nil, err
	}
	out := make([]Tag, 0, 64)
	indexByID := make(map[int64]int, 64)
	for tagRows.Next() {
		var tag Tag
		var rulesJSON string
		var crawlerOwned int
		if err := tagRows.Scan(&tag.ID, &tag.Label, &rulesJSON, &tag.Source, &crawlerOwned); err != nil {
			tagRows.Close()
			return nil, err
		}
		if rulesJSON != "" && rulesJSON != "{}" {
			_ = json.Unmarshal([]byte(rulesJSON), &tag.MatchRules)
		}
		tag.MatchRules = effectiveRule(tag.Label, tag.MatchRules)
		tag.CrawlerOwned = crawlerOwned != 0
		indexByID[tag.ID] = len(out)
		out = append(out, tag)
	}
	if err := tagRows.Err(); err != nil {
		tagRows.Close()
		return nil, err
	}
	_ = tagRows.Close()
	if len(out) == 0 {
		return out, nil
	}

	// 2) Fast covering-index COUNT(*) per tag across idx_video_tags_tag_video.
	countRows, err := tx.QueryContext(ctx, `SELECT tag_id, COUNT(*) FROM video_tags GROUP BY tag_id`)
	if err != nil {
		return nil, err
	}
	for countRows.Next() {
		var tagID int64
		var cnt int
		if err := countRows.Scan(&tagID, &cnt); err != nil {
			countRows.Close()
			return nil, err
		}
		if idx, ok := indexByID[tagID]; ok {
			out[idx].Count = cnt
		}
	}
	if err := countRows.Err(); err != nil {
		countRows.Close()
		return nil, err
	}
	_ = countRows.Close()

	// 3) Adjust exact counts for the tiny exceptional set S (if non-empty).
	if len(exceptional) > 0 {
		excList := make([]string, 0, len(exceptional))
		for id := range exceptional {
			excList = append(excList, id)
		}
		const chunkSize = 500
		for start := 0; start < len(excList); start += chunkSize {
			chunk := excList[start:min(start+chunkSize, len(excList))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			subRows, err := tx.QueryContext(ctx,
				`SELECT tag_id, COUNT(*) FROM video_tags WHERE video_id IN (`+placeholders(len(chunk))+`) GROUP BY tag_id`,
				args...)
			if err != nil {
				return nil, err
			}
			for subRows.Next() {
				var tagID int64
				var cnt int
				if err := subRows.Scan(&tagID, &cnt); err != nil {
					subRows.Close()
					return nil, err
				}
				if idx, ok := indexByID[tagID]; ok {
					out[idx].Count -= cnt
				}
			}
			if err := subRows.Err(); err != nil {
				subRows.Close()
				return nil, err
			}
			_ = subRows.Close()
		}

		// Compute exact distinct canonical representative IDs contributed by S.
		seenRepByTag := make(map[int64]map[string]struct{})
		for start := 0; start < len(excList); start += chunkSize {
			chunk := excList[start:min(start+chunkSize, len(excList))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			addRows, err := tx.QueryContext(ctx, `
SELECT vt.tag_id, videos.id
  FROM video_tags vt
  JOIN videos tagged ON tagged.id = vt.video_id AND COALESCE(tagged.hidden, 0) = 0
  JOIN video_dedup_representatives representative ON representative.video_id = tagged.id
  JOIN videos ON videos.id = representative.representative_id
   AND COALESCE(videos.hidden, 0) = 0
   AND `+uniqueVideoWhereSQL+`
 WHERE vt.video_id IN (`+placeholders(len(chunk))+`)`, args...)
			if err != nil {
				return nil, err
			}
			for addRows.Next() {
				var tagID int64
				var repID string
				if err := addRows.Scan(&tagID, &repID); err != nil {
					addRows.Close()
					return nil, err
				}
				set := seenRepByTag[tagID]
				if set == nil {
					set = make(map[string]struct{})
					seenRepByTag[tagID] = set
				}
				set[repID] = struct{}{}
			}
			if err := addRows.Err(); err != nil {
				addRows.Close()
				return nil, err
			}
			_ = addRows.Close()
		}
		for tagID, reps := range seenRepByTag {
			if idx, ok := indexByID[tagID]; ok {
				out[idx].Count += len(reps)
			}
		}
		for i := range out {
			if out[i].Count < 0 {
				out[i].Count = 0
			}
		}
	}
	return out, nil
}

func listTagsFullJoinTx(ctx context.Context, tx *sql.Tx) ([]Tag, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT t.id,
       t.label,
       COALESCE(t.match_rules, '{}'),
       t.source,
       COUNT(DISTINCT videos.id) AS cnt,
       CASE
         WHEN COALESCE(t.origin, '') = 'crawler'
           OR EXISTS (
             SELECT 1
               FROM video_tags vt_origin
              WHERE vt_origin.tag_id = t.id
                AND lower(trim(COALESCE(vt_origin.source, ''))) = 'crawler'
           )
         THEN 1 ELSE 0
       END AS crawler_owned
FROM tags t
LEFT JOIN video_tags vt ON vt.tag_id = t.id
LEFT JOIN videos tagged ON tagged.id = vt.video_id
	AND COALESCE(tagged.hidden, 0) = 0
LEFT JOIN video_dedup_representatives representative
	ON representative.video_id = tagged.id
LEFT JOIN videos ON videos.id = representative.representative_id
	AND COALESCE(videos.hidden, 0) = 0
	AND `+uniqueVideoWhereSQL+`
GROUP BY t.id, t.label, t.match_rules, t.source, t.origin
ORDER BY CASE WHEN t.source = 'user' THEN 0 ELSE 1 END,
         t.label COLLATE NOCASE ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Tag, 0)
	for rows.Next() {
		var tag Tag
		var rulesJSON string
		var crawlerOwned int
		if err := rows.Scan(&tag.ID, &tag.Label, &rulesJSON, &tag.Source, &tag.Count, &crawlerOwned); err != nil {
			return nil, err
		}
		if rulesJSON != "" && rulesJSON != "{}" {
			_ = json.Unmarshal([]byte(rulesJSON), &tag.MatchRules)
		}
		tag.MatchRules = effectiveRule(tag.Label, tag.MatchRules)
		tag.CrawlerOwned = crawlerOwned != 0
		out = append(out, tag)
	}
	return out, rows.Err()
}

// ListUserSelectableTags returns the part of the managed tag catalog intended
// for explicit user assignment. Keeping this policy beside lookup validation
// makes the picker and upload write path use the same source of truth.
func (c *Catalog) ListUserSelectableTags(ctx context.Context) ([]Tag, error) {
	tags, err := c.ListTags(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Tag, 0, len(tags))
	for _, tag := range tags {
		if isUserSelectableTag(tag) {
			out = append(out, tag)
		}
	}
	return out, nil
}

func videoMatchesTagLabelSQL(videoAlias string) string {
	return fmt.Sprintf(`%s.id IN (
			SELECT representative.representative_id
			  FROM video_tags vt
			  JOIN tags tag_filter ON tag_filter.id = vt.tag_id
			  JOIN videos tagged ON tagged.id = vt.video_id
			  JOIN video_dedup_representatives representative
			    ON representative.video_id = tagged.id
			 WHERE tag_filter.label = ? COLLATE NOCASE
			   AND COALESCE(tagged.hidden, 0) = 0
		)`, videoAlias)
}
