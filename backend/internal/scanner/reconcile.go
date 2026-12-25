package scanner

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/tagging"
	"github.com/nianzhibai/91/backend/internal/videoid"
	"github.com/nianzhibai/91/backend/internal/videoname"
)

// reconcileCache holds read-only bulk snapshots loaded once per reconcile pass
// so unchanged files skip per-row SQLite lookups, no-op tag write transactions,
// and exact-duplicate probes. Any external catalog version change invalidates
// the snapshots and transparently falls back to live per-file queries.
type reconcileCache struct {
	version          uint64
	existingByFileID map[string][]*catalog.Video
	mutatedFileIDs   map[string]struct{}
	matcher          *tagging.Matcher
	tagSnap          *catalog.DriveTagSnapshot
	dupSnap          *catalog.DuplicateHashSnapshot
}

func (s *Scanner) loadReconcileCache(ctx context.Context) (*reconcileCache, error) {
	rc := &reconcileCache{
		mutatedFileIDs: make(map[string]struct{}),
	}
	ver := s.Catalog.CatalogVersion()

	if existingRows, err := s.Catalog.ListVideosByDrive(ctx, s.Drive.ID()); err == nil {
		byFile := make(map[string][]*catalog.Video, len(existingRows))
		for _, v := range existingRows {
			if v.FileID == "" {
				continue
			}
			byFile[v.FileID] = append(byFile[v.FileID], v)
		}
		rc.existingByFileID = byFile
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	if matcher, err := s.Catalog.Matcher(ctx); err == nil {
		rc.matcher = matcher
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	if tagSnap, err := s.Catalog.LoadDriveTagSnapshot(ctx, s.Drive.ID()); err == nil {
		rc.tagSnap = tagSnap
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	if dupSnap, err := s.Catalog.LoadDuplicateHashSnapshot(ctx); err == nil {
		rc.dupSnap = dupSnap
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	if s.Catalog.CatalogVersion() == ver {
		rc.version = ver
	} else {
		// Concurrent writes occurred during preload; fall back safely.
		rc.existingByFileID = nil
		rc.tagSnap = nil
		rc.dupSnap = nil
	}
	return rc, nil
}

func (rc *reconcileCache) advanceVersion(before, after uint64) {
	if rc == nil {
		return
	}
	if rc.version == before && after == before+1 {
		rc.version = after
	}
	rc.tagSnap.AdvanceVersion(before, after)
	rc.dupSnap.AdvanceVersion(before, after)
}

func (s *Scanner) reconcile(ctx context.Context, result *Result, progress progressFunc) error {
	if err := validateScanner(s); err != nil {
		return err
	}
	if result.Snapshot.DriveID != s.Drive.ID() || result.Snapshot.DriveKind != s.Drive.Kind() {
		return fmt.Errorf(
			"snapshot source %s/%s does not match scanner source %s/%s",
			result.Snapshot.DriveKind, result.Snapshot.DriveID, s.Drive.Kind(), s.Drive.ID(),
		)
	}
	// Exclude unavailable sources before a usable file can match one of them.
	if err := s.Catalog.MarkInvalidSizeSources(ctx, s.Drive.ID(), result.Snapshot.InvalidSizeFileIDs); err != nil {
		return err
	}
	cache, err := s.loadReconcileCache(ctx)
	if err != nil {
		return err
	}
	for _, file := range result.Snapshot.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.reconcileFile(ctx, file, result, cache)
		progress("reconcile", file.DirName)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Scanner) reconcileFile(ctx context.Context, file File, result *Result, cache *reconcileCache) error {
	entry := file.Entry
	// Migrated rows retain their original public IDs. Only the current
	// provider identity can authorize updating a row from this scan.
	var existing []*catalog.Video
	var err error
	usedExistingCache := false
	if entry.ID != "" && cache != nil && cache.existingByFileID != nil && s.Catalog.CatalogVersion() == cache.version {
		if _, mutated := cache.mutatedFileIDs[entry.ID]; !mutated {
			existing = cache.existingByFileID[entry.ID]
			usedExistingCache = true
		}
	}
	if !usedExistingCache {
		existing, err = s.Catalog.ListVideosByDriveFileID(ctx, s.Drive.ID(), entry.ID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			result.addIssue(ctx, file, IssueLookup, err)
			return nil
		}
	}
	// Tombstones keep deleted sources from being admitted again. They never
	// suppress a live row that still owns this file.
	id := videoid.ForDrive(s.Drive.Kind(), s.Drive.ID(), entry.ID)
	if len(existing) == 0 {
		deleted, err := s.Catalog.IsDeletedVideoCandidate(
			ctx, id, s.Drive.ID(), entry.ID, entry.Hash, entry.Name, entry.Size,
		)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			result.addIssue(ctx, file, IssueTombstone, err)
			return nil
		}
		if deleted {
			result.Tombstoned++
			return nil
		}
	}

	displayTitle := videoname.TitleFromFileName(entry.Name)
	if displayTitle == "" {
		displayTitle = strings.TrimSpace(entry.Name)
	}
	if len(existing) == 0 {
		assignments, _, err := s.matchTags(ctx, file, displayTitle, "", result, cache)
		if err != nil {
			return err
		}
		return s.insertNew(ctx, file, id, displayTitle, assignments, result, cache)
	}
	for _, row := range existing {
		assignments, tagLookupOK, err := s.matchTags(ctx, file, displayTitle, row.Author, result, cache)
		if err != nil {
			return err
		}
		if err := s.reconcileExisting(ctx, file, displayTitle, row, assignments, tagLookupOK, result, cache); err != nil {
			return err
		}
	}
	return nil
}

// matchTags runs the catalog tag matcher for one video. A lookup failure is
// recorded as an issue and reported through ok=false so callers keep existing
// tags; only context cancellation is returned as an error.
func (s *Scanner) matchTags(ctx context.Context, file File, title, author string, result *Result, cache *reconcileCache) (assignments []catalog.TagAssignment, ok bool, err error) {
	if cache != nil && cache.matcher != nil && s.Catalog.CatalogVersion() == cache.version {
		return catalog.MatchTagAssignmentsWithMatcher(cache.matcher, title, file.Entry.Name, author, file.DirName, file.AncestorDirNames...), true, ctx.Err()
	}
	assignments, matchErr := s.Catalog.MatchTagAssignments(ctx, title, file.Entry.Name, author, file.DirName, file.AncestorDirNames...)
	if matchErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		result.addIssue(ctx, file, IssueTags, matchErr)
	}
	return assignments, matchErr == nil, ctx.Err()
}

func (s *Scanner) reconcileExisting(
	ctx context.Context,
	file File,
	displayTitle string,
	existing *catalog.Video,
	assignments []catalog.TagAssignment,
	tagLookupOK bool,
	result *Result,
	cache *reconcileCache,
) error {
	entry := file.Entry
	patch := catalog.VideoMetaPatch{ExpectedSource: existing, ResumeAfterInvalidSize: existing.SizeUnavailable && entry.Size > 0}
	hash := dedupe.NormalizeHash(entry.Hash)
	previousHash := existing.ContentHash
	sampled := existing.SampledSHA256
	modTime := catalog.FormatSourceModTime(entry.ModTime)
	// The first timestamp observed for a row is its baseline, not a change.
	modTimeChanged := modTime != "" && existing.SourceModTime != "" && modTime != existing.SourceModTime
	hashComparable := hash != "" && previousHash != ""
	// A different size or provider hash proves new bytes.
	contentChanged := entry.Size != existing.Size || (hashComparable && hash != previousHash)
	// Equal provider hashes confirm the bytes even if the timestamp changed.
	// Without them a new timestamp is only a suspicion: the fingerprint step
	// compares the sampled fingerprint again before any asset is discarded.
	// A row without a fingerprint has nothing to compare and is reset.
	if !contentChanged && !hashComparable && modTimeChanged {
		if existing.SampledSHA256 != "" {
			patch.VerifyContent = true
			sampled = ""
		} else {
			contentChanged = true
		}
	}
	// A reset rewrites the timestamp along with the rest of the observation.
	if contentChanged || modTime != existing.SourceModTime {
		patch.SourceModTime = modTime
	}
	if contentChanged {
		patch.ResetContent = true
		patch.Size = entry.Size
		patch.ContentHash = hash
		sampled = ""
	} else if hash != "" && hash != previousHash {
		patch.ContentHash = hash
	} else if hash == "" {
		hash = previousHash
	}
	if existing.ParentID != file.ParentID {
		patch.ParentID = file.ParentID
		patch.ParentIDSet = true
	}
	if existing.DirName != file.DirName {
		patch.DirName = file.DirName
		patch.DirNameSet = true
	}
	if !slices.Equal(existing.AncestorDirIDs, file.AncestorDirIDs) {
		patch.AncestorDirIDs = append([]string(nil), file.AncestorDirIDs...)
		patch.AncestorDirIDsSet = true
	}
	if !slices.Equal(existing.AncestorDirNames, file.AncestorDirNames) {
		patch.AncestorDirNames = append([]string(nil), file.AncestorDirNames...)
		patch.AncestorDirNamesSet = true
	}
	if entry.Name != "" && existing.FileName != entry.Name {
		patch.FileName = entry.Name
	}
	if existing.Title != displayTitle {
		patch.Title = displayTitle
		patch.TitleSet = true
	}
	patchSet := metadataPatchSet(patch)
	if patchSet {
		beforeVer := s.Catalog.CatalogVersion()
		if err := s.Catalog.UpdateVideoMeta(ctx, existing.ID, patch); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			result.addIssue(ctx, file, IssueMetadata, err)
			return nil
		}
		if cache != nil {
			cache.mutatedFileIDs[entry.ID] = struct{}{}
			cache.advanceVersion(beforeVer, s.Catalog.CatalogVersion())
		}
		result.Updated++
	}
	if tagLookupOK {
		skipTagWrite := false
		if cache != nil && cache.tagSnap != nil {
			if _, mutated := cache.mutatedFileIDs[entry.ID]; !mutated && !patchSet {
				skipTagWrite = cache.tagSnap.AutoTagsUnchanged(s.Catalog.CatalogVersion(), existing.ID, assignments)
			}
		}
		if !skipTagWrite {
			beforeVer := s.Catalog.CatalogVersion()
			changed, err := s.Catalog.ReplaceAutoVideoTags(ctx, existing.ID, assignments)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				result.addIssue(ctx, file, IssueTags, err)
			} else if changed && cache != nil {
				cache.mutatedFileIDs[entry.ID] = struct{}{}
				cache.advanceVersion(beforeVer, s.Catalog.CatalogVersion())
			}
		}
	}

	source := &catalog.Video{
		ID: existing.ID, DriveID: s.Drive.ID(), ContentHash: hash, SampledSHA256: sampled,
		FileID: entry.ID, FileName: entry.Name, Title: displayTitle, Size: entry.Size,
		ParentID: file.ParentID, DirName: file.DirName,
		AncestorDirIDs:   append([]string(nil), file.AncestorDirIDs...),
		AncestorDirNames: append([]string(nil), file.AncestorDirNames...),
	}
	if patchSet && cache != nil {
		cache.dupSnap.MarkKeyDirty(source)
	}
	if !patchSet && cache != nil && cache.dupSnap.DefinitelyUnique(s.Catalog.CatalogVersion(), existing) {
		return ctx.Err()
	}
	duplicate, err := s.Catalog.FindScannedVideoDuplicate(ctx, source, result.Snapshot.SeenFileIDs)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result.addIssue(ctx, file, IssueDuplicate, err)
		return nil
	}
	if duplicate != nil {
		if err := s.Catalog.RecordScannedDuplicate(ctx, source, duplicate); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			result.addIssue(ctx, file, IssueDuplicate, err)
			return nil
		}
		result.Duplicates++
		return nil
	}
	return ctx.Err()
}

func (s *Scanner) insertNew(
	ctx context.Context,
	file File,
	id string,
	displayTitle string,
	assignments []catalog.TagAssignment,
	result *Result,
	cache *reconcileCache,
) error {
	entry := file.Entry
	if err := ctx.Err(); err != nil {
		return err
	}

	now := time.Now()
	video := &catalog.Video{
		ID:               id,
		DriveID:          s.Drive.ID(),
		FileID:           entry.ID,
		FileName:         entry.Name,
		ContentHash:      entry.Hash,
		SourceModTime:    catalog.FormatSourceModTime(entry.ModTime),
		ParentID:         file.ParentID,
		DirName:          file.DirName,
		AncestorDirIDs:   append([]string(nil), file.AncestorDirIDs...),
		AncestorDirNames: append([]string(nil), file.AncestorDirNames...),
		Title:            displayTitle,
		Ext:              strings.TrimPrefix(strings.ToLower(path.Ext(entry.Name)), "."),
		Size:             entry.Size,
		PreviewStatus:    "pending",
		PublishedAt:      now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	beforeVer := s.Catalog.CatalogVersion()
	inserted, err := s.Catalog.InsertScannedVideo(ctx, video, result.Snapshot.SeenFileIDs)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result.addIssue(ctx, file, IssueUpsert, err)
		return nil
	}
	if !inserted {
		result.Duplicates++
		return nil
	}
	if cache != nil {
		cache.mutatedFileIDs[entry.ID] = struct{}{}
		cache.dupSnap.MarkKeyDirty(video)
		cache.advanceVersion(beforeVer, s.Catalog.CatalogVersion())
	}
	if len(assignments) > 0 {
		beforeTagVer := s.Catalog.CatalogVersion()
		changed, err := s.Catalog.ReplaceAutoVideoTags(ctx, video.ID, assignments)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			result.addIssue(ctx, file, IssueTags, err)
		} else {
			if changed && cache != nil {
				cache.advanceVersion(beforeTagVer, s.Catalog.CatalogVersion())
			}
			video.Tags = assignmentLabels(assignments)
		}
	}
	result.Stats.Added++
	result.NewVideos = append(result.NewVideos, video)
	if s.OnNewVideo != nil {
		s.OnNewVideo(video)
	}
	return ctx.Err()
}

func (r *Result) addIssue(ctx context.Context, file File, stage IssueStage, err error) {
	issue := Issue{
		Stage:  stage,
		DirID:  file.ParentID,
		FileID: file.Entry.ID,
		Name:   file.Entry.Name,
		Err:    err,
	}
	r.Issues = append(r.Issues, issue)
	r.Stats.Errors++
	applog.Error(ctx, "File reconciliation failed: "+file.Entry.Name, err, "component", applog.ComponentScan, "driveId", r.Snapshot.DriveID, "fileId", file.Entry.ID, "stage", string(stage))
}

func metadataPatchSet(patch catalog.VideoMetaPatch) bool {
	return patch.ResumeAfterInvalidSize || patch.ResetContent || patch.VerifyContent || patch.SourceModTime != "" || patch.ContentHash != "" || patch.FileName != "" || patch.ParentIDSet ||
		patch.DirNameSet || patch.AncestorDirIDsSet || patch.AncestorDirNamesSet || patch.TitleSet
}

func assignmentLabels(assignments []catalog.TagAssignment) []string {
	labels := make([]string, 0, len(assignments))
	for _, assignment := range assignments {
		labels = append(labels, assignment.Label)
	}
	return labels
}

func videoIDFilePart(fileID string) string {
	return videoid.FilePart(fileID)
}
