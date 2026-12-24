package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/driveevents"
)

// InsertScannedVideo admits a new scan row only if neither its source identity
// nor a live duplicate is already stored. The caller owns metadata matching and
// attaches automatic tags after admission; only an inserted row needs generation.
// seenFileIDs identifies live files on v.DriveID so stale rows on that same drive
// cannot prevent replacement files from being admitted before presence cleanup.
func (c *Catalog) InsertScannedVideo(ctx context.Context, v *Video, seenFileIDs map[string]struct{}) (bool, error) {
	if v == nil || v.ID == "" || v.DriveID == "" || v.FileID == "" {
		return false, errors.New("catalog: scanned video requires video, drive, and file IDs")
	}
	// Catalog opens SQLite with _txlock=immediate, serializing the decision
	// with concurrent scans and source deletions.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var removing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM video_source_removals WHERE drive_id=? AND file_id=? AND expires_at>unixepoch())`, v.DriveID, v.FileID).Scan(&removing); err != nil {
		return false, err
	}
	if removing {
		return false, ErrVideoSourceInUse
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM videos WHERE id=? OR (drive_id=? AND file_id=?))", v.ID, v.DriveID, v.FileID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	blocked, err := isDeletedVideoCandidate(ctx, tx, v.ID, v.DriveID, v.FileID, v.ContentHash, v.FileName, v.Size)
	if err != nil || blocked {
		return false, err
	}
	skip, err := reconcileMergedScan(ctx, tx, v)
	if err != nil {
		return false, err
	}
	if skip {
		return false, tx.Commit()
	}
	duplicate, err := findScannedVideoDuplicate(ctx, tx, v, seenFileIDs)
	if err != nil {
		return false, err
	}
	if duplicate != nil {
		if err := recordScannedDuplicate(ctx, tx, v, duplicate, DuplicateOutcomeSkipped); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if _, err := upsertVideoRow(ctx, tx, v); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	c.catalogVersion.Add(1)
	c.driveEvents.Notify("", false, driveevents.MediaChanged)
	return true, nil
}

// FindScannedVideoDuplicate applies the same duplicate policy to an existing
// scan row without treating the row itself as a duplicate. New rows must use
// InsertScannedVideo so the decision and insertion share one transaction.
func (c *Catalog) FindScannedVideoDuplicate(ctx context.Context, v *Video, seenFileIDs map[string]struct{}) (*Video, error) {
	return findScannedVideoDuplicate(ctx, c.db, v, seenFileIDs)
}

// RecordScannedDuplicate records the observed match for an already admitted
// row. It does not tombstone the file or change later admission decisions,
// so it writes only audit history and publishes no media change.
func (c *Catalog) RecordScannedDuplicate(ctx context.Context, source, duplicate *Video) error {
	return recordScannedDuplicate(ctx, c.db, source, duplicate, DuplicateOutcomeExisting)
}

func recordScannedDuplicate(ctx context.Context, exec videoRowExecer, source, duplicate *Video, outcome string) error {
	if source == nil || duplicate == nil {
		return errors.New("catalog: scan duplicate requires both videos")
	}
	reason := exactDuplicateReason(source, duplicate)
	if reason == "" {
		return errors.New("catalog: scan duplicate snapshots do not match the scan policy")
	}
	evidence := dedupe.NewEvidence(reason, duplicate.ID, duplicate.ID, "earliest_matching_candidate")
	return recordDuplicateDecision(ctx, exec, DuplicateOriginScan, outcome, source, duplicate, duplicate, duplicate, evidence)
}

type scanDuplicateQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// findScannedVideoDuplicate applies the exact identity rule shared with crawler
// ingress and maintenance. A matching file name and size alone does not skip a
// file: it is admitted, the public list hides it while the match is open, and
// its fingerprint confirms or rules out the match.
func findScannedVideoDuplicate(ctx context.Context, query scanDuplicateQuerier, v *Video, seenFileIDs map[string]struct{}) (*Video, error) {
	where, args, ok := equivalentVideoLookupWhere(v)
	if !ok {
		return nil, nil
	}
	rows, err := query.QueryContext(ctx, `SELECT `+allVideoCols+` FROM videos
WHERE `+duplicateLookupScope+`
  AND (`+where+`)
ORDER BY created_at ASC, id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		candidate, err := scanVideo(rows)
		if err != nil {
			return nil, err
		}
		if candidate.ID == v.ID {
			continue
		}
		if candidate.DriveID == v.DriveID {
			// Keep looking after stale sources: a later candidate can still be live.
			if _, seen := seenFileIDs[candidate.FileID]; !seen {
				continue
			}
		}
		return candidate, nil
	}
	return nil, rows.Err()
}

type sampledDuplicateKey struct {
	size int64
	hash string
}

// DuplicateHashSnapshot tracks exact duplicate keys (content_hash or
// (size_bytes, sampled_sha256)) shared by more than one live video so scan
// reconciliation can skip per-row duplicate queries for unchanged unique rows.
type DuplicateHashSnapshot struct {
	version       uint64
	contentHashes map[string]struct{}
	sampledKeys   map[sampledDuplicateKey]struct{}
}

// LoadDuplicateHashSnapshot builds the exact-duplicate key index at a single
// catalog version. Returns (nil, nil) if concurrent writes occurred during load.
func (c *Catalog) LoadDuplicateHashSnapshot(ctx context.Context) (*DuplicateHashSnapshot, error) {
	ver := c.CatalogVersion()
	snap := &DuplicateHashSnapshot{
		version:       ver,
		contentHashes: make(map[string]struct{}),
		sampledKeys:   make(map[sampledDuplicateKey]struct{}),
	}

	hRows, err := c.db.QueryContext(ctx, `
SELECT content_hash
  FROM videos
 WHERE `+duplicateLookupScope+`
   AND COALESCE(content_hash, '') != ''
 GROUP BY content_hash
HAVING COUNT(*) > 1`)
	if err != nil {
		return nil, err
	}
	for hRows.Next() {
		var h string
		if err := hRows.Scan(&h); err != nil {
			hRows.Close()
			return nil, err
		}
		snap.contentHashes[h] = struct{}{}
	}
	if err := hRows.Err(); err != nil {
		hRows.Close()
		return nil, err
	}
	_ = hRows.Close()

	sRows, err := c.db.QueryContext(ctx, `
SELECT size_bytes, sampled_sha256
  FROM videos
 WHERE `+duplicateLookupScope+`
   AND COALESCE(sampled_sha256, '') != ''
 GROUP BY size_bytes, sampled_sha256
HAVING COUNT(*) > 1`)
	if err != nil {
		return nil, err
	}
	for sRows.Next() {
		var key sampledDuplicateKey
		if err := sRows.Scan(&key.size, &key.hash); err != nil {
			sRows.Close()
			return nil, err
		}
		snap.sampledKeys[key] = struct{}{}
	}
	if err := sRows.Err(); err != nil {
		sRows.Close()
		return nil, err
	}
	_ = sRows.Close()

	if c.CatalogVersion() != ver {
		return nil, nil
	}
	return snap, nil
}

// AdvanceVersion advances the snapshot's tracked version after an expected
// single-step mutation performed by the owning caller.
func (d *DuplicateHashSnapshot) AdvanceVersion(before, after uint64) {
	if d != nil && d.version == before && after == before+1 {
		d.version = after
	}
}

// MarkKeyDirty conservatively marks a newly inserted or updated video's exact
// keys as potentially duplicated for subsequent rows in the same pass.
func (d *DuplicateHashSnapshot) MarkKeyDirty(v *Video) {
	if d == nil || v == nil {
		return
	}
	if h := normalizeContentHash(v.ContentHash); h != "" {
		d.contentHashes[h] = struct{}{}
	}
	if s := normalizeContentHash(v.SampledSHA256); s != "" {
		d.sampledKeys[sampledDuplicateKey{size: v.Size, hash: s}] = struct{}{}
	}
}

// DefinitelyUnique reports whether an unchanged, visible existing video is
// mathematically guaranteed to have no other matching exact-duplicate partner.
func (d *DuplicateHashSnapshot) DefinitelyUnique(currentVersion uint64, existing *Video) bool {
	if d == nil || existing == nil || currentVersion != d.version {
		return false
	}
	// Rows excluded from duplicateLookupScope were not counted in GROUP BY.
	if existing.Hidden || existing.FileID == "" {
		return false
	}
	if ch := existing.ContentHash; ch != "" {
		norm := normalizeContentHash(ch)
		if norm != ch {
			return false
		}
		if _, dup := d.contentHashes[norm]; dup {
			return false
		}
	}
	if sh := existing.SampledSHA256; sh != "" {
		norm := normalizeContentHash(sh)
		if norm != sh {
			return false
		}
		if _, dup := d.sampledKeys[sampledDuplicateKey{size: existing.Size, hash: norm}]; dup {
			return false
		}
	}
	return true
}
