package catalog

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestBlacklistedContentStaysOutFromEveryIngress(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", SampledSHA256: "s2:s", FileName: "a.mp4", Size: 10})
	blacklistVideo(t, cat, "A")

	if admitScanned(t, cat, &Video{ID: "hash-copy", DriveID: "two", FileID: "x", ContentHash: "H", FileName: "x.mp4", Size: 10}) {
		t.Fatal("same provider hash on another drive was admitted")
	}

	// A copy with another hash algorithm is recognized and removed once fingerprinted.
	otherAlgo := &Video{ID: "other-algorithm", DriveID: "three", FileID: "y", ContentHash: "gcid", FileName: "renamed.mp4", Size: 10}
	if !admitScanned(t, cat, otherAlgo) {
		t.Fatal("unrecognized copy was not admitted")
	}
	if replaced, err := cat.UpdateVideoFingerprintForSource(ctx, otherAlgo, "S2:S", "ready", ""); err != nil || replaced {
		t.Fatalf("fingerprint: replaced=%t err=%v", replaced, err)
	}
	if _, err := cat.GetVideo(ctx, otherAlgo.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("fingerprinted blacklisted copy remained visible: %v", err)
	}
	var reason string
	if err := cat.db.QueryRow(`SELECT reason FROM deleted_videos WHERE id = ?`, otherAlgo.ID).Scan(&reason); err != nil || reason != DeletedVideoReasonBlacklistedContent {
		t.Fatalf("reason=%q err=%v", reason, err)
	}

	// Crawler ingress skips blacklisted fingerprints and admits distinct ones.
	crawled := &Video{ID: "crawl", DriveID: "crawler", SampledSHA256: "s2:s", Size: 10}
	seen := CrawlerSourceSeen{Kind: "scriptcrawler", DriveID: "crawler", SourceID: "src", DiscoveryKey: "key"}
	if skipped, err := cat.SkipBlacklistedCrawlerSource(ctx, crawled, seen); err != nil || !skipped {
		t.Fatalf("crawler skip=%t err=%v", skipped, err)
	}
	if ids, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "crawler"); err != nil || len(ids) != 1 || ids[0] != "src" {
		t.Fatalf("known crawler sources=%v err=%v", ids, err)
	}
	if skipped, err := cat.SkipBlacklistedCrawlerSource(ctx, &Video{ID: "fresh", DriveID: "crawler", SampledSHA256: "s2:t", Size: 10}, CrawlerSourceSeen{Kind: "scriptcrawler", DriveID: "crawler", SourceID: "other"}); err != nil || skipped {
		t.Fatalf("unrelated crawler skip=%t err=%v", skipped, err)
	}
}

func TestRestoreLiftsContentBlockAndVisibleCopyPreventsBlacklisting(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", FileName: "a.mp4", Size: 10},
		&Video{ID: "B", DriveID: "two", FileID: "b", ContentHash: "h", FileName: "b.mp4", Size: 10},
	)
	blacklistVideo(t, cat, "A")
	if res, err := cat.RestoreDeletedVideo(ctx, "A", nil); err != nil || res.RestorePolicy != DeletedVideoRestorePolicyScan {
		t.Fatalf("restore=%+v err=%v", res, err)
	}
	if !admitScanned(t, cat, &Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", FileName: "a.mp4", Size: 10}) {
		t.Fatal("restored source remained blocked")
	}
	if blocked, err := cat.IsDeletedVideoCandidate(ctx, "B", "two", "b", "h", "b.mp4", 10); err != nil || !blocked {
		t.Fatalf("blacklisted sibling released: %t %v", blocked, err)
	}
	if admitScanned(t, cat, &Video{ID: "C", DriveID: "three", FileID: "c", ContentHash: "h", FileName: "c.mp4", Size: 10}) {
		t.Fatal("duplicate copy admitted beside restored video")
	}
	if blocked, err := cat.IsDeletedVideoCandidate(ctx, "C", "three", "c", "h", "c.mp4", 10); err != nil || blocked {
		t.Fatalf("unblocked content still treated as blacklisted: %t %v", blocked, err)
	}
	blacklistVideo(t, cat, "A")
	if blocked, err := cat.IsDeletedVideoCandidate(ctx, "D", "four", "d", "h", "d.mp4", 10); err != nil || !blocked {
		t.Fatalf("re-blacklisted content admitted: %t %v", blocked, err)
	}

	// A visible copy representing the content prevents late-fingerprinted copies from being blacklisted.
	cat2, _ := openTestCatalog(t)
	seedTestVideos(t, cat2, &Video{ID: "gone", DriveID: "one", FileID: "g", SampledSHA256: "s2:s", FileName: "g.mp4", Size: 10})
	blacklistVideo(t, cat2, "gone")
	seedTestVideos(t, cat2,
		&Video{ID: "kept", DriveID: "two", FileID: "k", SampledSHA256: "s2:s", FileName: "k.mp4", Size: 10},
		&Video{ID: "late", DriveID: "three", FileID: "l", FileName: "l.mp4", Size: 10},
	)
	if _, err := cat2.UpdateVideoFingerprintForSource(ctx, loadStoredVideo(t, cat2, "late"), "s", "ready", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := cat2.GetVideo(ctx, "late"); err != nil {
		t.Fatalf("duplicate of visible video was blacklisted: %v", err)
	}
}

func TestFileNameMatchRequiresAgreeingSignals(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.UnixMilli(1_800_000_000_000)
	seedTestVideos(t, cat,
		&Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "x", SampledSHA256: "s2:s1", FileName: "1.mp4", Size: 10, CreatedAt: base},
		&Video{ID: "X", DriveID: "two", FileID: "x", SampledSHA256: "s2:s2", FileName: "1.mp4", Size: 10, CreatedAt: base.Add(time.Millisecond)},
		&Video{ID: "Y", DriveID: "one", FileID: "y", ContentHash: "y", SampledSHA256: "s2:s3", FileName: "1.mp4", Size: 10, CreatedAt: base.Add(2 * time.Millisecond)},
		&Video{ID: "D", DriveID: "two", FileID: "d", FileName: "1.mp4", Size: 10, CreatedAt: base.Add(3 * time.Millisecond)},
	)
	assertCanonicalMatchesDynamic(t, cat)
	assertCanonicalFlag(t, cat, "A", true)
	assertCanonicalFlag(t, cat, "X", true)
	assertCanonicalFlag(t, cat, "Y", true)
	assertCanonicalFlag(t, cat, "D", false)

	// Same-drive file with different hash is admitted; provisional name+size copy is admitted non-canonical.
	if !admitScanned(t, cat, &Video{ID: "Z", DriveID: "one", FileID: "z", ContentHash: "z", FileName: "1.mp4", Size: 10, CreatedAt: base.Add(4 * time.Millisecond)}) {
		t.Fatal("same-drive different-hash file skipped")
	}
	if !admitScanned(t, cat, &Video{ID: "N", DriveID: "three", FileID: "n", FileName: "1.mp4", Size: 10, CreatedAt: base.Add(5 * time.Millisecond)}) {
		t.Fatal("provisional name+size copy skipped")
	}
	assertCanonicalFlag(t, cat, "N", false)

	blacklistVideo(t, cat, "A")
	for _, id := range []string{"X", "Y", "Z"} {
		if _, err := cat.GetVideo(ctx, id); err != nil {
			t.Fatalf("%s was blacklisted with A: %v", id, err)
		}
	}
	if _, err := cat.GetVideo(ctx, "D"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("D should be blacklisted with A: %v", err)
	}
}

func TestDeletionIncludesCopiesAwaitingUsableSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, physical := range []bool{false, true} {
		cat, _ := openTestCatalog(t)
		seedTestVideos(t, cat,
			&Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", FileName: "a.mp4", Size: 10},
			&Video{ID: "C", DriveID: "two", FileID: "c", ContentHash: "h", FileName: "c.mp4", Size: 10},
		)
		if err := cat.MarkInvalidSizeSources(ctx, "two", []string{"c"}); err != nil {
			t.Fatal(err)
		}
		if !physical {
			blacklistVideo(t, cat, "A")
			if del, err := cat.IsVideoDeleted(ctx, "C"); err != nil || !del {
				t.Fatalf("held copy escaped blacklist: %t %v", del, err)
			}
			continue
		}
		preview, err := cat.PreviewVideoDeletion(ctx, "A")
		if err != nil || len(preview.Sources) != 2 {
			t.Fatalf("preview=%+v err=%v", preview, err)
		}
		all := true
		var removed []string
		err = cat.DeleteVideoGroup(ctx, "A", VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &all, GroupRevision: preview.GroupRevision}, time.Time{},
			func(_ context.Context, v *Video, _ bool) error { removed = append(removed, v.ID); return nil }, nil)
		if err != nil || len(removed) != 2 {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	}
}

func TestKeepingDuplicatesHandsMergedCopiesOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	keep := false
	remove := func(context.Context, *Video, bool) error { return nil }
	deleteSelected := func(t *testing.T, cat *Catalog) {
		t.Helper()
		preview, err := cat.PreviewVideoDeletion(ctx, "A")
		if err != nil {
			t.Fatal(err)
		}
		if err := cat.DeleteVideoGroup(ctx, "A", VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &keep, GroupRevision: preview.GroupRevision}, time.Time{}, remove, nil); err != nil {
			t.Fatal(err)
		}
	}
	merged := &Video{ID: "B", DriveID: "two", FileID: "b", ContentHash: "h", FileName: "b.mp4", Size: 10}

	t.Run("successor", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		base := time.UnixMilli(1_800_000_000_000)
		seedTestVideos(t, cat,
			&Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", FileName: "a.mp4", Size: 10, CreatedAt: base},
			&Video{ID: "B", DriveID: "two", FileID: "b", ContentHash: "h", FileName: "b.mp4", Size: 10, CreatedAt: base.Add(time.Millisecond)},
			&Video{ID: "C", DriveID: "three", FileID: "c", ContentHash: "h", FileName: "c.mp4", Size: 10, CreatedAt: base.Add(2 * time.Millisecond)},
		)
		if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "B", CanonicalVideoID: "A"}}); err != nil {
			t.Fatal(err)
		}
		deleteSelected(t, cat)
		if got, err := cat.ResolveVideoID(ctx, "B"); err != nil || got != "C" {
			t.Fatalf("B resolves to %q, err=%v", got, err)
		}
		cp := *merged
		if admitScanned(t, cat, &cp) {
			t.Fatalf("merged copy admitted as %s beside successor", cp.ID)
		}
	})

	t.Run("released", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		cp := *merged
		seedTestVideos(t, cat, &Video{ID: "A", DriveID: "one", FileID: "a", ContentHash: "h", FileName: "a.mp4", Size: 10}, &cp)
		if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "B", CanonicalVideoID: "A"}}); err != nil {
			t.Fatal(err)
		}
		deleteSelected(t, cat)
		cp = *merged
		if !admitScanned(t, cat, &cp) || cp.ID != "B" {
			t.Fatalf("released copy admitted=%s, want B", cp.ID)
		}
	})
}
