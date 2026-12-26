package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMergedSourceDeletionKeepsAliasesAndCanRetry(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "A", DriveID: "one", FileID: "a", Size: 10},
		&Video{ID: "B", DriveID: "two", FileID: "b", ContentHash: "h", Size: 10},
		&Video{ID: "C", DriveID: "two", FileID: "b", ContentHash: "h", Size: 10},
		&Video{ID: "D", DriveID: "two", FileID: "b", ContentHash: "older", Size: 10},
	)
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "B", CanonicalVideoID: "A"}, {VideoID: "D", CanonicalVideoID: "A"}}); err != nil {
		t.Fatal(err)
	}
	if list, err := cat.ListMergedVideos(ctx, MergedVideoFilter{CanonicalVideoID: "A", DriveID: "two", SourceState: MergedSourceRecorded, Size: 1}); err != nil || list.Total != 2 || len(list.Items) != 1 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	b, err := cat.GetMergedVideo(ctx, "B")
	if err != nil || !b.SharedSource {
		t.Fatalf("B=%+v err=%v", b, err)
	}
	calls := 0
	remove := func(ctx context.Context, v *Video) error {
		calls++
		if err := cat.UpsertVideo(ctx, &Video{ID: "another", DriveID: "two", FileID: "b"}); err == nil {
			t.Fatal("bound source during removal")
		}
		return nil
	}
	if err := cat.RemoveMergedVideoSource(ctx, "B", "stale", remove); !errors.Is(err, ErrMergedRevisionChanged) {
		t.Fatalf("stale rev err=%v", err)
	}
	if err := cat.RemoveMergedVideoSource(ctx, "B", b.SourceRevision, remove); !errors.Is(err, ErrMergedSourceShared) {
		t.Fatalf("shared source err=%v", err)
	}
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "C", CanonicalVideoID: "A"}}); err != nil {
		t.Fatal(err)
	}
	offline := errors.New("offline")
	if err := cat.RemoveMergedVideoSource(ctx, "B", b.SourceRevision, func(context.Context, *Video) error { return offline }); !errors.Is(err, offline) {
		t.Fatalf("offline err=%v", err)
	}
	for range 2 {
		if err := cat.RemoveMergedVideoSource(ctx, "B", b.SourceRevision, remove); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("provider calls=%d, want 1", calls)
	}
	for id, state := range map[string]string{"B": MergedSourceGone, "C": MergedSourceGone, "D": MergedSourceReplaced} {
		if m, err := cat.GetMergedVideo(ctx, id); err != nil || m.SourceState != state {
			t.Fatalf("%s=%+v err=%v, want %s", id, m, err, state)
		}
		if got, err := cat.ResolveVideoID(ctx, id); err != nil || got != "A" {
			t.Fatalf("%s resolved to %q err=%v", id, got, err)
		}
	}
}

func TestMergedScanPreservesPublicIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, scenario := range []string{"unchanged", "replacement", "absent canonical", "blacklisted"} {
		t.Run(scenario, func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			b := &Video{ID: "B", DriveID: "two", FileID: "b", FileName: "old.mp4", Size: 10, ContentHash: "h"}
			seedTestVideos(t, cat, &Video{ID: "A", DriveID: "one", FileID: "a", Size: 12}, b)
			if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "B", CanonicalVideoID: "A"}}); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "replacement":
				b.ContentHash = "changed"
			case "absent canonical":
				_ = cat.DeleteVideo(ctx, "A")
			case "blacklisted":
				_ = cat.DeleteVideoGroup(ctx, "A", VideoDeletionOptions{}, time.Now().Add(time.Minute), nil, nil)
				if _, err := cat.ResolveVideoID(ctx, "B"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("blacklisted alias resolved: %v", err)
				}
			}
			added, err := cat.InsertScannedVideo(ctx, b, nil)
			want := scenario == "replacement" || scenario == "absent canonical"
			if err != nil || added != want {
				t.Fatalf("admission=%t err=%v, want %t", added, err, want)
			}
			if added && b.ID == "B" {
				t.Fatal("reused retired public ID")
			}
			m, err := cat.GetMergedVideo(ctx, "B")
			if err != nil || (m.SourceState == MergedSourceReplaced) != (scenario == "replacement") {
				t.Fatalf("merged state = %+v err=%v", m, err)
			}
			if scenario == "blacklisted" {
				_ = cat.RemoveDeletedVideo(ctx, "A")
				_ = cat.RemoveDeletedVideo(ctx, "B")
				if _, err := cat.GetVideo(ctx, "B"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("unblocking revived merged row")
				}
			}
			if scenario != "absent canonical" {
				if got, err := cat.ResolveVideoID(ctx, "B"); err != nil || got != "A" {
					t.Fatalf("old link=%q err=%v", got, err)
				}
			}
		})
	}
}

func TestSharedMergedFileRefreshInvalidatesOldSnapshot(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "A", DriveID: "drive", FileID: "shared", ContentHash: "old", Size: 10},
		&Video{ID: "B", DriveID: "drive", FileID: "shared", ContentHash: "old", Size: 10},
	)
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "B", CanonicalVideoID: "A"}}); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpdateVideoMeta(ctx, "A", VideoMetaPatch{ResetContent: true, Size: 10, ContentHash: "new"}); err != nil {
		t.Fatal(err)
	}
	if m, err := cat.GetMergedVideo(ctx, "B"); err != nil || m.SourceState != MergedSourceReplaced {
		t.Fatalf("old merged snapshot = %+v err=%v", m, err)
	}
}

func TestSourceRemovalReservationPreventsRebindingAndReclaimsExpired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat := openTestCatalogAt(t, path)
	writer := openTestCatalogAt(t, path)

	owner := &Video{ID: "owner", DriveID: "drive", FileID: "file"}
	other := &Video{ID: "crawler", DriveID: "local", FileID: "other"}
	seedTestVideos(t, writer, owner, other)

	target := VideoDriveMigration{DriveID: owner.DriveID, FileID: owner.FileID}
	providerErr := errors.New("provider busy")
	err := cat.DeleteVideoGroup(ctx, owner.ID, VideoDeletionOptions{DeleteSource: true}, time.Time{}, func(ctx context.Context, _ *Video, _ bool) error {
		if err := writer.MigrateVideoToDrive(ctx, other.ID, target); err == nil {
			t.Fatal("migration bound reserved source")
		}
		if err := writer.MigrateVideoToDrive(ctx, owner.ID, VideoDriveMigration{DriveID: "new", FileID: "new"}); err == nil {
			t.Fatal("live row moved while removal in flight")
		}
		if err := writer.UpsertVideo(ctx, &Video{ID: "inserted", DriveID: owner.DriveID, FileID: owner.FileID}); err == nil {
			t.Fatal("new row acquired reserved source")
		}
		return providerErr
	}, nil)
	if !errors.Is(err, providerErr) {
		t.Fatalf("err=%v, want %v", err, providerErr)
	}
	if err := writer.MigrateVideoToDrive(ctx, other.ID, target); err != nil {
		t.Fatalf("provider error did not release reservation: %v", err)
	}
	_ = cat.DeleteVideoWithTombstoneOptions(ctx, owner.ID, DeleteVideoTombstoneOptions{})
	if err := cat.WithBlacklistedSourceRemoval(ctx, &DeletedVideo{ID: owner.ID, DriveID: owner.DriveID, FileID: owner.FileID}, func(context.Context) error {
		t.Fatal("provider called while source in use")
		return nil
	}); !errors.Is(err, ErrVideoSourceInUse) {
		t.Fatalf("shared removal err=%v, want ErrVideoSourceInUse", err)
	}

	// Expired reservation is reclaimed cleanly.
	cat2, _ := openTestCatalog(t)
	execSQL(t, cat2, `INSERT INTO video_source_removals VALUES ('drive', 'file', 'abandoned', 0)`)
	seedTestVideos(t, cat2, &Video{ID: "id", DriveID: "drive", FileID: "file"})
	called := false
	if err := cat2.DeleteVideoGroup(ctx, "id", VideoDeletionOptions{DeleteSource: true}, time.Time{}, func(context.Context, *Video, bool) error {
		called = true
		return nil
	}, nil); err != nil || !called {
		t.Fatalf("reclaimed called=%t err=%v", called, err)
	}
}
