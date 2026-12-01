package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestUserReactionFollowsThreeStateTransitions(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedReactionTestVideo(t, cat, "video-1", 10, 2)

	aliceID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bobID, err := cat.CreateUser(ctx, "bob", "hash", "user")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	assertReaction := func(
		userID int64,
		reaction VideoReaction,
		wantLikes int,
		wantDislikes int,
	) {
		t.Helper()
		got, err := cat.SetUserReaction(ctx, userID, "video-1", reaction)
		if err != nil {
			t.Fatalf("set reaction %q for user %d: %v", reaction, userID, err)
		}
		if got.Reaction != reaction ||
			got.Likes != wantLikes ||
			got.Dislikes != wantDislikes {
			t.Fatalf(
				"reaction result = %#v, want reaction=%q likes=%d dislikes=%d",
				got,
				reaction,
				wantLikes,
				wantDislikes,
			)
		}
	}

	assertReaction(aliceID, VideoReactionLike, 11, 2)
	assertReaction(aliceID, VideoReactionLike, 11, 2) // idempotent retry
	assertReaction(aliceID, VideoReactionDislike, 10, 3)
	assertReaction(aliceID, VideoReactionNone, 10, 2)
	assertReaction(aliceID, VideoReactionNone, 10, 2) // idempotent retry

	// A separate account maintains its own independent ballot.
	assertReaction(bobID, VideoReactionDislike, 10, 3)
	assertReaction(bobID, VideoReactionLike, 11, 2)
}

func TestUserReactionRejectsInvalidInputAndUnavailableVideos(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedReactionTestVideo(t, cat, "video-1", 0, 0)
	userID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if _, err := cat.SetUserReaction(
		ctx,
		0,
		"video-1",
		VideoReactionLike,
	); !errors.Is(err, ErrInvalidVideoReactionUserID) {
		t.Fatalf("invalid user id error = %v, want invalid user id", err)
	}
	if _, err := cat.SetUserReaction(
		ctx,
		userID,
		"video-1",
		VideoReaction("love"),
	); !errors.Is(err, ErrInvalidVideoReaction) {
		t.Fatalf("invalid reaction error = %v, want invalid reaction", err)
	}
	if _, err := cat.SetUserReaction(
		ctx,
		userID,
		"missing-video",
		VideoReactionLike,
	); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing video error = %v, want sql.ErrNoRows", err)
	}
}

func TestConcurrentIdenticalUserReactionOnlyCountsOnce(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedReactionTestVideo(t, cat, "video-1", 0, 0)
	userID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := cat.SetUserReaction(
				ctx,
				userID,
				"video-1",
				VideoReactionLike,
			)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent set reaction: %v", err)
		}
	}

	video, err := cat.GetVideo(ctx, "video-1")
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if video.Likes != 1 || video.Dislikes != 0 {
		t.Fatalf("counts after concurrent retry = %d/%d, want 1/0", video.Likes, video.Dislikes)
	}
}

func TestDeletingVideoDeletesUserAndLegacyVisitReactions(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedReactionTestVideo(t, cat, "video-1", 0, 0)
	userID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if _, err := cat.SetUserReaction(ctx, userID, "video-1", VideoReactionLike); err != nil {
		t.Fatalf("set user reaction: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at)
VALUES ('video-1', 'visit-0000000000000001', 'like', 1, 1)`); err != nil {
		t.Fatalf("seed legacy visit reaction: %v", err)
	}
	if err := cat.DeleteVideo(ctx, "video-1"); err != nil {
		t.Fatalf("delete video: %v", err)
	}

	for _, table := range []string{"user_video_reactions", "video_reaction_visits"} {
		var count int
		if err := cat.db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM `+table+` WHERE video_id = ?`,
			"video-1",
		).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s after delete = %d, want 0", table, count)
		}
	}
}

func seedReactionTestVideo(
	t *testing.T,
	cat *Catalog,
	id string,
	likes int,
	dislikes int,
) {
	t.Helper()
	now := time.Now()
	if err := cat.UpsertVideo(context.Background(), &Video{
		ID:          id,
		DriveID:     "drive-1",
		FileID:      "file-1",
		Title:       "Reaction test video",
		Likes:       likes,
		Dislikes:    dislikes,
		PublishedAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("seed video: %v", err)
	}
}
