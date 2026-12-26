package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// A and alias share one file; A/B match by hash, B/C by sampled fingerprint,
// C/D by filename+size. E has an unrelated file.
func seedDeletionGroupCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat, _ := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "A", DriveID: "one", FileID: "shared", ContentHash: "ab", FileName: "a.mp4", Size: 10},
		&Video{ID: "alias", DriveID: "one", FileID: "shared", FileName: "alias.mp4", Size: 10},
		&Video{ID: "B", DriveID: "two", FileID: "shared", ContentHash: "ab", SampledSHA256: "s2:bc", FileName: "b.mp4", Size: 10},
		&Video{ID: "C", DriveID: "two", FileID: "c", SampledSHA256: "s2:bc", FileName: "same.mp4", Size: 10},
		&Video{ID: "D", DriveID: "two", FileID: "d", FileName: "same.mp4", Size: 10},
		&Video{ID: "E", DriveID: "two", FileID: "e", FileName: "same.mp4", Size: 11},
	)
	return cat
}

func findDeletedVideo(t *testing.T, cat *Catalog, id string) *DeletedVideo {
	t.Helper()
	items, _, err := cat.ListDeletedVideos(context.Background(), ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ID == id {
			return item
		}
	}
	return nil
}

func TestRecordOnlyAndPhysicalVideoDeletionGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Record-only deletion tombstones the full duplicate group while keeping E.
	cat := seedDeletionGroupCatalog(t)
	if err := cat.DeleteVideoGroup(ctx, "alias", VideoDeletionOptions{}, time.Now().Add(time.Minute), nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "alias", "B", "C", "D"} {
		if _, err := cat.GetVideo(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s remained: %v", id, err)
		}
		if ok, err := cat.IsVideoDeleted(ctx, id); err != nil || !ok {
			t.Fatalf("%s tombstone: %t %v", id, ok, err)
		}
	}
	if _, err := cat.GetVideo(ctx, "E"); err != nil {
		t.Fatal(err)
	}

	// Physical deletion respects IncludeDuplicates=false vs true.
	for _, all := range []bool{false, true} {
		t.Run(map[bool]string{false: "selected", true: "all"}[all], func(t *testing.T) {
			cat := seedDeletionGroupCatalog(t)
			var calls []string
			remove := func(_ context.Context, v *Video, _ bool) error {
				calls = append(calls, v.DriveID+"/"+v.FileID)
				return nil
			}
			preview, err := cat.PreviewVideoDeletion(ctx, "A")
			if err != nil || len(preview.Sources) != 4 || !preview.RequiresConfirmation || preview.GroupRevision == "" {
				t.Fatalf("preview=%+v err=%v", preview, err)
			}
			opts := VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &all, GroupRevision: preview.GroupRevision}
			if err := cat.DeleteVideoGroup(ctx, "A", opts, time.Time{}, remove, nil); err != nil {
				t.Fatal(err)
			}
			want := []string{"one/shared"}
			if all {
				want = []string{"two/d", "two/c", "two/shared", "one/shared"}
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("provider calls=%v, want %v", calls, want)
			}
			for _, id := range []string{"A", "alias", "B", "C", "D", "E"} {
				_, err := cat.GetVideo(ctx, id)
				deleted := id == "A" || id == "alias" || (all && id != "E")
				if (deleted && !errors.Is(err, sql.ErrNoRows)) || (!deleted && err != nil) {
					t.Fatalf("%s deleted=%t err=%v", id, deleted, err)
				}
			}
		})
	}

	// Shared file alone requires no choice and blocks competing mutations while provider runs.
	t.Run("shared file reservation", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		seedTestVideos(t, cat,
			&Video{ID: "a", DriveID: "one", FileID: "file"},
			&Video{ID: "b", DriveID: "one", FileID: "file"},
		)
		calls := 0
		err := cat.DeleteVideoGroup(ctx, "a", VideoDeletionOptions{DeleteSource: true}, time.Time{}, func(ctx context.Context, _ *Video, _ bool) error {
			calls++
			if err := cat.DeleteVideo(ctx, "b"); err == nil {
				t.Fatal("deleted reserved owner")
			}
			if err := cat.UpsertVideo(ctx, &Video{ID: "c", DriveID: "one", FileID: "file"}); err == nil {
				t.Fatal("bound reserved file")
			}
			return cat.SetSetting(ctx, "unrelated", "value")
		}, nil)
		if err != nil || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		for _, id := range []string{"a", "b"} {
			if _, err := cat.GetVideo(ctx, id); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s remained: %v", id, err)
			}
		}
	})
}

func TestDeletionGroupStaleChoiceAndPartialRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := seedDeletionGroupCatalog(t)
	preview, err := cat.PreviewVideoDeletion(ctx, "A")
	if err != nil {
		t.Fatal(err)
	}
	all := true
	opts := VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &all, GroupRevision: preview.GroupRevision}
	seedTestVideos(t, cat, &Video{ID: "new", DriveID: "three", FileID: "new", ContentHash: "ab"})
	if err := cat.DeleteVideoGroup(ctx, "A", opts, time.Time{}, nil, nil); !errors.Is(err, ErrDeletionScopeChanged) {
		t.Fatalf("stale preview err=%v, want ErrDeletionScopeChanged", err)
	}

	preview, err = cat.PreviewVideoDeletion(ctx, "A")
	if err != nil || preview.GroupRevision == opts.GroupRevision {
		t.Fatalf("new preview=%+v err=%v", preview, err)
	}
	opts.GroupRevision = preview.GroupRevision
	var calls []string
	fail := true
	remove := func(_ context.Context, v *Video, _ bool) error {
		if fail && v.ID == "C" {
			return errors.New("offline")
		}
		calls = append(calls, v.ID)
		return nil
	}
	if err := cat.DeleteVideoGroup(ctx, "A", opts, time.Time{}, remove, nil); err == nil {
		t.Fatal("expected provider failure")
	}
	if _, err := cat.GetVideo(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.GetVideo(ctx, "D"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("already removed D remained: %v", err)
	}

	fail = false
	preview, _ = cat.PreviewVideoDeletion(ctx, "A")
	opts.GroupRevision = preview.GroupRevision
	if err := cat.DeleteVideoGroup(ctx, "A", opts, time.Time{}, remove, nil); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range calls {
		if seen[id] {
			t.Fatalf("removed %s twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 5 {
		t.Fatalf("removed %v, want 5 distinct sources", calls)
	}
}

func TestDeletionIncludesMergedScanSkippedAndBlocksContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Merged and scan-skipped copies are included in deletion and marked source-deleted when physical.
	for _, physical := range []bool{false, true} {
		t.Run(map[bool]string{false: "blacklist", true: "physical"}[physical], func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			seedTestVideos(t, cat,
				&Video{ID: "root", DriveID: "one", FileID: "root-file", FileName: "root.mp4", ContentHash: "hash", Size: 100},
				&Video{ID: "retired", DriveID: "two", FileID: "retired-file", FileName: "other.mp4", Size: 90},
			)
			if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "retired", CanonicalVideoID: "root"}}); err != nil {
				t.Fatal(err)
			}
			skipped := &Video{ID: "skipped", DriveID: "three", FileID: "skipped-file", FileName: "skip.mp4", ContentHash: "hash", Size: 100}
			if admitScanned(t, cat, skipped) {
				t.Fatal("duplicate scan copy unexpectedly admitted")
			}
			var history []string
			remove := func(_ context.Context, v *Video, historical bool) error {
				if historical {
					history = append(history, v.ID)
				}
				return nil
			}
			preview, _ := cat.PreviewVideoDeletion(ctx, "root")
			opts := VideoDeletionOptions{DeleteSource: physical, IncludeDuplicates: &physical, GroupRevision: preview.GroupRevision}
			if err := cat.DeleteVideoGroup(ctx, "root", opts, time.Time{}, remove, nil); err != nil {
				t.Fatal(err)
			}
			if physical && !slices.Equal(history, []string{"skipped", "retired"}) {
				t.Fatalf("historical removed = %v", history)
			}
			for _, id := range []string{"root", "retired", "skipped"} {
				if entry := findDeletedVideo(t, cat, id); entry == nil || entry.SourceDeleted != physical {
					t.Fatalf("tombstone %s = %+v", id, entry)
				}
			}
		})
	}

	// Removing all group sources keeps content blocked, permits reused file_id with new content, and lifts on restore.
	t.Run("content block and reuse", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		seedTestVideos(t, cat,
			&Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "hash", SampledSHA256: "s2:s", FileName: "a.mp4", Size: 10},
			&Video{ID: "B", DriveID: "two", FileID: "b", SampledSHA256: "s2:s", FileName: "b.mp4", Size: 10},
		)
		preview, _ := cat.PreviewVideoDeletion(ctx, "A")
		all := true
		if err := cat.DeleteVideoGroup(ctx, "A", VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &all, GroupRevision: preview.GroupRevision}, time.Time{}, func(context.Context, *Video, bool) error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		if entry := findDeletedVideo(t, cat, "A"); entry == nil || !entry.SourceDeleted || entry.RestorePolicy != DeletedVideoRestorePolicyScan {
			t.Fatalf("entry A=%+v", entry)
		}
		if admitScanned(t, cat, &Video{ID: "N", DriveID: "three", FileID: "n", ContentHash: "hash", FileName: "n.mp4", Size: 10}) {
			t.Fatal("copy of removed content admitted")
		}
		reused := &Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "other", FileName: "other.mp4", Size: 20}
		if !admitScanned(t, cat, reused) || reused.ID == "A" {
			t.Fatalf("reused file ID admitted as %q", reused.ID)
		}
		if err := cat.RemoveDeletedVideo(ctx, "A"); err != nil {
			t.Fatal(err)
		}
		if !admitScanned(t, cat, &Video{ID: "M", DriveID: "three", FileID: "m", ContentHash: "hash", FileName: "m.mp4", Size: 10}) {
			t.Fatal("released content stayed blocked")
		}
	})
}

func TestBlacklistListFilterRemoveAndSourceDeletionQueue(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	if err := cat.UpsertDrive(ctx, &Drive{ID: "crawler-a", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"}); err != nil {
		t.Fatal(err)
	}
	seedTestVideos(t, cat,
		&Video{ID: "d1", DriveID: "drive", FileID: "f-d1", ParentID: "p1", FileName: "movie-alpha.avi", Size: 100},
		&Video{ID: "d2", DriveID: "archive", FileID: "f-d2", FileName: "clip-gamma.wmv", Size: 200},
		&Video{ID: "scriptcrawler-crawler-a-source-1", DriveID: "crawler-a", FileID: "source-1.mp4", FileName: "source-1.mp4", Size: 123},
	)
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "source-1", "imported", "scriptcrawler-crawler-a-source-1", "sampled", 123); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"d1", "d2", "scriptcrawler-crawler-a-source-1"} {
		if err := cat.DeleteVideoWithTombstoneOptions(ctx, id, DeleteVideoTombstoneOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// Filtering by keyword & drive, removing, and counts.
	if items, total, err := cat.ListDeletedVideos(ctx, ListParams{Keyword: "movie", Page: 1, PageSize: 20}); err != nil || total != 1 || items[0].ID != "d1" {
		t.Fatalf("keyword filter = %v total=%d err=%v", items, total, err)
	}
	if items, total, err := cat.ListDeletedVideos(ctx, ListParams{DriveID: "archive", Page: 1, PageSize: 20}); err != nil || total != 1 || items[0].ID != "d2" {
		t.Fatalf("drive filter = %v total=%d err=%v", items, total, err)
	}
	if err := cat.RemoveDeletedVideo(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
	if err := cat.RemoveDeletedVideo(ctx, "missing"); err == nil {
		t.Fatal("removing missing tombstone should fail")
	}

	// Pending source deletion queue & RecordSourceDeleted (including crawler seen preservation).
	if count, err := cat.CountDeletedVideosPendingSourceDeletion(ctx); err != nil || count != 2 {
		t.Fatalf("pending count = %d err=%v, want 2", count, err)
	}
	if byIDs, err := cat.ListDeletedVideosPendingSourceDeletionByIDs(ctx, []string{"missing", "d1", "d1"}); err != nil || len(byIDs) != 1 || byIDs[0].ParentID != "p1" {
		t.Fatalf("pending by IDs = %+v err=%v", byIDs, err)
	}
	if err := cat.RecordSourceDeleted(ctx, &Video{DriveID: "drive", FileID: "f-d1"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.RecordSourceDeleted(ctx, &Video{DriveID: "crawler-a", FileID: "source-1.mp4"}); err != nil {
		t.Fatal(err)
	}
	if count, err := cat.CountDeletedVideosPendingSourceDeletion(ctx); err != nil || count != 0 {
		t.Fatalf("pending after RecordSourceDeleted = %d err=%v", count, err)
	}
	if entry := findDeletedVideo(t, cat, "d1"); entry == nil || !entry.SourceDeleted {
		t.Fatalf("d1 tombstone = %+v, want SourceDeleted", entry)
	}
	if seen, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "crawler-a"); err != nil || !slices.Equal(seen, []string{"source-1"}) {
		t.Fatalf("crawler seen lost after RecordSourceDeleted: %v err=%v", seen, err)
	}
}

func TestBlacklistRestorePolicies(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	if err := cat.UpsertDrive(ctx, &Drive{ID: "crawler-a", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"}); err != nil {
		t.Fatal(err)
	}
	crawlerID := "scriptcrawler-crawler-a-source-1"
	seedTestVideos(t, cat,
		&Video{ID: "remote-v", DriveID: "remote", FileID: "remote-file", Size: 123},
		&Video{ID: crawlerID, DriveID: "crawler-a", FileID: "source-1.mp4", Size: 123},
		&Video{ID: "upload-v", DriveID: "local-upload", FileID: "upload-file", Size: 123},
	)
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "source-1", "imported", crawlerID, "sampled", 123); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"remote-v", crawlerID, "upload-v"} {
		if err := cat.DeleteVideoWithTombstoneOptions(ctx, id, DeleteVideoTombstoneOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	if got := findDeletedVideo(t, cat, "remote-v").RestorePolicy; got != DeletedVideoRestorePolicyScan {
		t.Fatalf("remote policy = %q, want scan", got)
	}
	if err := cat.RemoveDeletedVideo(ctx, "remote-v"); err != nil {
		t.Fatal(err)
	}

	if got := findDeletedVideo(t, cat, crawlerID).RestorePolicy; got != DeletedVideoRestorePolicyCrawler {
		t.Fatalf("crawler policy = %q, want crawler", got)
	}
	if err := cat.RemoveDeletedVideo(ctx, crawlerID); err != nil {
		t.Fatal(err)
	}
	if del, _ := cat.IsVideoDeleted(ctx, crawlerID); !del {
		t.Fatal("crawler restore request must retain internal tombstone")
	}
	if reqs, err := cat.ListCrawlerRestoreRequests(ctx, "crawler-a"); err != nil || len(reqs) != 1 {
		t.Fatalf("crawler restore requests = %+v err=%v", reqs, err)
	}

	if got := findDeletedVideo(t, cat, "upload-v").RestorePolicy; got != DeletedVideoRestorePolicyDirect {
		t.Fatalf("local upload policy = %q, want direct", got)
	}
	if err := cat.RemoveDeletedVideo(ctx, "upload-v"); !errors.Is(err, ErrDeletedVideoSourceCheckRequired) {
		t.Fatalf("unchecked direct restore err = %v, want ErrDeletedVideoSourceCheckRequired", err)
	}
}

func TestDirectRestoreLosslessFallbackMissingTagsAndSourceChange(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()

	// Lossless direct restore preserves user metadata, directory names, skips deleted tags, resets derived assets.
	seedTestVideos(t, cat, &Video{
		ID: "rich", DriveID: "local-upload", FileID: "rich.mp4", FileName: "rich.mp4",
		DirName: "2026", AncestorDirNames: []string{"旅行", "2026"},
		Title: "用户标题", Author: "上传者", Tags: []string{"保留标签", "已删除标签"},
		DurationSeconds: 42, Size: 4096, Ext: "mp4",
		ThumbnailURL: "/p/thumb/rich", PreviewLocal: "/data/previews/rich.mp4", PreviewStatus: "ready",
		Views: 7, Likes: 3, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	})
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "rich", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	deletedTag := mustTag(t, ctx, cat, "已删除标签")
	if _, err := cat.DeleteTag(ctx, deletedTag.ID); err != nil {
		t.Fatal(err)
	}
	res, err := cat.RestoreDeletedVideo(ctx, "rich", func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: 4096, ModTime: now}, nil
	})
	if err != nil || res.RestorePolicy != DeletedVideoRestorePolicyDirect || res.Video == nil {
		t.Fatalf("direct restore = %+v err=%v", res, err)
	}
	got := loadStoredVideo(t, cat, "rich")
	if got.Title != "用户标题" || got.Author != "上传者" || got.DurationSeconds != 42 ||
		!slices.Equal(got.Tags, []string{"保留标签"}) || !slices.Equal(got.AncestorDirNames, []string{"旅行", "2026"}) ||
		got.ThumbnailURL != "" || got.PreviewLocal != "" || got.PreviewStatus != "pending" {
		t.Fatalf("restored video = %+v", got)
	}
	if _, found, _ := cat.LookupTagLabel(ctx, "已删除标签"); found {
		t.Fatal("deleted tag was recreated on restore")
	}

	// Missing restore_payload falls back cleanly to filename and size.
	seedTestVideos(t, cat, &Video{ID: "no-payload", DriveID: "local-upload", FileID: "legacy.mp4", FileName: "我的视频.mp4", Title: "旧标题", Size: 512})
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "no-payload", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	execSQL(t, cat, `UPDATE deleted_videos SET restore_payload = '' WHERE id = 'no-payload'`)
	if _, err := cat.RestoreDeletedVideo(ctx, "no-payload", func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: 512, ModTime: now.Add(-time.Hour)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if fb := loadStoredVideo(t, cat, "no-payload"); fb.Title != "我的视频" || fb.Size != 512 || fb.PublishedAt.IsZero() {
		t.Fatalf("fallback restore = %+v", fb)
	}

	// Automatic tag provenance preserved without locking manual tags.
	seedTestVideos(t, cat, &Video{ID: "auto-prov", DriveID: "local-upload", FileID: "auto.mp4", FileName: "auto.mp4", Size: 1024})
	if _, err := cat.db.ExecContext(ctx, `INSERT INTO tags (label, match_rules, source, origin, created_at, updated_at) VALUES ('自动标签', '{}', 'generated', '', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	autoTag := mustTag(t, ctx, cat, "自动标签")
	if _, _, err := cat.upsertVideoTagAssignment(ctx, "auto-prov", autoTag.ID, "auto", "标题:自动标签"); err != nil {
		t.Fatal(err)
	}
	if err := cat.syncVideoTagsJSON(ctx, "auto-prov", false); err != nil {
		t.Fatal(err)
	}
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "auto-prov", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.RestoreDeletedVideo(ctx, "auto-prov", func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: 1024, ModTime: now}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if meta, err := cat.ListVideoTagMetadata(ctx, []string{"auto-prov"}); err != nil || cat.hasManualTags(ctx, "auto-prov") || meta["auto-prov"]["自动标签"].Source != "auto" {
		t.Fatalf("auto provenance lost: manual=%v meta=%+v err=%v", cat.hasManualTags(ctx, "auto-prov"), meta, err)
	}

	// Changed size or modtime invalidates hashes and fingerprints.
	seedTestVideos(t, cat, &Video{ID: "replaced", DriveID: "local-upload", FileID: "rep.mp4", Size: 100, ContentHash: "old-h", SampledSHA256: "old-s", FingerprintStatus: "ready"})
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "replaced", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.RestoreDeletedVideo(ctx, "replaced", func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: 200, ModTime: now.Add(time.Minute)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if rep := loadStoredVideo(t, cat, "replaced"); rep.Size != 200 || rep.ContentHash != "" || rep.SampledSHA256 != "" || rep.FingerprintStatus != "pending" {
		t.Fatalf("changed source not invalidated: %+v", rep)
	}
}

func TestDirectRestoreAtomicRollbackAndLegacyPartialFinish(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()

	// Tombstone delete failure rolls back video insertion atomically.
	seedTestVideos(t, cat, &Video{ID: "atomic", DriveID: "local-upload", FileID: "atomic.mp4", Size: 2048})
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "atomic", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	execSQL(t, cat, `CREATE TRIGGER fail_direct_restore BEFORE DELETE ON deleted_videos
WHEN OLD.id = 'atomic' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if _, err := cat.RestoreDeletedVideo(ctx, "atomic", func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: 2048, ModTime: now}, nil
	}); err == nil {
		t.Fatal("expected rollback")
	}
	if _, err := cat.GetVideo(ctx, "atomic"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("video escaped failed restore: %v", err)
	}
	if del, _ := cat.IsVideoDeleted(ctx, "atomic"); !del {
		t.Fatal("tombstone lost after failed restore")
	}

	// Retrying a legacy partial restore preserves existing edits, shares, and reactions.
	orig := &Video{ID: "partial", DriveID: "local-upload", FileID: "partial.mp4", Title: "Before", Size: 2048}
	seedTestVideos(t, cat, orig)
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, orig.ID, DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	edited := *orig
	edited.Title, edited.Views, edited.Likes = "Edited after partial", 17, 3
	seedTestVideos(t, cat, &edited)
	execSQL(t, cat,
		`INSERT INTO video_shares (id, token_hash, video_id, created_at) VALUES ('ps', 'pt', 'partial', 1)`,
		`INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at) VALUES ('partial', 'pv', 'like', 1, 1)`,
	)
	res, err := cat.RestoreDeletedVideo(ctx, orig.ID, func(string, string) (DeletedVideoSourceInfo, error) {
		return DeletedVideoSourceInfo{Size: orig.Size, ModTime: now}, nil
	})
	if err != nil || res.Video == nil || res.Video.Title != edited.Title || res.Video.Views != 17 {
		t.Fatalf("partial restore = %+v err=%v", res, err)
	}
	if del, _ := cat.IsVideoDeleted(ctx, orig.ID); del {
		t.Fatal("partial tombstone not cleared")
	}
	var shares int
	if err := cat.db.QueryRow(`SELECT COUNT(*) FROM video_shares WHERE video_id = 'partial'`).Scan(&shares); err != nil || shares != 1 {
		t.Fatalf("shares lost: %d err=%v", shares, err)
	}
}

func TestCompleteCrawlerRestoreLifecycleMismatchAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) Atomic rollback on tombstone cleanup failure leaves video, tags, and seen source untouched.
	t.Run("rollback", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		_ = cat.UpsertDrive(ctx, &Drive{ID: "crawler-r", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"})
		v := &Video{ID: "scriptcrawler-crawler-r-source-1", DriveID: "crawler-r", FileID: "r.mp4", FileName: "r.mp4", Size: 1024, SampledSHA256: "s2:before", Tags: []string{"kept"}}
		seedTestVideos(t, cat, v)
		_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", v.DriveID, "source-1", "imported", v.ID, "s2:before", v.Size)
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, DeleteVideoTombstoneOptions{})
		_ = cat.RemoveDeletedVideo(ctx, v.ID)
		execSQL(t, cat, `CREATE TRIGGER reject_cr BEFORE DELETE ON deleted_videos WHEN OLD.restore_requested = 1 BEGIN SELECT RAISE(ABORT, 'injected'); END`)

		v.SampledSHA256 = "s2:after"
		if err := cat.CompleteCrawlerRestore(ctx, v, "source-1"); err == nil {
			t.Fatal("expected restore failure")
		}
		if _, err := cat.GetVideo(ctx, v.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("video escaped failed restore: %v", err)
		}
		var fp string
		if err := cat.db.QueryRow(`SELECT sampled_sha256 FROM crawler_seen_sources WHERE drive_id = ? AND source_id = 'source-1'`, v.DriveID).Scan(&fp); err != nil || fp != "s2:before" {
			t.Fatalf("seen fingerprint changed: %q err=%v", fp, err)
		}
	})

	// 2) Tagless restore matches current rules inside the same tx, respecting manual empty lock.
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "tagless auto", true: "tagless manual"}[manual], func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			_ = cat.UpsertDrive(ctx, &Drive{ID: "crawler-t", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"})
			v := &Video{ID: "scriptcrawler-crawler-t-source-1", DriveID: "crawler-t", FileID: "r.mp4", FileName: "r.mp4", Title: "travel clip", Size: 100}
			seedTestVideos(t, cat, v)
			if manual {
				_ = cat.SetManualVideoTags(ctx, v.ID, nil)
			}
			_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, DeleteVideoTombstoneOptions{})
			_, _ = cat.Matcher(ctx)
			if _, err := cat.CreateTagAndClassify(ctx, "travel", "user"); err != nil {
				t.Fatal(err)
			}
			_ = cat.RemoveDeletedVideo(ctx, v.ID)
			cat.db.SetMaxOpenConns(1)
			if err := cat.CompleteCrawlerRestore(ctx, v, "source-1"); err != nil {
				t.Fatal(err)
			}
			saved := loadStoredVideo(t, cat, v.ID)
			want := []string{"travel"}
			if manual {
				want = nil
			}
			if !slices.Equal(saved.Tags, want) || cat.hasManualTags(ctx, v.ID) != manual {
				t.Fatalf("tags=%v manual=%v, want %v/%v", saved.Tags, cat.hasManualTags(ctx, v.ID), want, manual)
			}
		})
	}

	// 3) Preserves existing edits/manual tags on partial row while invalidating derived assets if source changed.
	t.Run("preserves existing row", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		_ = cat.UpsertDrive(ctx, &Drive{ID: "crawler-p", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"})
		_, _ = cat.EnsureTag(ctx, "manual-choice", "user")
		orig := &Video{ID: "scriptcrawler-crawler-p-source-1", DriveID: "crawler-p", FileID: "r.mp4", Size: 100, SampledSHA256: "s2:old"}
		seedTestVideos(t, cat, orig)
		_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", orig.DriveID, "source-1", "imported", orig.ID, orig.SampledSHA256, orig.Size)
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, orig.ID, DeleteVideoTombstoneOptions{})
		_ = cat.RemoveDeletedVideo(ctx, orig.ID)

		partial := *orig
		partial.Title, partial.ThumbnailURL, partial.PreviewStatus = "Edited", "/p/thumb/x", "ready"
		seedTestVideos(t, cat, &partial)
		_ = cat.SetManualVideoTags(ctx, orig.ID, []string{"manual-choice"})

		verified := *orig
		verified.Size, verified.SampledSHA256 = 200, ""
		if err := cat.CompleteCrawlerRestore(ctx, &verified, "source-1"); err != nil {
			t.Fatal(err)
		}
		saved := loadStoredVideo(t, cat, orig.ID)
		if saved.Title != "Edited" || !slices.Equal(saved.Tags, []string{"manual-choice"}) || saved.Size != 200 || saved.ThumbnailURL != "" || saved.PreviewStatus != "pending" {
			t.Fatalf("existing row restore = %+v", saved)
		}
	})

	// 4) Rejects mismatched verified source without clearing tombstone.
	t.Run("rejects mismatched source", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		_ = cat.UpsertDrive(ctx, &Drive{ID: "crawler-m", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"})
		v := &Video{ID: "scriptcrawler-crawler-m-source-1", DriveID: "crawler-m", FileID: "r.mp4", Size: 100}
		seedTestVideos(t, cat, v)
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, DeleteVideoTombstoneOptions{})
		_ = cat.RemoveDeletedVideo(ctx, v.ID)

		wrong := *v
		wrong.FileID = "other.mp4"
		if err := cat.CompleteCrawlerRestore(ctx, &wrong, "source-1"); !errors.Is(err, ErrDeletedVideoNotRestorable) {
			t.Fatalf("mismatched restore err = %v, want ErrDeletedVideoNotRestorable", err)
		}
		if del, _ := cat.IsVideoDeleted(ctx, v.ID); !del {
			t.Fatal("mismatched restore lost tombstone")
		}
	})
}

func TestDeletedVideoAssetUndoGracePeriodCleanupAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Grace-period undo preserves assets across source kinds and skips deleted tags.
	for _, src := range []struct{ id, kind string }{
		{"drive", "webdav"}, {"crawler", "scriptcrawler"}, {"local-upload", "localupload"}, {TelegramLocalDriveID, "telegramstorage"},
	} {
		t.Run("undo/"+src.kind, func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			_ = cat.UpsertDrive(ctx, &Drive{ID: src.id, Kind: src.kind, Name: src.id, Status: "ok"})
			now := time.Now().Truncate(time.Millisecond)
			video := &Video{
				ID: "undo-video", DriveID: src.id, FileID: "retained.mp4", FileName: "retained.mp4",
				Title: "Orig", Size: 4096, DurationSeconds: 42, SampledSHA256: "s2:orig", FingerprintStatus: "ready",
				ThumbnailURL: "/p/thumb/undo-video", ThumbnailUpdatedAt: now,
				PreviewLocal: "undo-video.mp4", PreviewStatus: "ready", PreviewUpdatedAt: now,
				Views: 7, Likes: 3, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
			}
			seedTestVideos(t, cat, video)
			for _, label := range []string{"surviving", "removed"} {
				_, _ = cat.ensureTag(ctx, label, "user")
			}
			_ = cat.SetManualVideoTags(ctx, video.ID, []string{"surviving", "removed"})
			_ = cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, DeleteVideoTombstoneOptions{AssetCleanupAfter: now.Add(3 * time.Minute)})
			execSQL(t, cat, `DELETE FROM tags WHERE label = 'removed'`)

			res, err := cat.RestoreDeletedVideo(ctx, video.ID, func(string, string) (DeletedVideoSourceInfo, error) {
				t.Fatal("grace-period undo should not inspect provider")
				return DeletedVideoSourceInfo{}, nil
			})
			if err != nil || res.Video == nil {
				t.Fatalf("undo = %+v err=%v", res, err)
			}
			r := res.Video
			if r.ThumbnailURL != video.ThumbnailURL || r.PreviewLocal != video.PreviewLocal || !r.PreviewUpdatedAt.Equal(now) ||
				!slices.Equal(r.Tags, []string{"surviving"}) || !cat.hasManualTags(ctx, video.ID) {
				t.Fatalf("undo lost assets/tags: %+v", r)
			}
			if err := cat.CleanupDeletedVideoAssets(ctx, video.ID, now.Add(time.Hour), false, func(*Video) error {
				t.Fatal("canceled cleanup ran after undo")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	// Cleanup deadline persists across reopen, retries on failure, and blocks restore once expired.
	t.Run("cleanup deadline retry and expiry gate", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "catalog.db")
		cat := openTestCatalogAt(t, dbPath)
		now := time.Now()
		deadline := now.Add(3 * time.Minute).Truncate(time.Millisecond)
		seedTestVideos(t, cat, &Video{ID: "cleanup-v", DriveID: "drive", PreviewLocal: "custom.mp4"})
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, "cleanup-v", DeleteVideoTombstoneOptions{AssetCleanupAfter: deadline})

		fail := errors.New("disk busy")
		calls := 0
		remove := func(v *Video) error { calls++; return fail }
		if err := cat.CleanupDeletedVideoAssets(ctx, "cleanup-v", deadline.Add(-time.Millisecond), false, remove); err != nil || calls != 0 {
			t.Fatalf("early cleanup calls=%d err=%v", calls, err)
		}
		if err := cat.CleanupDeletedVideoAssets(ctx, "cleanup-v", deadline, false, remove); !errors.Is(err, fail) || calls != 1 {
			t.Fatalf("failed cleanup calls=%d err=%v", calls, err)
		}
		_ = cat.Close()

		cat = openTestCatalogAt(t, dbPath)
		if ids, err := cat.ListExpiredDeletedVideoAssets(ctx, deadline, 10); err != nil || !slices.Equal(ids, []string{"cleanup-v"}) {
			t.Fatalf("pending after reopen = %v err=%v", ids, err)
		}
		fail = nil
		if err := cat.CleanupDeletedVideoAssets(ctx, "cleanup-v", deadline, false, remove); err != nil || calls != 2 {
			t.Fatalf("retry cleanup calls=%d err=%v", calls, err)
		}
		if del, _ := cat.IsVideoDeleted(ctx, "cleanup-v"); !del {
			t.Fatal("cleanup removed blacklist entry")
		}

		// Expired deletion refuses restore until cleanup runs.
		seedTestVideos(t, cat, &Video{ID: "expired-v", DriveID: "drive"})
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, "expired-v", DeleteVideoTombstoneOptions{AssetCleanupAfter: now.Add(-time.Second)})
		if _, err := cat.RestoreDeletedVideo(ctx, "expired-v", nil); !errors.Is(err, ErrDeletedVideoAssetCleanupRequired) {
			t.Fatalf("restore expired err=%v, want ErrDeletedVideoAssetCleanupRequired", err)
		}
		_ = cat.CleanupDeletedVideoAssets(ctx, "expired-v", now, false, func(*Video) error { return nil })
		if _, err := cat.RestoreDeletedVideo(ctx, "expired-v", nil); err != nil {
			t.Fatalf("restore after cleanup: %v", err)
		}
	})

	// Failed undo rolls back cleanup cancellation atomically.
	t.Run("undo rollback preserves cleanup plan", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		now := time.Now()
		deadline := now.Add(3 * time.Minute)
		seedTestVideos(t, cat, &Video{ID: "atomic-undo", DriveID: "drive"})
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, "atomic-undo", DeleteVideoTombstoneOptions{AssetCleanupAfter: deadline})
		execSQL(t, cat, `CREATE TRIGGER reject_undo BEFORE DELETE ON deleted_videos BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		if _, err := cat.RestoreDeletedVideo(ctx, "atomic-undo", nil); err == nil {
			t.Fatal("undo unexpectedly succeeded")
		}
		if _, err := cat.GetVideo(ctx, "atomic-undo"); err == nil {
			t.Fatal("failed undo published video")
		}
		if ids, err := cat.ListExpiredDeletedVideoAssets(ctx, deadline, 10); err != nil || !slices.Equal(ids, []string{"atomic-undo"}) {
			t.Fatalf("failed undo lost cleanup plan: %v err=%v", ids, err)
		}
	})
}
