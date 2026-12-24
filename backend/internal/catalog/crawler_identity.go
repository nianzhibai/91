package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/mediasig"
)

const settingCrawlerPrefixCollisionRepaired = "crawler.prefix_collision_repaired_v1"

type CrawlerIdentity struct{ DiscoveryKey, SourceID string }

// CrawlerAdmissionOutcome reports the atomic admission decision for a crawled video.
type CrawlerAdmissionOutcome string

const (
	CrawlerAdmissionAdded       CrawlerAdmissionOutcome = "added"
	CrawlerAdmissionKnown       CrawlerAdmissionOutcome = "known"
	CrawlerAdmissionDuplicate   CrawlerAdmissionOutcome = "duplicate"
	CrawlerAdmissionBlacklisted CrawlerAdmissionOutcome = "blacklisted"
)

// CrawlerAdmissionOptions configures optional pre-computed media artifacts and
// duplicate evidence persisted atomically with crawler video admission.
type CrawlerAdmissionOptions struct {
	// Signature is an optional complete perceptual signature extracted during
	// ingress near-duplicate checking. When non-nil and SignatureComplete is
	// true, content_signature is stored and media_status is marked ready so
	// generation does not decode the same windows again.
	Signature         *mediasig.Signature
	SignatureComplete bool
	// NearDuplicate, when non-nil, records an ingress near-duplicate skip
	// instead of inserting v.
	NearDuplicate         *Video
	NearDuplicateEvidence dedupe.Evidence
}

// binaryPrefixUpperBound returns the exclusive upper bound for an indexable
// binary range scan (`col >= prefix AND col < upper`) over UTF-8 strings.
func binaryPrefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

// isCollidingV3SuffixSQL matches a suffix that ends with "-v3~<64 lowercase hex>"
// (length > 68), which only occurs when a shorter crawler drive ID prefix
// matches a longer sibling crawler's v3 video ID (e.g. "2-v3~<64hex>").
// Legitimate v3 videos of this drive start with "v3~<64hex>" (len 67) and
// non-v3 source IDs like "series-v3~episode" do not match.
func isCollidingV3SuffixSQL(expr string) string {
	return fmt.Sprintf("(length(%s) > 68 AND substr(%s, length(%s) - 67, 4) = '-v3~' AND trim(substr(%s, length(%s) - 63), '0123456789abcdef') = '')",
		expr, expr, expr, expr, expr)
}

// crawlerPrefixMatchSQL builds an indexable prefix predicate for col and, when
// the prefix belongs to a scriptcrawler drive, excludes videos owned by another
// crawler whose drive ID extends this drive ID (e.g. crawler-demo vs crawler-demo-2).
func crawlerPrefixMatchSQL(col, prefix, driveID string) (string, []any) {
	if driveID == "" && strings.HasPrefix(prefix, "scriptcrawler-") && strings.HasSuffix(prefix, "-") {
		driveID = strings.TrimSuffix(strings.TrimPrefix(prefix, "scriptcrawler-"), "-")
	}
	var cond string
	var args []any
	if upper, ok := binaryPrefixUpperBound(prefix); ok {
		cond = fmt.Sprintf("(%s >= ? AND %s < ?)", col, col)
		args = append(args, prefix, upper)
	} else {
		cond = fmt.Sprintf("%s LIKE ? ESCAPE '\\'", col)
		args = append(args, escapeSQLLike(prefix)+"%")
	}
	if driveID == "" || !strings.HasPrefix(prefix, "scriptcrawler-") {
		return cond, args
	}
	suffixStart := len([]rune(prefix)) + 1
	suffixExpr := fmt.Sprintf("substr(%s, ?)", col)
	cond = fmt.Sprintf(`(%s
  AND NOT %s
  AND NOT EXISTS (
      SELECT 1 FROM crawler_seen_sources cs_other
       WHERE cs_other.canonical_video_id = %s
         AND cs_other.kind = 'scriptcrawler'
         AND cs_other.status = 'imported'
         AND cs_other.drive_id != ?
  )
  AND NOT EXISTS (
      SELECT 1 FROM drives d_other
       WHERE d_other.kind = 'scriptcrawler'
         AND d_other.id != ?
         AND length(d_other.id) > length(?)
         AND %s >= ('scriptcrawler-' || d_other.id || '-')
         AND %s < ('scriptcrawler-' || d_other.id || '.')
  ))`, cond, isCollidingV3SuffixSQL(suffixExpr), col, col, col)
	args = append(args, suffixStart, suffixStart, suffixStart, suffixStart, suffixStart, driveID, driveID, driveID)
	return cond, args
}

// BackfillCrawlerSources indexes only the exact historical crawler ID prefix.
// Existing explicit identities (including v3 IDs) and longer colliding crawler
// prefixes take precedence.
func (c *Catalog) BackfillCrawlerSources(ctx context.Context, driveID string) error {
	prefix := "scriptcrawler-" + driveID + "-"
	prefixRunes := len([]rune(prefix))
	now := time.Now().UnixMilli()
	upper, ok := binaryPrefixUpperBound(prefix)
	if !ok {
		return fmt.Errorf("catalog: invalid crawler prefix for %q", driveID)
	}
	suffixStart := prefixRunes + 1
	_, err := c.db.ExecContext(ctx, `INSERT OR IGNORE INTO crawler_seen_sources
 (kind,drive_id,source_id,status,canonical_video_id,first_seen_at,last_seen_at)
 SELECT 'scriptcrawler',?,substr(v.id,?), 'imported',v.id,?,?
 FROM (
   SELECT id FROM videos WHERE id >= ? AND id < ?
   UNION
   SELECT id FROM deleted_videos WHERE id >= ? AND id < ?
 ) v
 WHERE length(v.id) > ?
   AND substr(v.id, ?, 3) != 'v3~'
   AND NOT `+isCollidingV3SuffixSQL("substr(v.id, ?)")+`
   AND NOT EXISTS (
     SELECT 1 FROM crawler_seen_sources s
      WHERE s.canonical_video_id = v.id
        AND s.kind = 'scriptcrawler'
        AND s.status = 'imported'
   )
   AND NOT EXISTS (
     SELECT 1 FROM drives d
      WHERE d.kind = 'scriptcrawler'
        AND d.id != ?
        AND length(d.id) > length(?)
        AND v.id >= ('scriptcrawler-' || d.id || '-')
        AND v.id < ('scriptcrawler-' || d.id || '.')
   )`,
		driveID, suffixStart, now, now,
		prefix, upper, prefix, upper,
		prefixRunes, suffixStart,
		suffixStart, suffixStart, suffixStart, suffixStart, suffixStart,
		driveID, driveID,
	)
	return err
}

// repairCollidingCrawlerSeenSourcesOnce removes spurious legacy backfill rows
// created when a shorter crawler ID was a prefix of a longer crawler ID
// (e.g. crawler-demo matching scriptcrawler-crawler-demo-2-v3~<hash>).
// Only legacy backfill rows whose reconstructed ID matches canonical_video_id
// and whose ownership belongs to a longer sibling crawler are removed.
func (c *Catalog) repairCollidingCrawlerSeenSourcesOnce(ctx context.Context) (int64, error) {
	marker, err := c.GetSetting(ctx, settingCrawlerPrefixCollisionRepaired, "")
	if err != nil {
		return 0, err
	}
	if marker == "1" {
		return 0, nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
DELETE FROM crawler_seen_sources
 WHERE kind = 'scriptcrawler'
   AND status = 'imported'
   AND canonical_video_id = ('scriptcrawler-' || drive_id || '-' || source_id)
   AND (
     `+isCollidingV3SuffixSQL("source_id")+`
     OR EXISTS (
       SELECT 1 FROM crawler_seen_sources o
        WHERE o.canonical_video_id = crawler_seen_sources.canonical_video_id
          AND o.kind = 'scriptcrawler'
          AND o.status = 'imported'
          AND o.drive_id != crawler_seen_sources.drive_id
          AND length(o.drive_id) > length(crawler_seen_sources.drive_id)
          AND crawler_seen_sources.canonical_video_id >= ('scriptcrawler-' || o.drive_id || '-')
          AND crawler_seen_sources.canonical_video_id < ('scriptcrawler-' || o.drive_id || '.')
     )
     OR EXISTS (
       SELECT 1 FROM drives d
        WHERE d.kind = 'scriptcrawler'
          AND d.id != crawler_seen_sources.drive_id
          AND length(d.id) > length(crawler_seen_sources.drive_id)
          AND crawler_seen_sources.canonical_video_id >= ('scriptcrawler-' || d.id || '-')
          AND crawler_seen_sources.canonical_video_id < ('scriptcrawler-' || d.id || '.')
     )
   )`)
	if err != nil {
		return 0, fmt.Errorf("repair colliding crawler seen sources: %w", err)
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count repaired crawler seen sources: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO settings (key, value, updated_at) VALUES (?, '1', ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		settingCrawlerPrefixCollisionRepaired, time.Now().UnixMilli()); err != nil {
		return 0, fmt.Errorf("mark crawler prefix collision repaired: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if removed > 0 {
		applog.Info(ctx, "removed colliding crawler seen source rows", "component", applog.ComponentCatalog, "stage", "migrate", "removed", removed)
	}
	return removed, nil
}

// KnownCrawlerCandidates performs one bounded query for a discovery page.
func (c *Catalog) KnownCrawlerCandidates(ctx context.Context, driveID string, candidates []CrawlerIdentity) (map[string]bool, error) {
	out := map[string]bool{}
	if len(candidates) == 0 {
		return out, nil
	}
	values := make([]string, len(candidates))
	args := make([]any, 0, len(candidates)*2+2)
	for i, candidate := range candidates {
		values[i] = "(?,?)"
		args = append(args, candidate.DiscoveryKey, candidate.SourceID)
	}
	args = append(args, driveID, driveID)
	rows, err := c.db.QueryContext(ctx, `WITH candidates(discovery_key,source_id) AS (VALUES `+strings.Join(values, ",")+`)
 SELECT c.discovery_key FROM candidates c
 LEFT JOIN crawler_discoveries a ON a.drive_id=? AND a.discovery_key=c.discovery_key
 JOIN crawler_seen_sources s ON s.kind='scriptcrawler' AND s.drive_id=?
 AND s.source_id=CASE WHEN c.source_id!='' THEN c.source_id ELSE a.source_id END
 WHERE s.status IN ('imported','duplicate','blacklisted')`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

func (c *Catalog) BindCrawlerDiscovery(ctx context.Context, driveID, key, sourceID string) error {
	return bindCrawlerDiscovery(ctx, c.db, driveID, key, sourceID)
}

// BindCrawlerDiscoveries binds a batch of discovery keys to known sources in
// one transaction, skipping rows that already have the identical binding.
func (c *Catalog) BindCrawlerDiscoveries(ctx context.Context, driveID string, items []CrawlerIdentity) error {
	filtered := make([]CrawlerIdentity, 0, len(items))
	for _, item := range items {
		if item.DiscoveryKey != "" && item.SourceID != "" {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	if len(filtered) == 1 {
		return bindCrawlerDiscovery(ctx, c.db, driveID, filtered[0].DiscoveryKey, filtered[0].SourceID)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range filtered {
		if err := bindCrawlerDiscovery(ctx, tx, driveID, item.DiscoveryKey, item.SourceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func bindCrawlerDiscovery(ctx context.Context, exec videoRowExecer, driveID, key, sourceID string) error {
	if key == "" {
		return nil
	}
	// Never create an alias for a merely discovered or failed candidate, and
	// avoid redundant updates when the exact mapping is already stored.
	_, err := exec.ExecContext(ctx, `INSERT INTO crawler_discoveries(drive_id,discovery_key,source_id)
 SELECT ?,?,?
  WHERE EXISTS(SELECT 1 FROM crawler_seen_sources WHERE kind='scriptcrawler' AND drive_id=? AND source_id=?)
    AND NOT EXISTS(SELECT 1 FROM crawler_discoveries WHERE drive_id=? AND discovery_key=? AND source_id=?)
 ON CONFLICT(drive_id,discovery_key) DO UPDATE SET source_id=excluded.source_id`,
		driveID, key, sourceID, driveID, sourceID, driveID, key, sourceID)
	return err
}

func (c *Catalog) CrawlerSourceForVideo(ctx context.Context, driveID, videoID string) (string, error) {
	var id string
	err := c.db.QueryRowContext(ctx, `SELECT source_id FROM crawler_seen_sources WHERE kind='scriptcrawler' AND drive_id=? AND canonical_video_id=? AND status='imported' LIMIT 1`, driveID, videoID).Scan(&id)
	return id, err
}

// ImportCrawlerVideo commits the video and its identity together. The importer
// attaches tags after commit; a tag failure cannot turn an inserted video into a
// failed import or leave a video without its source identity.
func (c *Catalog) ImportCrawlerVideo(ctx context.Context, v *Video, sourceID, key string) (resultErr error) {
	defer c.notifyDriveWrite(&resultErr, "", driveevents.MediaChanged)
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM videos WHERE id=? UNION ALL SELECT 1 FROM deleted_videos WHERE id=? LIMIT 1`, v.ID, v.ID).Scan(&exists)
	if err == nil {
		return fmt.Errorf("crawler video identity already exists: %s", v.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = upsertVideoRow(ctx, tx, v); err != nil {
		return err
	}
	if err = markCrawlerSourceSeen(ctx, tx, "scriptcrawler", v.DriveID, sourceID, "imported", v.ID, v.SampledSHA256, v.Size); err != nil {
		return err
	}
	if err = bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
		return err
	}
	return tx.Commit()
}

// AdmitCrawlerVideo atomically decides and commits crawler video admission
// inside a single immediate SQLite transaction. It serializes exact-content,
// blacklist, and identity checks across concurrent crawlers and optionally
// persists a complete perceptual signature already extracted during ingress.
func (c *Catalog) AdmitCrawlerVideo(ctx context.Context, v *Video, sourceID, key string, opts CrawlerAdmissionOptions) (CrawlerAdmissionOutcome, error) {
	if v == nil || v.ID == "" || v.DriveID == "" || sourceID == "" {
		return "", errors.New("catalog: crawler admission requires video, drive and source identity")
	}
	var encodedSig []byte
	if opts.Signature != nil && opts.SignatureComplete {
		var err error
		encodedSig, err = opts.Signature.MarshalBinary()
		if err != nil {
			return "", fmt.Errorf("catalog: encode crawler signature: %w", err)
		}
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	// 1. Re-check known source identity inside the immediate transaction.
	var seenStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT status FROM crawler_seen_sources WHERE kind='scriptcrawler' AND drive_id=? AND source_id=?`,
		v.DriveID, sourceID,
	).Scan(&seenStatus)
	if err == nil && (seenStatus == "imported" || seenStatus == "duplicate" || seenStatus == "blacklisted") {
		if err := bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return CrawlerAdmissionKnown, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// 2. Re-check exact content duplicates inside the transaction so concurrent
	// crawlers importing identical media cannot both slip through.
	if duplicate, err := findEquivalentVideo(ctx, tx, v); err == nil && duplicate != nil {
		evidence := dedupe.NewEvidence(dedupe.ReasonSampledSHA256, duplicate.ID, duplicate.ID, "existing_match")
		if err := markCrawlerSourceSeen(ctx, tx, "scriptcrawler", v.DriveID, sourceID, "duplicate", duplicate.ID, v.SampledSHA256, v.Size); err != nil {
			return "", err
		}
		if err := bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
			return "", err
		}
		if err := recordDuplicateDecision(ctx, tx, DuplicateOriginCrawler, DuplicateOutcomeSkipped, v, duplicate, duplicate, duplicate, evidence); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return CrawlerAdmissionDuplicate, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// 3. Re-check blacklisted content inside the transaction.
	if match, err := findBlacklistedContent(ctx, tx, &Video{ContentHash: v.ContentHash, SampledSHA256: v.SampledSHA256, Size: v.Size}); err != nil {
		return "", err
	} else if match != "" {
		if err := markCrawlerSourceSeen(ctx, tx, "scriptcrawler", v.DriveID, sourceID, CrawlerSourceBlacklisted, match, v.SampledSHA256, v.Size); err != nil {
			return "", err
		}
		if err := bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return CrawlerAdmissionBlacklisted, nil
	}

	// 4. Record caller-detected near-duplicate skip if supplied.
	if opts.NearDuplicate != nil {
		if err := markCrawlerSourceSeen(ctx, tx, "scriptcrawler", v.DriveID, sourceID, "duplicate", opts.NearDuplicate.ID, v.SampledSHA256, v.Size); err != nil {
			return "", err
		}
		if err := bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
			return "", err
		}
		if err := recordDuplicateDecision(ctx, tx, DuplicateOriginCrawler, DuplicateOutcomeSkipped, v, opts.NearDuplicate, opts.NearDuplicate, opts.NearDuplicate, opts.NearDuplicateEvidence); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return CrawlerAdmissionDuplicate, nil
	}

	// 5. Commit new video + source identity + alias (+ pre-computed signature).
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM videos WHERE id=? UNION ALL SELECT 1 FROM deleted_videos WHERE id=? LIMIT 1`, v.ID, v.ID).Scan(&exists)
	if err == nil {
		return "", fmt.Errorf("crawler video identity already exists: %s", v.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if _, err = upsertVideoRow(ctx, tx, v); err != nil {
		return "", err
	}
	if len(encodedSig) > 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE videos SET content_signature = ?, media_status = 'ready', media_retries = 0 WHERE id = ?`, encodedSig, v.ID); err != nil {
			return "", err
		}
		v.MediaStatus = "ready"
	}
	if err = markCrawlerSourceSeen(ctx, tx, "scriptcrawler", v.DriveID, sourceID, "imported", v.ID, v.SampledSHA256, v.Size); err != nil {
		return "", err
	}
	if err = bindCrawlerDiscovery(ctx, tx, v.DriveID, key, sourceID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	c.catalogVersion.Add(1)
	c.driveEvents.Notify(v.DriveID, false, driveevents.MediaChanged)
	return CrawlerAdmissionAdded, nil
}

// RollbackCrawlerAdmission compensates a freshly committed AdmitCrawlerVideo
// when atomic staged-file publication fails right after DB commit, preventing
// permanently imported rows without an underlying media file.
func (c *Catalog) RollbackCrawlerAdmission(ctx context.Context, videoID, driveID, sourceID, discoveryKey string) error {
	if videoID == "" || driveID == "" || sourceID == "" {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM videos WHERE id = ? AND drive_id = ?`, videoID, driveID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM crawler_seen_sources WHERE kind = 'scriptcrawler' AND drive_id = ? AND source_id = ? AND canonical_video_id = ? AND status = 'imported'`,
		driveID, sourceID, videoID,
	); err != nil {
		return err
	}
	if strings.TrimSpace(discoveryKey) != "" {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM crawler_discoveries WHERE drive_id = ? AND discovery_key = ? AND source_id = ?`,
			driveID, strings.TrimSpace(discoveryKey), sourceID,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.catalogVersion.Add(1)
	c.driveEvents.Notify(driveID, false, driveevents.MediaChanged)
	return nil
}
