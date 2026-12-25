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

const tagSelectCols = `id, label, COALESCE(match_rules, '{}'), source, 0`

func (c *Catalog) getTagByLabel(ctx context.Context, label string) (Tag, error) {
	row := c.db.QueryRowContext(ctx,
		`SELECT `+tagSelectCols+` FROM tags WHERE label = ? COLLATE NOCASE`,
		label)
	return scanTag(row)
}

func (c *Catalog) getTagByID(ctx context.Context, id int64) (Tag, error) {
	row := c.db.QueryRowContext(ctx,
		`SELECT `+tagSelectCols+` FROM tags WHERE id = ?`,
		id)
	return scanTag(row)
}

// classifyTag 用单个标签的规则对全库做“只增”分类（新建标签或显式补分类时调用）。
func (c *Catalog) classifyTag(ctx context.Context, tag Tag) (int, error) {
	matcher := tagging.NewMatcher([]tagging.TagRule{
		{Label: tag.Label, Rule: effectiveRule(tag.Label, tag.MatchRules)},
	})
	rows, err := c.db.QueryContext(ctx, `
SELECT id, title, COALESCE(author, ''), COALESCE(file_name, ''), COALESCE(dir_name, ''), COALESCE(ancestor_dir_names, '')
  FROM videos
 WHERE COALESCE(tags_manual, 0) = 0`)
	if err != nil {
		return 0, err
	}

	type hit struct {
		videoID  string
		evidence string
	}
	var hits []hit
	for rows.Next() {
		var videoID, title, author, fileName, dirName, dirNamesJSON string
		if err := rows.Scan(&videoID, &title, &author, &fileName, &dirName, &dirNamesJSON); err != nil {
			rows.Close()
			return 0, err
		}
		var ancestorDirNames []string
		if dirNamesJSON != "" && dirNamesJSON != "[]" {
			_ = json.Unmarshal([]byte(dirNamesJSON), &ancestorDirNames)
		}
		matches := matcher.Match(matchFields(title, fileName, author, dirName, ancestorDirNames...)...)
		if len(matches) == 0 {
			continue
		}
		hits = append(hits, hit{videoID: videoID, evidence: matches[0].Evidence()})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(hits) == 0 {
		return 0, nil
	}

	changedCount := 0
	const chunkSize = 500
	now := time.Now().UnixMilli()
	for start := 0; start < len(hits); start += chunkSize {
		chunk := hits[start:min(start+chunkSize, len(hits))]
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		// Re-check video existence, tags_manual, and existing assignment inside
		// the write tx in two batched IN queries so deleted or manually-locked
		// videos never gain orphaned or overwritten assignments.
		ids := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, h := range chunk {
			ids[i] = h.videoID
			args[i] = h.videoID
		}
		liveUnlocked := make(map[string]struct{}, len(chunk))
		mRows, err := tx.QueryContext(ctx, `SELECT id FROM videos WHERE id IN (`+placeholders(len(chunk))+`) AND COALESCE(tags_manual, 0) = 0`, args...)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		for mRows.Next() {
			var id string
			if err := mRows.Scan(&id); err != nil {
				mRows.Close()
				tx.Rollback()
				return 0, err
			}
			liveUnlocked[id] = struct{}{}
		}
		if err := mRows.Err(); err != nil {
			mRows.Close()
			tx.Rollback()
			return 0, err
		}
		_ = mRows.Close()

		type existingAssign struct{ source, evidence string }
		existingMap := make(map[string]existingAssign, len(chunk))
		eArgs := make([]any, 0, len(chunk)+1)
		eArgs = append(eArgs, tag.ID)
		eArgs = append(eArgs, args...)
		eRows, err := tx.QueryContext(ctx, `SELECT video_id, COALESCE(source, ''), COALESCE(evidence, '') FROM video_tags WHERE tag_id = ? AND video_id IN (`+placeholders(len(chunk))+`)`, eArgs...)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		for eRows.Next() {
			var vid, src, ev string
			if err := eRows.Scan(&vid, &src, &ev); err != nil {
				eRows.Close()
				tx.Rollback()
				return 0, err
			}
			existingMap[vid] = existingAssign{source: src, evidence: ev}
		}
		if err := eRows.Err(); err != nil {
			eRows.Close()
			tx.Rollback()
			return 0, err
		}
		_ = eRows.Close()

		insStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, 'auto', ?, ?)`)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		updStmt, err := tx.PrepareContext(ctx, `UPDATE video_tags SET source = 'auto', evidence = ? WHERE video_id = ? AND tag_id = ?`)
		if err != nil {
			insStmt.Close()
			tx.Rollback()
			return 0, err
		}

		chunkChanged := 0
		var addedVideoIDs []string
		for _, h := range chunk {
			if _, ok := liveUnlocked[h.videoID]; !ok {
				continue
			}
			existing, exists := existingMap[h.videoID]
			if !exists {
				res, err := insStmt.ExecContext(ctx, h.videoID, tag.ID, h.evidence, now)
				if err != nil {
					insStmt.Close()
					updStmt.Close()
					tx.Rollback()
					return 0, err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					changedCount++
					chunkChanged++
					addedVideoIDs = append(addedVideoIDs, h.videoID)
				}
				continue
			}
			if !shouldReplaceVideoTagAssignment(existing.source, "auto") {
				continue
			}
			evidence := h.evidence
			if evidence == "" {
				evidence = existing.evidence
			}
			if normalizeVideoTagSource(existing.source) == "auto" && existing.evidence == evidence {
				continue
			}
			if _, err := updStmt.ExecContext(ctx, evidence, h.videoID, tag.ID); err != nil {
				insStmt.Close()
				updStmt.Close()
				tx.Rollback()
				return 0, err
			}
			changedCount++
			chunkChanged++
		}
		insStmt.Close()
		updStmt.Close()

		if len(addedVideoIDs) > 0 {
			manualFalse := false
			if err := syncVideoTagsJSONBatchTx(ctx, tx, addedVideoIDs, &manualFalse); err != nil {
				tx.Rollback()
				return 0, err
			}
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		if chunkChanged > 0 {
			c.catalogVersion.Add(1)
		}
	}
	return changedCount, nil
}

type tagAssignmentMutationAction uint8

const (
	tagAssignmentInsert tagAssignmentMutationAction = iota + 1
	tagAssignmentUpdate
	tagAssignmentDelete
)

type tagAssignmentMutation struct {
	videoID           string
	tagID             int64
	action            tagAssignmentMutationAction
	evidence          string
	membershipChanged bool
}

// reconcileTagAssignments evaluates one edited tag against all unlocked videos
// and changes only that tag's engine-owned assignment. Other tag definitions and
// assignments are deliberately outside this operation.
func (c *Catalog) reconcileTagAssignments(ctx context.Context, tag Tag) (int, error) {
	matcher := tagging.NewMatcher([]tagging.TagRule{
		{Label: tag.Label, Rule: effectiveRule(tag.Label, tag.MatchRules)},
	})
	rows, err := c.db.QueryContext(ctx, `
SELECT v.id,
       v.title,
       COALESCE(v.author, ''),
       COALESCE(v.file_name, ''),
       COALESCE(v.dir_name, ''),
       COALESCE(v.ancestor_dir_names, ''),
       CASE WHEN vt.tag_id IS NULL THEN 0 ELSE 1 END,
       COALESCE(vt.source, ''),
       COALESCE(vt.evidence, '')
  FROM videos v
  LEFT JOIN video_tags vt
    ON vt.video_id = v.id
   AND vt.tag_id = ?
 WHERE COALESCE(v.tags_manual, 0) = 0
 ORDER BY v.id ASC`, tag.ID)
	if err != nil {
		return 0, err
	}

	var mutations []tagAssignmentMutation
	for rows.Next() {
		var videoID, title, author, fileName, dirName, dirNamesJSON string
		var assigned int
		var source, evidence string
		if err := rows.Scan(
			&videoID,
			&title,
			&author,
			&fileName,
			&dirName,
			&dirNamesJSON,
			&assigned,
			&source,
			&evidence,
		); err != nil {
			rows.Close()
			return 0, err
		}

		var ancestorDirNames []string
		if dirNamesJSON != "" && dirNamesJSON != "[]" {
			_ = json.Unmarshal([]byte(dirNamesJSON), &ancestorDirNames)
		}
		matches := matcher.Match(matchFields(title, fileName, author, dirName, ancestorDirNames...)...)
		if len(matches) == 0 {
			normalizedSource := strings.ToLower(strings.TrimSpace(source))
			if assigned == 1 && (normalizedSource == "auto" || normalizedSource == "legacy") {
				mutations = append(mutations, tagAssignmentMutation{
					videoID:           videoID,
					tagID:             tag.ID,
					action:            tagAssignmentDelete,
					membershipChanged: true,
				})
			}
			continue
		}

		nextEvidence := matches[0].Evidence()
		if assigned == 0 {
			mutations = append(mutations, tagAssignmentMutation{
				videoID:           videoID,
				tagID:             tag.ID,
				action:            tagAssignmentInsert,
				evidence:          nextEvidence,
				membershipChanged: true,
			})
			continue
		}
		if !shouldReplaceVideoTagAssignment(source, "auto") {
			continue
		}
		if normalizeVideoTagSource(source) == "auto" && evidence == nextEvidence {
			continue
		}
		mutations = append(mutations, tagAssignmentMutation{
			videoID:  videoID,
			tagID:    tag.ID,
			action:   tagAssignmentUpdate,
			evidence: nextEvidence,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(mutations) == 0 {
		return 0, nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	changedCount, membershipChanged, err := applyTagAssignmentMutationsTx(ctx, tx, mutations)
	if err != nil {
		return 0, err
	}
	if len(membershipChanged) > 0 {
		manualFalse := false
		if err := syncVideoTagsJSONBatchTx(ctx, tx, membershipChanged, &manualFalse); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if changedCount > 0 {
		c.catalogVersion.Add(1)
	}
	return changedCount, nil
}

func applyTagAssignmentMutationsTx(ctx context.Context, tx *sql.Tx, mutations []tagAssignmentMutation) (int, []string, error) {
	changedCount := 0
	createdAt := time.Now().UnixMilli()
	membershipChanged := make([]string, 0, len(mutations))
	membershipSeen := make(map[string]struct{}, len(mutations))
	var insStmt, updStmt, delStmt *sql.Stmt
	defer func() {
		if insStmt != nil {
			_ = insStmt.Close()
		}
		if updStmt != nil {
			_ = updStmt.Close()
		}
		if delStmt != nil {
			_ = delStmt.Close()
		}
	}()
	for _, mutation := range mutations {
		var result sql.Result
		var err error
		switch mutation.action {
		case tagAssignmentInsert:
			if insStmt == nil {
				insStmt, err = tx.PrepareContext(ctx, `
INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at)
VALUES (?, ?, 'auto', ?, ?)`)
				if err != nil {
					return 0, nil, err
				}
			}
			result, err = insStmt.ExecContext(ctx, mutation.videoID, mutation.tagID, mutation.evidence, createdAt)
		case tagAssignmentUpdate:
			if updStmt == nil {
				updStmt, err = tx.PrepareContext(ctx, `
UPDATE video_tags
   SET source = 'auto', evidence = ?
 WHERE video_id = ?
   AND tag_id = ?
   AND lower(trim(COALESCE(source, ''))) IN ('', 'auto', 'legacy')`)
				if err != nil {
					return 0, nil, err
				}
			}
			result, err = updStmt.ExecContext(ctx, mutation.evidence, mutation.videoID, mutation.tagID)
		case tagAssignmentDelete:
			if delStmt == nil {
				delStmt, err = tx.PrepareContext(ctx, `
DELETE FROM video_tags
 WHERE video_id = ?
   AND tag_id = ?
   AND lower(trim(COALESCE(source, ''))) IN ('auto', 'legacy')`)
				if err != nil {
					return 0, nil, err
				}
			}
			result, err = delStmt.ExecContext(ctx, mutation.videoID, mutation.tagID)
		default:
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return 0, nil, err
		}
		if changed == 0 {
			continue
		}
		changedCount++
		if !mutation.membershipChanged {
			continue
		}
		if _, ok := membershipSeen[mutation.videoID]; ok {
			continue
		}
		membershipSeen[mutation.videoID] = struct{}{}
		membershipChanged = append(membershipChanged, mutation.videoID)
	}
	return changedCount, membershipChanged, nil
}

func (c *Catalog) replaceManualVideoTags(ctx context.Context, videoID string, labels []string, createMissing bool) error {
	labels = uniqueStrings(cleanLabels(labels))
	if createMissing {
		for _, label := range labels {
			if _, err := c.ensureTag(ctx, label, "user"); err != nil {
				return err
			}
		}
	} else {
		if err := c.validateTagsExist(ctx, labels); err != nil {
			return err
		}
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM video_tags WHERE video_id = ?`, videoID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	for _, label := range labels {
		tag, err := c.getTagByLabelTx(ctx, tx, label)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, 'manual', '', ?)`,
			videoID, tag.ID, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE videos SET tags_manual = 1 WHERE id = ?`, videoID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.catalogVersion.Add(1)
	return c.syncVideoTagsJSON(ctx, videoID, true)
}

// ReplaceAutoVideoTags 用给定分配覆盖视频的引擎标签（source IN auto/legacy），
// 其它来源的行保留。人工锁定视频直接跳过。返回是否发生了变更。
func (c *Catalog) ReplaceAutoVideoTags(ctx context.Context, videoID string, assignments []TagAssignment) (bool, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	changed, err := replaceAutoVideoTagsTx(ctx, tx, videoID, assignments)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if err := syncVideoTagsJSONTx(ctx, tx, videoID, false); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	c.catalogVersion.Add(1)
	return true, nil
}

type videoTagAssignmentRow struct {
	tagID    int64
	label    string
	source   string
	evidence string
}

type desiredVideoTagAssignment struct {
	tagID    int64
	label    string
	source   string
	evidence string
}

// replaceAutoVideoTagsTx 是 ReplaceAutoVideoTags 的事务内实现，供批量重算复用。
// 返回是否有实际变更（用于跳过无谓的 JSON 同步）。
func replaceAutoVideoTagsTx(ctx context.Context, tx *sql.Tx, videoID string, assignments []TagAssignment) (bool, error) {
	// The manual lock may have changed while this transaction waited to write.
	if hasManualTagsTx(ctx, tx, videoID) {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT t.id, t.label, COALESCE(vt.source, ''), COALESCE(vt.evidence, '')
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
 WHERE vt.video_id = ?`, videoID)
	if err != nil {
		return false, err
	}
	current := map[string]videoTagAssignmentRow{}
	for rows.Next() {
		var row videoTagAssignmentRow
		if err := rows.Scan(&row.tagID, &row.label, &row.source, &row.evidence); err != nil {
			rows.Close()
			return false, err
		}
		current[strings.ToLower(row.label)] = row
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	desired := map[string]desiredVideoTagAssignment{}
	for _, a := range assignments {
		label := cleanTagLabel(a.Label)
		if label == "" {
			continue
		}
		tag, err := getTagByLabelTxRaw(ctx, tx, label)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return false, err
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
	now := time.Now().UnixMilli()
	for key, existing := range current {
		if _, ok := desired[key]; ok {
			continue
		}
		if existing.source != "auto" && existing.source != "legacy" {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM video_tags WHERE video_id = ? AND tag_id = ? AND source IN ('auto', 'legacy')`,
			videoID, existing.tagID); err != nil {
			return false, err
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
			if _, err := tx.ExecContext(ctx,
				`UPDATE video_tags SET source = ?, evidence = ? WHERE video_id = ? AND tag_id = ?`,
				desiredRow.source, evidence, videoID, desiredRow.tagID); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, ?, ?, ?)`,
			videoID, desiredRow.tagID, desiredRow.source, desiredRow.evidence, now); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// AddVideoTagAssignments 给视频追加已有标签，并保留来源和命中证据。
// 只挂已存在的标签；人工锁定视频跳过。返回实际新增或来源/证据更新数。
func (c *Catalog) AddVideoTagAssignments(ctx context.Context, videoID string, assignments []TagAssignment) (int, error) {
	if len(assignments) == 0 {
		return 0, nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if hasManualTagsTx(ctx, tx, videoID) {
		return 0, nil
	}
	changedCount := 0
	labelAdded := false
	now := time.Now().UnixMilli()
	for _, a := range assignments {
		label := cleanTagLabel(a.Label)
		if label == "" {
			continue
		}
		tag, err := getTagByLabelTxRaw(ctx, tx, label)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return 0, err
		}
		source := normalizeVideoTagSource(a.Source)
		var existingSource, existingEvidence string
		err = tx.QueryRowContext(ctx,
			`SELECT COALESCE(source, ''), COALESCE(evidence, '') FROM video_tags WHERE video_id = ? AND tag_id = ?`,
			videoID, tag.ID).Scan(&existingSource, &existingEvidence)
		if errors.Is(err, sql.ErrNoRows) {
			res, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, ?, ?, ?)`,
				videoID, tag.ID, source, a.Evidence, now)
			if err != nil {
				return 0, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changedCount++
				labelAdded = true
			}
			continue
		}
		if err != nil {
			return 0, err
		}
		if !shouldReplaceVideoTagAssignment(existingSource, source) {
			continue
		}
		evidence := a.Evidence
		if evidence == "" {
			evidence = existingEvidence
		}
		if normalizeVideoTagSource(existingSource) == source && existingEvidence == evidence {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE video_tags SET source = ?, evidence = ? WHERE video_id = ? AND tag_id = ?`,
			source, evidence, videoID, tag.ID); err != nil {
			return 0, err
		}
		changedCount++
	}
	if labelAdded {
		if err := syncVideoTagsJSONTx(ctx, tx, videoID, false); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if changedCount > 0 {
		c.catalogVersion.Add(1)
	}
	return changedCount, nil
}

func (c *Catalog) upsertVideoTagAssignment(ctx context.Context, videoID string, tagID int64, source, evidence string) (bool, bool, error) {
	source = normalizeVideoTagSource(source)
	var existingSource, existingEvidence string
	err := c.db.QueryRowContext(ctx,
		`SELECT COALESCE(source, ''), COALESCE(evidence, '') FROM video_tags WHERE video_id = ? AND tag_id = ?`,
		videoID, tagID).Scan(&existingSource, &existingEvidence)
	if errors.Is(err, sql.ErrNoRows) {
		res, err := c.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, ?, ?, ?)`,
			videoID, tagID, source, evidence, time.Now().UnixMilli())
		if err != nil {
			return false, false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return true, true, nil
		}
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !shouldReplaceVideoTagAssignment(existingSource, source) {
		return false, false, nil
	}
	if evidence == "" {
		evidence = existingEvidence
	}
	if normalizeVideoTagSource(existingSource) == source && existingEvidence == evidence {
		return false, false, nil
	}
	_, err = c.db.ExecContext(ctx,
		`UPDATE video_tags SET source = ?, evidence = ? WHERE video_id = ? AND tag_id = ?`,
		source, evidence, videoID, tagID)
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}

func normalizeVideoTagSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "manual":
		return "manual"
	case "crawler":
		return "crawler"
	case "telegram":
		return "telegram"
	case "legacy":
		return "legacy"
	case "auto", "":
		return "auto"
	default:
		return "auto"
	}
}

func shouldReplaceVideoTagAssignment(existingSource, incomingSource string) bool {
	existingSource = normalizeVideoTagSource(existingSource)
	incomingSource = normalizeVideoTagSource(incomingSource)
	if existingSource == incomingSource {
		return true
	}
	return videoTagAssignmentPriority(incomingSource) > videoTagAssignmentPriority(existingSource)
}

func videoTagAssignmentPriority(source string) int {
	switch normalizeVideoTagSource(source) {
	case "manual":
		return 100
	case "crawler", "telegram":
		return 90
	case "auto":
		return 60
	case "legacy":
		return 40
	default:
		return 0
	}
}

// ListVideoTagMetadata returns assignment source/evidence for the requested
// videos in one query. Keys are video ID, then canonical tag label.
func (c *Catalog) ListVideoTagMetadata(ctx context.Context, videoIDs []string) (map[string]map[string]VideoTagMetadata, error) {
	out := make(map[string]map[string]VideoTagMetadata)
	seen := make(map[string]bool, len(videoIDs))
	args := make([]any, 0, len(videoIDs))
	for _, videoID := range videoIDs {
		videoID = strings.TrimSpace(videoID)
		if videoID == "" || seen[videoID] {
			continue
		}
		seen[videoID] = true
		args = append(args, videoID)
	}
	if len(args) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := c.db.QueryContext(ctx, `
SELECT vt.video_id, t.label, COALESCE(vt.source, ''), COALESCE(vt.evidence, '')
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
 WHERE vt.video_id IN (`+placeholders+`)
 ORDER BY vt.video_id, t.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var videoID, label string
		var metadata VideoTagMetadata
		if err := rows.Scan(&videoID, &label, &metadata.Source, &metadata.Evidence); err != nil {
			return nil, err
		}
		if out[videoID] == nil {
			out[videoID] = make(map[string]VideoTagMetadata)
		}
		out[videoID][label] = metadata
	}
	return out, rows.Err()
}

// DriveTagSnapshot captures one drive's tag-lock state, known tag labels, and
// current video_tags assignments at a single catalog version so scan
// reconciliation can skip no-op ReplaceAutoVideoTags write transactions.
type DriveTagSnapshot struct {
	version        uint64
	manualVideoIDs map[string]struct{}
	validTagLabels map[string]struct{}
	byVideo        map[string]map[string]VideoTagMetadata
}

// LoadDriveTagSnapshot loads the tag assignment state for one drive. Returns
// (nil, nil) if concurrent mutations occurred while building the snapshot.
func (c *Catalog) LoadDriveTagSnapshot(ctx context.Context, driveID string) (*DriveTagSnapshot, error) {
	ver := c.CatalogVersion()
	snap := &DriveTagSnapshot{
		version:        ver,
		manualVideoIDs: make(map[string]struct{}),
		validTagLabels: make(map[string]struct{}),
		byVideo:        make(map[string]map[string]VideoTagMetadata),
	}

	mRows, err := c.db.QueryContext(ctx,
		`SELECT id FROM videos WHERE drive_id = ? AND COALESCE(tags_manual, 0) = 1`, driveID)
	if err != nil {
		return nil, err
	}
	for mRows.Next() {
		var id string
		if err := mRows.Scan(&id); err != nil {
			mRows.Close()
			return nil, err
		}
		snap.manualVideoIDs[id] = struct{}{}
	}
	if err := mRows.Err(); err != nil {
		mRows.Close()
		return nil, err
	}
	_ = mRows.Close()

	tRows, err := c.db.QueryContext(ctx, `SELECT label FROM tags`)
	if err != nil {
		return nil, err
	}
	for tRows.Next() {
		var label string
		if err := tRows.Scan(&label); err != nil {
			tRows.Close()
			return nil, err
		}
		snap.validTagLabels[strings.ToLower(label)] = struct{}{}
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return nil, err
	}
	_ = tRows.Close()

	vRows, err := c.db.QueryContext(ctx, `
SELECT vt.video_id, t.label, COALESCE(vt.source, ''), COALESCE(vt.evidence, '')
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
  JOIN videos v ON v.id = vt.video_id
 WHERE v.drive_id = ?`, driveID)
	if err != nil {
		return nil, err
	}
	for vRows.Next() {
		var videoID, label string
		var meta VideoTagMetadata
		if err := vRows.Scan(&videoID, &label, &meta.Source, &meta.Evidence); err != nil {
			vRows.Close()
			return nil, err
		}
		perVideo := snap.byVideo[videoID]
		if perVideo == nil {
			perVideo = make(map[string]VideoTagMetadata, 4)
			snap.byVideo[videoID] = perVideo
		}
		perVideo[strings.ToLower(label)] = meta
	}
	if err := vRows.Err(); err != nil {
		vRows.Close()
		return nil, err
	}
	_ = vRows.Close()

	if c.CatalogVersion() != ver {
		return nil, nil
	}
	return snap, nil
}

// AdvanceVersion advances the snapshot's tracked version after an expected
// single-step mutation performed by the owning caller.
func (s *DriveTagSnapshot) AdvanceVersion(before, after uint64) {
	if s != nil && s.version == before && after == before+1 {
		s.version = after
	}
}

// AutoTagsUnchanged reports whether ReplaceAutoVideoTags(videoID, assignments)
// is guaranteed to be a no-op given the current catalog version.
func (s *DriveTagSnapshot) AutoTagsUnchanged(currentVersion uint64, videoID string, assignments []TagAssignment) bool {
	if s == nil || currentVersion != s.version {
		return false
	}
	if _, manual := s.manualVideoIDs[videoID]; manual {
		return true
	}
	current := s.byVideo[videoID]
	var desired map[string]TagAssignment
	if len(assignments) > 0 {
		desired = make(map[string]TagAssignment, len(assignments))
		for _, a := range assignments {
			label := cleanTagLabel(a.Label)
			if label == "" {
				continue
			}
			key := strings.ToLower(label)
			if _, exists := s.validTagLabels[key]; !exists {
				continue
			}
			desired[key] = TagAssignment{
				Label:    label,
				Source:   normalizeVideoTagSource(a.Source),
				Evidence: a.Evidence,
			}
		}
	}
	for key, existing := range current {
		if _, ok := desired[key]; ok {
			continue
		}
		if existing.Source == "auto" || existing.Source == "legacy" {
			return false
		}
	}
	for key, d := range desired {
		existing, ok := current[key]
		if !ok {
			return false
		}
		if !shouldReplaceVideoTagAssignment(existing.Source, d.Source) {
			continue
		}
		evidence := d.Evidence
		if evidence == "" {
			evidence = existing.Evidence
		}
		if normalizeVideoTagSource(existing.Source) != d.Source || existing.Evidence != evidence {
			return false
		}
	}
	return true
}

func (c *Catalog) insertVideoTag(ctx context.Context, videoID string, tagID int64, source, evidence string) error {
	_, err := c.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO video_tags (video_id, tag_id, source, evidence, created_at) VALUES (?, ?, ?, ?, ?)`,
		videoID, tagID, source, evidence, time.Now().UnixMilli())
	return err
}

func (c *Catalog) videoIDsForTagID(ctx context.Context, tagID int64) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT video_id FROM video_tags WHERE tag_id = ?`, tagID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var videoIDs []string
	for rows.Next() {
		var videoID string
		if err := rows.Scan(&videoID); err != nil {
			return nil, err
		}
		videoIDs = append(videoIDs, videoID)
	}
	return videoIDs, rows.Err()
}

func (c *Catalog) validateTagsExist(ctx context.Context, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	found := make(map[string]struct{}, len(labels))
	const chunkSize = 500
	for start := 0; start < len(labels); start += chunkSize {
		chunk := labels[start:min(start+chunkSize, len(labels))]
		args := make([]any, len(chunk))
		for i, label := range chunk {
			args[i] = label
		}
		rows, err := c.db.QueryContext(ctx,
			`SELECT label FROM tags WHERE label COLLATE NOCASE IN (`+placeholders(len(chunk))+`)`,
			args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var label string
			if err := rows.Scan(&label); err != nil {
				rows.Close()
				return err
			}
			found[strings.ToLower(label)] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		_ = rows.Close()
	}
	for _, label := range labels {
		if _, ok := found[strings.ToLower(label)]; !ok {
			return fmt.Errorf("%w: %s", ErrUnknownTag, label)
		}
	}
	return nil
}

// syncVideoTagsJSONBatchTx updates videos.tags (and tags_manual) for many
// videos inside an existing transaction using batched IN reads and one
// prepared UPDATE statement. When manualOverride is nil, each video's current
// tags_manual value is preserved.
func syncVideoTagsJSONBatchTx(ctx context.Context, tx *sql.Tx, videoIDs []string, manualOverride *bool) error {
	unique := uniqueExactStrings(videoIDs)
	if len(unique) == 0 {
		return nil
	}
	updStmt, err := tx.PrepareContext(ctx, `UPDATE videos SET tags = ?, tags_manual = ?, updated_at = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer updStmt.Close()

	now := time.Now().UnixMilli()
	const chunkSize = 500
	for start := 0; start < len(unique); start += chunkSize {
		chunk := unique[start:min(start+chunkSize, len(unique))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := placeholders(len(chunk))

		labelsByVideo := make(map[string][]string, len(chunk))
		rows, err := tx.QueryContext(ctx, `
SELECT vt.video_id, t.label
  FROM video_tags vt
  JOIN tags t ON t.id = vt.tag_id
 WHERE vt.video_id IN (`+ph+`)
 ORDER BY vt.video_id, t.id ASC`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var vid, label string
			if err := rows.Scan(&vid, &label); err != nil {
				rows.Close()
				return err
			}
			labelsByVideo[vid] = append(labelsByVideo[vid], label)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		_ = rows.Close()

		var manualByVideo map[string]int
		if manualOverride == nil {
			manualByVideo = make(map[string]int, len(chunk))
			mRows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(tags_manual, 0) FROM videos WHERE id IN (`+ph+`)`, args...)
			if err != nil {
				return err
			}
			for mRows.Next() {
				var vid string
				var m int
				if err := mRows.Scan(&vid, &m); err != nil {
					mRows.Close()
					return err
				}
				manualByVideo[vid] = m
			}
			if err := mRows.Err(); err != nil {
				mRows.Close()
				return err
			}
			_ = mRows.Close()
		}

		for _, vid := range chunk {
			labelsJSON, _ := json.Marshal(labelsByVideo[vid])
			manualValue := 0
			if manualOverride != nil {
				if *manualOverride {
					manualValue = 1
				}
			} else if manualByVideo[vid] == 1 {
				manualValue = 1
			}
			if _, err := updStmt.ExecContext(ctx, string(labelsJSON), manualValue, now, vid); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Catalog) syncVideoTagsJSON(ctx context.Context, videoID string, manual bool) error {
	rows, err := c.db.QueryContext(ctx, `
SELECT t.label
FROM video_tags vt
JOIN tags t ON t.id = vt.tag_id
WHERE vt.video_id = ?
ORDER BY t.id ASC`, videoID)
	if err != nil {
		return err
	}
	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return err
		}
		labels = append(labels, label)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	labelsJSON, _ := json.Marshal(labels)
	manualValue := 0
	if manual {
		manualValue = 1
	}
	_, err = c.db.ExecContext(ctx,
		`UPDATE videos SET tags = ?, tags_manual = ?, updated_at = ? WHERE id = ?`,
		string(labelsJSON), manualValue, time.Now().UnixMilli(), videoID)
	return err
}

func (c *Catalog) hasManualTags(ctx context.Context, videoID string) bool {
	var manual int
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(tags_manual, 0) FROM videos WHERE id = ?`, videoID).Scan(&manual)
	return err == nil && manual == 1
}

func (c *Catalog) videoExists(ctx context.Context, videoID string) bool {
	var exists int
	err := c.db.QueryRowContext(ctx, `SELECT 1 FROM videos WHERE id = ?`, videoID).Scan(&exists)
	return err == nil
}

func (c *Catalog) getTagByLabelTx(ctx context.Context, tx *sql.Tx, label string) (Tag, error) {
	return getTagByLabelTxRaw(ctx, tx, label)
}

func getTagByLabelTxRaw(ctx context.Context, tx *sql.Tx, label string) (Tag, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+tagSelectCols+` FROM tags WHERE label = ? COLLATE NOCASE`,
		label)
	return scanTag(row)
}

func (c *Catalog) getTagByIDTx(ctx context.Context, tx *sql.Tx, id int64) (Tag, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+tagSelectCols+` FROM tags WHERE id = ?`,
		id)
	return scanTag(row)
}

func hasManualTagsTx(ctx context.Context, tx *sql.Tx, videoID string) bool {
	var manual int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(tags_manual, 0) FROM videos WHERE id = ?`, videoID).Scan(&manual)
	return err == nil && manual == 1
}

func syncVideoTagsJSONTx(ctx context.Context, tx *sql.Tx, videoID string, manual bool) error {
	rows, err := tx.QueryContext(ctx, `
SELECT t.label
FROM video_tags vt
JOIN tags t ON t.id = vt.tag_id
WHERE vt.video_id = ?
ORDER BY t.id ASC`, videoID)
	if err != nil {
		return err
	}
	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			rows.Close()
			return err
		}
		labels = append(labels, label)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	labelsJSON, _ := json.Marshal(labels)
	manualValue := 0
	if manual {
		manualValue = 1
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE videos SET tags = ?, tags_manual = ?, updated_at = ? WHERE id = ?`,
		string(labelsJSON), manualValue, time.Now().UnixMilli(), videoID)
	return err
}

type tagRowScanner interface {
	Scan(dest ...any) error
}

func scanTag(row tagRowScanner) (Tag, error) {
	var tag Tag
	var rulesJSON string
	if err := row.Scan(&tag.ID, &tag.Label, &rulesJSON, &tag.Source, &tag.Count); err != nil {
		return Tag{}, err
	}
	_ = json.Unmarshal([]byte(rulesJSON), &tag.MatchRules)
	return tag, nil
}
