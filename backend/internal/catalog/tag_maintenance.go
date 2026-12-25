package catalog

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/tagging"
)

// 标签维护按当前规则重算视频，标签定义独立于视频引用数保留。

// retagVideoRow 是重算时读取的最小视频行。
type retagVideoRow struct {
	id               string
	title            string
	author           string
	fileName         string
	dirName          string
	ancestorDirNames []string
	manual           bool
	assignments      []TagAssignment
}

func (c *Catalog) CountVideosForRetag(ctx context.Context) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM videos`).Scan(&count)
	return count, err
}

// RetagVideosBatch recalculates engine-managed assignments for one page of
// videos using the existing tag matcher without creating new tag definitions.
// 返回 (本批处理数, 最后一个 id, 是否已到结尾)。
func (c *Catalog) RetagVideosBatch(ctx context.Context, matcher *tagging.Matcher, afterID string, limit int) (int, string, bool, error) {
	if limit <= 0 {
		limit = 500
	}
	query := `
SELECT id, title, COALESCE(author, ''), COALESCE(file_name, ''), COALESCE(dir_name, ''), COALESCE(ancestor_dir_names, ''), COALESCE(tags_manual, 0)
  FROM videos
 WHERE id > ? ORDER BY id ASC LIMIT ?`

	rows, err := c.db.QueryContext(ctx, query, afterID, limit)
	if err != nil {
		return 0, afterID, false, err
	}
	var batch []retagVideoRow
	for rows.Next() {
		var row retagVideoRow
		var dirNamesJSON string
		var manual int
		if err := rows.Scan(&row.id, &row.title, &row.author, &row.fileName, &row.dirName, &dirNamesJSON, &manual); err != nil {
			rows.Close()
			return 0, afterID, false, err
		}
		if dirNamesJSON != "" && dirNamesJSON != "[]" {
			_ = json.Unmarshal([]byte(dirNamesJSON), &row.ancestorDirNames)
		}
		row.manual = manual == 1
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, afterID, false, err
	}
	if err := rows.Close(); err != nil {
		return 0, afterID, false, err
	}
	if len(batch) == 0 {
		return 0, afterID, true, nil
	}

	unlockedIDs := make([]string, 0, len(batch))
	for i := range batch {
		if batch[i].manual {
			continue
		}
		batch[i].assignments = matchTagAssignmentsWithMatcher(matcher, batch[i].title, batch[i].fileName, batch[i].author, batch[i].dirName, batch[i].ancestorDirNames...)
		unlockedIDs = append(unlockedIDs, batch[i].id)
	}
	if len(unlockedIDs) == 0 {
		lastID := batch[len(batch)-1].id
		return len(batch), lastID, len(batch) < limit, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, afterID, false, err
	}
	defer tx.Rollback()

	// Preload all tag definitions once per batch tx instead of per-assignment queries.
	tagByLower := make(map[string]Tag, 64)
	tRows, err := tx.QueryContext(ctx, `SELECT id, label FROM tags`)
	if err != nil {
		return 0, afterID, false, err
	}
	for tRows.Next() {
		var t Tag
		if err := tRows.Scan(&t.ID, &t.Label); err != nil {
			tRows.Close()
			return 0, afterID, false, err
		}
		tagByLower[strings.ToLower(t.Label)] = t
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return 0, afterID, false, err
	}
	_ = tRows.Close()

	// Re-check tags_manual and preload existing video_tags for all unlocked rows in batch.
	manualNow := make(map[string]struct{})
	currentByVideo := make(map[string]map[string]videoTagAssignmentRow, len(unlockedIDs))
	const chunkSize = 500
	for start := 0; start < len(unlockedIDs); start += chunkSize {
		chunk := unlockedIDs[start:min(start+chunkSize, len(unlockedIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := placeholders(len(chunk))
		mRows, err := tx.QueryContext(ctx, `SELECT id FROM videos WHERE id IN (`+ph+`) AND COALESCE(tags_manual, 0) = 1`, args...)
		if err != nil {
			return 0, afterID, false, err
		}
		for mRows.Next() {
			var vid string
			if err := mRows.Scan(&vid); err != nil {
				mRows.Close()
				return 0, afterID, false, err
			}
			manualNow[vid] = struct{}{}
		}
		if err := mRows.Err(); err != nil {
			mRows.Close()
			return 0, afterID, false, err
		}
		_ = mRows.Close()

		vtRows, err := tx.QueryContext(ctx, `
SELECT vt.video_id, t.id, t.label, COALESCE(vt.source, ''), COALESCE(vt.evidence, '')
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
 WHERE vt.video_id IN (`+ph+`)`, args...)
		if err != nil {
			return 0, afterID, false, err
		}
		for vtRows.Next() {
			var vid string
			var row videoTagAssignmentRow
			if err := vtRows.Scan(&vid, &row.tagID, &row.label, &row.source, &row.evidence); err != nil {
				vtRows.Close()
				return 0, afterID, false, err
			}
			m := currentByVideo[vid]
			if m == nil {
				m = make(map[string]videoTagAssignmentRow, 4)
				currentByVideo[vid] = m
			}
			m[strings.ToLower(row.label)] = row
		}
		if err := vtRows.Err(); err != nil {
			vtRows.Close()
			return 0, afterID, false, err
		}
		_ = vtRows.Close()
	}

	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM video_tags WHERE video_id = ? AND tag_id = ? AND source IN ('auto', 'legacy')`)
	if err != nil {
		return 0, afterID, false, err
	}
	defer delStmt.Close()
	updStmt, err := tx.PrepareContext(ctx, `UPDATE video_tags SET source = ?, evidence = ? WHERE video_id = ? AND tag_id = ?`)
	if err != nil {
		return 0, afterID, false, err
	}
	defer updStmt.Close()
	insStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, afterID, false, err
	}
	defer insStmt.Close()

	now := time.Now().UnixMilli()
	var changedIDs []string
	for _, row := range batch {
		if row.manual {
			continue
		}
		if _, locked := manualNow[row.id]; locked {
			continue
		}
		current := currentByVideo[row.id]
		desired := make(map[string]desiredVideoTagAssignment, len(row.assignments))
		for _, a := range row.assignments {
			label := cleanTagLabel(a.Label)
			if label == "" {
				continue
			}
			tag, ok := tagByLower[strings.ToLower(label)]
			if !ok {
				continue
			}
			source := normalizeVideoTagSource(a.Source)
			desired[strings.ToLower(tag.Label)] = desiredVideoTagAssignment{
				tagID:    tag.ID,
				label:    tag.Label,
				source:   source,
				evidence: a.Evidence,
			}
		}

		changed := false
		for key, existing := range current {
			if _, ok := desired[key]; ok {
				continue
			}
			if existing.source != "auto" && existing.source != "legacy" {
				continue
			}
			if _, err := delStmt.ExecContext(ctx, row.id, existing.tagID); err != nil {
				return 0, afterID, false, err
			}
			changed = true
		}
		for key, desiredRow := range desired {
			if existing, ok := current[key]; ok {
				if !shouldReplaceVideoTagAssignment(existing.source, desiredRow.source) {
					continue
				}
				evidence := desiredRow.evidence
				if evidence == "" {
					evidence = existing.evidence
				}
				if normalizeVideoTagSource(existing.source) == desiredRow.source && existing.evidence == evidence {
					continue
				}
				if _, err := updStmt.ExecContext(ctx, desiredRow.source, evidence, row.id, desiredRow.tagID); err != nil {
					return 0, afterID, false, err
				}
				changed = true
				continue
			}
			if _, err := insStmt.ExecContext(ctx, row.id, desiredRow.tagID, desiredRow.source, desiredRow.evidence, now); err != nil {
				return 0, afterID, false, err
			}
			changed = true
		}
		if changed {
			changedIDs = append(changedIDs, row.id)
		}
	}

	if len(changedIDs) > 0 {
		manualFalse := false
		if err := syncVideoTagsJSONBatchTx(ctx, tx, changedIDs, &manualFalse); err != nil {
			return 0, afterID, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, afterID, false, err
	}
	if len(changedIDs) > 0 {
		c.catalogVersion.Add(1)
	}
	lastID := batch[len(batch)-1].id
	return len(batch), lastID, len(batch) < limit, nil
}

// ReconcileVideoTags refreshes assignments from current rules.
func (c *Catalog) ReconcileVideoTags(ctx context.Context) error {
	c.tagMaintenanceMu.Lock()
	defer c.tagMaintenanceMu.Unlock()
	if err := c.removeAutomaticTaggingArtifacts(ctx); err != nil {
		return err
	}
	matcher, err := c.Matcher(ctx)
	if err != nil {
		return err
	}
	lastID := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, nextID, done, err := c.RetagVideosBatch(ctx, matcher, lastID, 500)
		if err != nil {
			return err
		}
		lastID = nextID
		if done {
			return nil
		}
	}
}
