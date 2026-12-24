package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ScanPresenceScope is the discovery proof used to evaluate missing catalog
// rows. The E/F/X maps are mutually exclusive directory classifications.
// PresenceAuthoritative describes complete discovery of the configured scope.
// ProtectUnlocated is a narrow policy-backfill guard for rows whose stored
// ancestry cannot be mapped to E/F/X.
type ScanPresenceScope struct {
	EnumeratedDirIDs      map[string]struct{}
	FailedDirIDs          map[string]struct{}
	ExcludedDirIDs        map[string]struct{}
	PresenceAuthoritative bool
	ProtectUnlocated      bool
}

// MissingFileCleanupMode controls how eligible missing files become safe to
// remove. Presence-authoritative scans can use MissingFileCleanupImmediate;
// incomplete discovery retains the two-scan confirmation guard.
type MissingFileCleanupMode uint8

const (
	MissingFileCleanupConfirmTwice MissingFileCleanupMode = iota
	MissingFileCleanupImmediate
)

const missingFileConfirmationThreshold = 2

type scanPresenceVideo struct {
	fileID         string
	parentID       string
	ancestorDirIDs []string
}

// EvaluateMissingDriveFiles applies the requested cleanup policy only when the
// snapshot proves that a file or one of its ancestor directories disappeared.
// Failed and policy-excluded subtrees remain protected. A live file clears its
// durable missing mark in either mode. Immediate mode returns eligible files
// without creating marks; guarded mode requires two eligible scans.
func (c *Catalog) EvaluateMissingDriveFiles(
	ctx context.Context,
	driveID string,
	liveFileIDs map[string]struct{},
	scope ScanPresenceScope,
	mode MissingFileCleanupMode,
) (map[string]struct{}, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("catalog: database is not open")
	}
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return nil, errors.New("catalog: empty drive id")
	}
	if mode != MissingFileCleanupConfirmTwice && mode != MissingFileCleanupImmediate {
		return nil, fmt.Errorf("catalog: invalid missing-file cleanup mode %d", mode)
	}

	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 1) Covering index scan on idx_videos_drive(drive_id, file_id): avoids
	// main-table heap reads, string allocations (via sql.RawBytes), and
	// ancestor_dir_ids JSON decoding for live files.
	fileRows, err := tx.QueryContext(ctx, `SELECT file_id FROM videos WHERE drive_id = ?`, driveID)
	if err != nil {
		return nil, err
	}
	var missingFileIDs []string
	var missingSeen map[string]struct{}
	var rawFileID sql.RawBytes
	for fileRows.Next() {
		if err := fileRows.Scan(&rawFileID); err != nil {
			fileRows.Close()
			return nil, err
		}
		trimmed := trimSpaceBytes(rawFileID)
		if len(trimmed) == 0 {
			continue
		}
		if _, live := liveFileIDs[string(trimmed)]; live {
			continue
		}
		fileID := string(trimmed)
		if missingSeen == nil {
			missingSeen = make(map[string]struct{})
		}
		if _, dup := missingSeen[fileID]; !dup {
			missingSeen[fileID] = struct{}{}
			missingFileIDs = append(missingFileIDs, fileID)
		}
	}
	if err := fileRows.Err(); err != nil {
		fileRows.Close()
		return nil, err
	}
	if err := fileRows.Close(); err != nil {
		return nil, err
	}

	// 2) Preload existing miss counters (typically 0 or a handful) so live
	// files do not issue thousands of redundant DELETE statements.
	existingMisses := make(map[string]struct{})
	missRows, err := tx.QueryContext(ctx, `SELECT file_id FROM drive_scan_misses WHERE drive_id = ?`, driveID)
	if err != nil {
		return nil, err
	}
	for missRows.Next() {
		var fileID string
		if err := missRows.Scan(&fileID); err != nil {
			missRows.Close()
			return nil, err
		}
		existingMisses[fileID] = struct{}{}
	}
	if err := missRows.Err(); err != nil {
		missRows.Close()
		return nil, err
	}
	if err := missRows.Close(); err != nil {
		return nil, err
	}

	// Fast exit: all drive videos are live and no miss counters exist.
	if len(missingFileIDs) == 0 && len(existingMisses) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return make(map[string]struct{}), nil
	}

	// Clear miss marks for any live files that actually had one.
	if len(existingMisses) > 0 {
		var toClear []string
		for fileID := range existingMisses {
			if _, live := liveFileIDs[fileID]; live {
				toClear = append(toClear, fileID)
			}
		}
		const chunkSize = 500
		for start := 0; start < len(toClear); start += chunkSize {
			chunk := toClear[start:min(start+chunkSize, len(toClear))]
			args := make([]any, 0, len(chunk)+1)
			args = append(args, driveID)
			for _, id := range chunk {
				args = append(args, id)
				delete(existingMisses, id)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_scan_misses WHERE drive_id = ? AND file_id IN (`+placeholders(len(chunk))+`)`, args...); err != nil {
				return nil, err
			}
		}
	}

	// 3) Fetch full ancestry only for the missing file IDs.
	var videos []scanPresenceVideo
	const chunkSize = 500
	for start := 0; start < len(missingFileIDs); start += chunkSize {
		chunk := missingFileIDs[start:min(start+chunkSize, len(missingFileIDs))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, driveID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, `
SELECT file_id, COALESCE(parent_id, ''), COALESCE(ancestor_dir_ids, '')
  FROM videos
 WHERE drive_id = ?
   AND file_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var video scanPresenceVideo
			var ancestorDirIDsJSON string
			if err := rows.Scan(&video.fileID, &video.parentID, &ancestorDirIDsJSON); err != nil {
				rows.Close()
				return nil, err
			}
			if ancestorDirIDsJSON != "" {
				if err := json.Unmarshal([]byte(ancestorDirIDsJSON), &video.ancestorDirIDs); err != nil {
					rows.Close()
					return nil, fmt.Errorf("catalog: decode video %s ancestor directory IDs: %w", video.fileID, err)
				}
				if video.ancestorDirIDs == nil {
					video.ancestorDirIDs = []string{}
				}
			}
			videos = append(videos, video)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	fileIDsToRemove := make(map[string]struct{})
	now := time.Now().UnixMilli()
	var confirmStmt *sql.Stmt
	if mode == MissingFileCleanupConfirmTwice && len(videos) > 0 {
		confirmStmt, err = tx.PrepareContext(ctx, `
INSERT INTO drive_scan_misses (drive_id, file_id, consecutive_misses, last_missing_at)
VALUES (?, ?, 1, ?)
ON CONFLICT(drive_id, file_id) DO UPDATE SET
  consecutive_misses = drive_scan_misses.consecutive_misses + 1,
  last_missing_at = excluded.last_missing_at
RETURNING consecutive_misses`)
		if err != nil {
			return nil, err
		}
		defer confirmStmt.Close()
	}

	for _, video := range videos {
		fileID := strings.TrimSpace(video.fileID)
		if fileID == "" {
			continue
		}
		if !missingFileEligible(video, scope) {
			continue
		}
		if mode == MissingFileCleanupImmediate {
			fileIDsToRemove[fileID] = struct{}{}
			if _, had := existingMisses[fileID]; had {
				if _, err := tx.ExecContext(ctx, `DELETE FROM drive_scan_misses WHERE drive_id = ? AND file_id = ?`, driveID, fileID); err != nil {
					return nil, err
				}
				delete(existingMisses, fileID)
			}
			continue
		}
		var misses int
		if err := confirmStmt.QueryRowContext(ctx, driveID, fileID, now).Scan(&misses); err != nil {
			return nil, err
		}
		existingMisses[fileID] = struct{}{}
		if misses >= missingFileConfirmationThreshold {
			fileIDsToRemove[fileID] = struct{}{}
		}
	}

	// DeleteVideo removes the matching counter transactionally. Keep this repair
	// path for orphan rows left by versions that predate that behavior, only
	// when any miss rows remain for this drive.
	if len(existingMisses) > 0 {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM drive_scan_misses
WHERE drive_id = ?
  AND NOT EXISTS (
    SELECT 1 FROM videos
    WHERE videos.drive_id = drive_scan_misses.drive_id
      AND videos.file_id = drive_scan_misses.file_id
  )`, driveID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return fileIDsToRemove, nil
}

func missingFileEligible(video scanPresenceVideo, scope ScanPresenceScope) bool {
	ancestorDirIDs := effectiveAncestorDirIDs(video.ancestorDirIDs, video.parentID)
	if len(ancestorDirIDs) == 0 {
		return unlocatedFileEligible(scope)
	}

	for index, dirID := range ancestorDirIDs {
		if _, enumerated := scope.EnumeratedDirIDs[dirID]; enumerated {
			continue
		}
		if _, failed := scope.FailedDirIDs[dirID]; failed {
			return false
		}
		if _, excluded := scope.ExcludedDirIDs[dirID]; excluded {
			return false
		}
		if index == 0 {
			return unlocatedFileEligible(scope)
		}
		// The preceding ancestor was enumerated successfully but did not list
		// this directory, proving that the subtree no longer exists.
		return true
	}

	// Every ancestor was enumerated, so the direct parent exists and the file
	// itself is the first missing element.
	return true
}

func unlocatedFileEligible(scope ScanPresenceScope) bool {
	// Keep the catalog boundary fail-safe if a caller ever constructs a
	// contradictory scope.
	return scope.PresenceAuthoritative && !scope.ProtectUnlocated && len(scope.FailedDirIDs) == 0
}

func trimSpaceBytes(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	if b[0] > ' ' && b[0] < 0x80 && b[len(b)-1] > ' ' && b[len(b)-1] < 0x80 {
		return b
	}
	return bytes.TrimSpace(b)
}
