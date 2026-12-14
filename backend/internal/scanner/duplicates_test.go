package scanner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/localstorage"
)

func TestScanRecordsDuplicatesForNewAndExistingSources(t *testing.T) {
	for _, existing := range []bool{false, true} {
		outcome := map[bool]string{false: "skipped_import", true: "matched_existing"}[existing]
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			cat, path := openTestCatalog(t)
			must(t, cat.UpsertVideo(ctx, &catalog.Video{
				ID: "kept", DriveID: "other", FileID: "kept", FileName: "same.mp4", Title: "Kept", Size: 123, ContentHash: "shared",
				ParentID: "other-parent", DirName: "Originals", AncestorDirIDs: []string{"other-root", "other-parent"},
			}))
			if existing {
				must(t, cat.UpsertVideo(ctx, &catalog.Video{
					ID: "fake-drive-file", DriveID: "drive", FileID: "file", FileName: "same.mp4", Title: "same", Size: 123, ContentHash: "shared",
					ParentID: "old-parent", DirName: "Old", AncestorDirIDs: []string{"root", "old-parent"},
				}))
			}
			src := &fakeSource{entries: map[string][]drives.Entry{
				"root":     {{ID: "cat", Name: "Cat", IsDir: true}},
				"cat":      {{ID: "/lib/a|b", Name: "Clips", IsDir: true}},
				"/lib/a|b": {{ID: "file", Name: "same.mp4", Size: 123, Hash: "shared", ParentID: "stale-parent"}},
			}}
			sc := New(cat, src, []string{".mp4"}, nil, nil)
			for range 2 {
				if res, err := sc.Scan(ctx, "root"); err != nil || len(res.Issues) != 0 || res.Duplicates != 1 || res.Stats.Added != 0 {
					t.Fatalf("scan = %+v err=%v", res, err)
				}
			}
			db, err := sql.Open("sqlite", path)
			must(t, err)
			defer db.Close()
			var reason, gotOutcome, fileID, key, srcJSON string
			var count int
			must(t, db.QueryRow(`SELECT reason,outcome,file_id,occurrences,record_key,source_snapshot FROM duplicate_records`).Scan(&reason, &gotOutcome, &fileID, &count, &key, &srcJSON))
			var source catalog.Video
			must(t, json.Unmarshal([]byte(srcJSON), &source))
			if reason != "content_hash" || gotOutcome != outcome || fileID != "file" || count != 2 ||
				source.ParentID != "/lib/a|b" || source.DirName != "Clips" || !slices.Equal(source.AncestorDirIDs, []string{"root", "cat", "/lib/a|b"}) {
				t.Fatalf("record = %s/%s/%s occ=%d src=%+v", reason, gotOutcome, fileID, count, source)
			}
			for _, col := range []string{"canonical_snapshot", "matched_snapshot", "selected_snapshot"} {
				var raw string
				must(t, db.QueryRow(`SELECT `+col+` FROM duplicate_records`).Scan(&raw))
				var snap catalog.Video
				must(t, json.Unmarshal([]byte(raw), &snap))
				if snap.ParentID != "other-parent" || snap.DirName != "Originals" {
					t.Fatalf("%s lost location: %+v", col, snap)
				}
			}

			src.entries = map[string][]drives.Entry{"root": {{ID: "moved", Name: "Moved", IsDir: true}}, "moved": {{ID: "file", Name: "same.mp4", Size: 123, Hash: "shared"}}}
			for range 2 {
				if res, err := sc.Scan(ctx, "root"); err != nil || res.Duplicates != 1 {
					t.Fatalf("after move = %+v err=%v", res, err)
				}
			}
			var preserved, movedJSON string
			if err := db.QueryRow(`SELECT COUNT(*) FROM duplicate_records`).Scan(&count); err != nil || count != 2 {
				t.Fatalf("count after move = %d err=%v", count, err)
			}
			if err := db.QueryRow(`SELECT source_snapshot,occurrences FROM duplicate_records WHERE record_key=?`, key).Scan(&preserved, &count); err != nil || preserved != srcJSON || count != 2 {
				t.Fatalf("historical observation mutated: occ=%d err=%v", count, err)
			}
			if err := db.QueryRow(`SELECT source_snapshot,occurrences FROM duplicate_records WHERE record_key!=?`, key).Scan(&movedJSON, &count); err != nil || count != 2 {
				t.Fatalf("moved observation did not coalesce: occ=%d err=%v", count, err)
			}
			must(t, json.Unmarshal([]byte(movedJSON), &source))
			if source.ParentID != "moved" || source.DirName != "Moved" {
				t.Fatalf("moved observation stale: %+v", source)
			}
		})
	}
}

func TestRescanSameSizeLocalReplacement(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	root := t.TempDir()
	drive := localstorage.New(localstorage.Config{ID: "local", RootPath: root})
	sc := New(cat, drive, []string{".mp4"}, nil, nil)
	scan := func() Result {
		res, err := sc.Scan(ctx, drive.RootID())
		if err != nil || len(res.Issues) > 0 {
			t.Fatalf("scan = %v %v", res.Issues, err)
		}
		return res
	}
	path := filepath.Join(root, "clip.mp4")
	write := func(body string, stamp time.Time) {
		must(t, os.WriteFile(path, []byte(body), 0o600))
		must(t, os.Chtimes(path, stamp, stamp))
	}
	stamp := time.Unix(1700000000, 0)
	write("original", stamp)
	video := scan().NewVideos[0]
	_, err := cat.UpdateVideoFingerprintForSource(ctx, video, "old-sample", "ready", "")
	must(t, err)
	must(t, cat.UpdatePreviewForSource(ctx, video, "clip-preview.mp4", "ready"))
	if scan().Updated != 0 {
		t.Fatal("unchanged scan updated rows")
	}
	write("replaced", stamp.Add(time.Microsecond))
	scan()
	cur, err := cat.GetVideo(ctx, video.ID)
	must(t, err)
	if cur.SampledSHA256 != "" || cur.FingerprintStatus != "pending" || cur.PreviewLocal != "clip-preview.mp4" {
		t.Fatalf("timestamp change should await fingerprint verification: %+v", cur)
	}
	if _, err := cat.UpdateVideoFingerprintForSource(ctx, video, "late", "ready", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale fingerprint write succeeded: %v", err)
	}
	if replaced, err := cat.UpdateVideoFingerprintForSource(ctx, cur, "new-sample", "ready", ""); err != nil || !replaced {
		t.Fatalf("new fingerprint replaced=%v err=%v", replaced, err)
	}
	if cur, err := cat.GetVideo(ctx, video.ID); err != nil || cur.SampledSHA256 != "new-sample" || cur.PreviewLocal != "" || cur.PreviewStatus != "pending" {
		t.Fatalf("replacement retained old preview: %+v err=%v", cur, err)
	}
}

func TestRescanVerifiesTimestampOnlyChanges(t *testing.T) {
	for _, tc := range []struct {
		name, sampled, recomputed string
		wantReset, wantReplaced   bool
	}{
		{"same bytes keep assets", "sample", "sample", false, false},
		{"different bytes reset assets", "sample", "other", true, true},
		{"no fingerprint resets at scan", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cat, _ := openTestCatalog(t)
			must(t, cat.UpsertVideo(ctx, &catalog.Video{
				ID: "existing", DriveID: "drive", FileID: "file", FileName: "file.mp4", Size: 100,
				SourceModTime: catalog.FormatSourceModTime(time.Unix(100, 0)), SampledSHA256: tc.sampled,
				DurationSeconds: 180, ThumbnailURL: "/p/thumb/existing", PreviewStatus: "ready", PreviewLocal: "existing.mp4",
			}))
			_, err := New(cat, &fakeSource{flat: []drives.Entry{{ID: "file", Name: "file.mp4", Size: 100, ModTime: time.Unix(200, 0)}}}, []string{".mp4"}, nil, nil).Scan(ctx, "root")
			must(t, err)
			scanned, err := cat.GetVideo(ctx, "existing")
			must(t, err)
			if scanned.SampledSHA256 != "" || scanned.FingerprintStatus != "pending" {
				t.Fatalf("fingerprint not pending: %+v", scanned)
			}
			if tc.sampled != "" {
				if scanned.PreviewLocal != "existing.mp4" {
					t.Fatalf("assets discarded before verification: %+v", scanned)
				}
				if cands, _ := cat.ListVideoMaintenanceCandidates(ctx); len(cands) != 0 {
					t.Fatal("unverified row offered to maintenance")
				}
				if replaced, err := cat.UpdateVideoFingerprintForSource(ctx, scanned, tc.recomputed, "ready", ""); err != nil || replaced != tc.wantReplaced {
					t.Fatalf("replaced=%v err=%v, want %v", replaced, err, tc.wantReplaced)
				}
			}
			got, err := cat.GetVideo(ctx, "existing")
			must(t, err)
			reset := got.PreviewLocal == "" && got.PreviewStatus == "pending" && got.ThumbnailURL == "" && got.DurationSeconds == 0
			kept := got.PreviewLocal == "existing.mp4" && got.PreviewStatus == "ready" && got.DurationSeconds == 180
			if (tc.wantReset && !reset) || (!tc.wantReset && !kept) || got.SourceModTime != catalog.FormatSourceModTime(time.Unix(200, 0)) {
				t.Fatalf("post-verify = %+v, want reset=%v", got, tc.wantReset)
			}
			if tc.sampled != "" {
				if cands, _ := cat.ListVideoMaintenanceCandidates(ctx); len(cands) != 1 {
					t.Fatal("verified row missing from maintenance")
				}
			}
		})
	}
}

func TestRescanKeepsOnlyCurrentContentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		size           int64
		hash, wantHash string
		changed        bool
		modTime        time.Time
	}{
		{"new hash", 100, "UPDATED", "updated", true, time.Time{}},
		{"new size without hash", 101, "", "", true, time.Time{}},
		{"hash omitted unchanged", 100, "", "old", false, time.Time{}},
		{"hash case only", 100, "OLD", "old", false, time.Time{}},
		{"first timestamp baseline", 100, "", "old", false, time.Unix(100, 0)},
		{"same bytes confirmed by hash", 100, "old", "old", false, time.Unix(100, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cat, path := openTestCatalog(t)
			before := &catalog.Video{
				ID: "existing", DriveID: "drive", FileID: "file", FileName: "file.mp4", Size: 100, ContentHash: "old",
				SampledSHA256: "s2:sample", DurationSeconds: 180, ThumbnailURL: "/p/thumb/existing", PreviewStatus: "ready", PreviewLocal: "existing.mp4",
			}
			must(t, cat.UpsertVideo(ctx, before))
			must(t, cat.UpsertVideo(ctx, &catalog.Video{ID: "copy", DriveID: "other", FileID: "o", FileName: "d.mp4", Size: 100, SampledSHA256: "s2:sample"}))

			res, err := New(cat, &fakeSource{flat: []drives.Entry{{ID: "file", Name: "file.mp4", Size: tc.size, Hash: tc.hash, ModTime: tc.modTime}}}, []string{".mp4"}, nil, nil).Scan(ctx, "root")
			if err != nil || len(res.Issues) != 0 {
				t.Fatalf("scan = %+v err=%v", res, err)
			}
			got, err := cat.GetVideo(ctx, "existing")
			must(t, err)
			if got.ContentHash != tc.wantHash || got.Size != tc.size {
				t.Fatalf("size/hash = %d/%q", got.Size, got.ContentHash)
			}
			if tc.changed {
				if res.Duplicates != 0 || got.SampledSHA256 != "" || got.PreviewLocal != "" || got.DurationSeconds != 0 {
					t.Fatalf("stale evidence retained: %+v", got)
				}
				if _, err := cat.UpdateVideoFingerprintForSource(ctx, before, "late", "ready", ""); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("late fingerprint accepted: %v", err)
				}
				if err := cat.UpdatePreviewForSource(ctx, before, "late.mp4", "ready"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("late preview accepted: %v", err)
				}
				if _, err := cat.IncrementThumbnailFailuresForSource(ctx, before); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("late thumb failure accepted: %v", err)
				}
				return
			}
			if got.SampledSHA256 != "s2:sample" || got.PreviewStatus != "ready" || res.Duplicates != 1 {
				t.Fatalf("unchanged = dups:%d row:%+v", res.Duplicates, got)
			}
			db, err := sql.Open("sqlite", path)
			must(t, err)
			defer db.Close()
			var reason string
			if err := db.QueryRow("SELECT reason FROM duplicate_records").Scan(&reason); err != nil || reason != "sampled_sha256" {
				t.Fatalf("reason=%q err=%v", reason, err)
			}
		})
	}
}

func TestRescanKeepsTagsOnMatcherFailureAndClearsThemOnNoMatch(t *testing.T) {
	ctx := context.Background()
	cat, path := openTestCatalog(t)
	_, err := cat.EnsureTag(ctx, "example", "user")
	must(t, err)
	must(t, cat.UpsertVideo(ctx, &catalog.Video{ID: "existing", DriveID: "drive", FileID: "file", FileName: "example.mp4", Title: "example", Size: 100, ContentHash: "h"}))
	must(t, cat.UpsertVideo(ctx, &catalog.Video{ID: "other", DriveID: "other", FileID: "copy", Size: 100, ContentHash: "h"}))

	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	_, err = db.Exec("ALTER TABLE settings RENAME TO unavailable_settings")
	must(t, err)
	sc := New(cat, &fakeSource{flat: []drives.Entry{{ID: "file", Name: "renamed.mp4", Size: 100, Hash: "h"}}}, []string{".mp4"}, nil, nil)
	if first, err := sc.Scan(ctx, "root"); err != nil || len(first.Issues) != 1 || first.Issues[0].Stage != IssueTags || first.Duplicates != 1 {
		t.Fatalf("first scan = %+v err=%v", first, err)
	}
	if got, err := cat.GetVideo(ctx, "existing"); err != nil || !slices.Equal(got.Tags, []string{"example"}) {
		t.Fatalf("tags lost on matcher failure: %+v err=%v", got, err)
	}
	_, err = db.Exec("ALTER TABLE unavailable_settings RENAME TO settings")
	must(t, err)
	if second, err := sc.Scan(ctx, "root"); err != nil || len(second.Issues) != 0 || second.Duplicates != 1 {
		t.Fatalf("second scan = %+v err=%v", second, err)
	}
	if got, err := cat.GetVideo(ctx, "existing"); err != nil || len(got.Tags) != 0 {
		t.Fatalf("tags not cleared: %+v err=%v", got, err)
	}
}

func TestRescanReplacesHashBeforeAnotherFileCanMatchIt(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	src := &fakeSource{flat: []drives.Entry{{ID: "a", Name: "first.mp4", Size: 100, Hash: "first"}, {ID: "b", Name: "second.mp4", Size: 101}}}
	sc := New(cat, src, []string{".mp4"}, nil, nil)
	if res, err := sc.Scan(ctx, "root"); err != nil || res.Stats.Added != 2 {
		t.Fatalf("initial: %+v %v", res, err)
	}
	src.flat[0].Hash, src.flat[1].Hash, src.flat[1].Size = "replacement", "first", 100
	if res, err := sc.Scan(ctx, "root"); err != nil || len(res.Issues) != 0 || res.Duplicates != 0 {
		t.Fatalf("rescan: %+v %v", res, err)
	}
	videos, err := cat.ListVideoMaintenanceCandidates(ctx)
	must(t, err)
	cands := make([]dedupe.Candidate, 0, len(videos))
	for _, v := range videos {
		cands = append(cands, dedupe.Candidate{ID: v.ID, Size: v.Size, ContentHash: v.ContentHash, SampledSHA256: v.SampledSHA256})
	}
	if plan, err := dedupe.Build(ctx, cands, dedupe.Options{Channels: dedupe.ChannelExact}); err != nil || len(plan.Actions) != 0 {
		t.Fatalf("distinct files would merge: %+v %v", plan.Actions, err)
	}
}

func TestRescanRefreshesAllRowsSharingAProviderFile(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	for _, id := range []string{"migrated", "scanned"} {
		must(t, cat.UpsertVideo(ctx, &catalog.Video{ID: id, DriveID: "drive", FileID: "file", Size: 100, ContentHash: "old", SampledSHA256: "sample"}))
	}
	if res, err := New(cat, &fakeSource{flat: []drives.Entry{{ID: "file", Name: "new.mp4", Size: 100, Hash: "new"}}}, []string{".mp4"}, nil, nil).Scan(ctx, "root"); err != nil || res.Updated != 2 {
		t.Fatalf("shared rescan: %+v %v", res, err)
	}
	rows, err := cat.ListVideosByDriveFileID(ctx, "drive", "file")
	must(t, err)
	for _, row := range rows {
		if row.ContentHash != "new" || row.SampledSHA256 != "" {
			t.Fatalf("row retained stale identity: %+v", row)
		}
	}
}

func TestScanRefreshesLiveOwnersMatchedByTombstones(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(map[bool]string{false: "record-only-delete", true: "duplicate-merge"}[merged], func(t *testing.T) {
			ctx := context.Background()
			cat, _ := openTestCatalog(t)
			for _, v := range []*catalog.Video{
				{ID: "owner", DriveID: "drive", FileID: "shared", FileName: "old.mp4", ContentHash: "h", Size: 100},
				{ID: "alias", DriveID: "drive", FileID: "shared", FileName: "old.mp4", ContentHash: "h", Size: 100},
				{ID: "copy", DriveID: "drive", FileID: "copy-file", FileName: "copy.mp4", ContentHash: "h", Size: 100},
				{ID: "admin-del", DriveID: "drive", FileID: "admin-del-file", FileName: "del.mp4", ContentHash: "DEL-HASH", Size: 100},
			} {
				must(t, cat.UpsertVideo(ctx, v))
			}
			must(t, cat.DeleteVideoWithTombstoneOptions(ctx, "admin-del", catalog.DeleteVideoTombstoneOptions{}))
			if merged {
				must(t, cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "alias", CanonicalVideoID: "owner"}}))
			} else {
				must(t, cat.DeleteVideoWithTombstoneOptions(ctx, "alias", catalog.DeleteVideoTombstoneOptions{}))
			}
			src := &fakeSource{entries: map[string][]drives.Entry{"root": {
				{ID: "shared", Name: "renamed.mp4", Hash: "h", Size: 100},
				{ID: "copy-file", Name: "copy-renamed.mp4", Hash: "h", Size: 100},
				{ID: "new-file", Name: "new.mp4", Hash: "h", Size: 100},
				{ID: "admin-del-file", Name: "del.mp4", Hash: "del-hash", Size: 100},
			}}}
			wantTombstoned := map[bool]int{false: 2, true: 1}[merged]
			if res, err := New(cat, src, []string{".mp4"}, nil, nil).Scan(ctx, "root"); err != nil || len(res.Issues) != 0 || res.Tombstoned != wantTombstoned {
				t.Fatalf("scan = %+v err=%v", res, err)
			}
			for id, want := range map[string]string{"owner": "renamed.mp4", "copy": "copy-renamed.mp4"} {
				if v, err := cat.GetVideo(ctx, id); err != nil || v.FileName != want {
					t.Fatalf("%s = %+v err=%v", id, v, err)
				}
			}
			for _, blocked := range []string{"new-file", "admin-del-file"} {
				if rows, _ := cat.ListVideosByDriveFileID(ctx, "drive", blocked); len(rows) != 0 {
					t.Fatalf("blocked %s admitted: %+v", blocked, rows)
				}
			}
		})
	}
}
