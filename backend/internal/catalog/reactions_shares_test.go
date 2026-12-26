package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestUserReactionTransitionsValidationAndDeleteCleanup(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "v1", Likes: 10, Dislikes: 2})
	aliceID, _ := cat.CreateUser(ctx, "alice", "hash", "user")
	bobID, _ := cat.CreateUser(ctx, "bob", "hash", "user")

	assertRx := func(uid int64, rx VideoReaction, likes, dislikes int) {
		t.Helper()
		got, err := cat.SetUserReaction(ctx, uid, "v1", rx)
		if err != nil || got.Reaction != rx || got.Likes != likes || got.Dislikes != dislikes {
			t.Fatalf("SetUserReaction(%d, %q) = %+v err=%v, want %d/%d", uid, rx, got, err, likes, dislikes)
		}
	}
	assertRx(aliceID, VideoReactionLike, 11, 2)
	assertRx(aliceID, VideoReactionLike, 11, 2) // idempotent
	assertRx(aliceID, VideoReactionDislike, 10, 3)
	// ClearUserLike must leave a stored dislike untouched.
	if got, err := cat.ClearUserLike(ctx, aliceID, "v1"); err != nil || got.Reaction != VideoReactionDislike || got.Dislikes != 3 {
		t.Fatalf("ClearUserLike altered dislike: %+v err=%v", got, err)
	}
	assertRx(aliceID, VideoReactionNone, 10, 2)
	assertRx(bobID, VideoReactionDislike, 10, 3)
	assertRx(bobID, VideoReactionLike, 11, 2)

	// Invalid input & unavailable video rejections.
	if _, err := cat.SetUserReaction(ctx, 0, "v1", VideoReactionLike); !errors.Is(err, ErrInvalidVideoReactionUserID) {
		t.Fatalf("zero user err=%v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "v1", VideoReaction("love")); !errors.Is(err, ErrInvalidVideoReaction) {
		t.Fatalf("invalid reaction err=%v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "missing", VideoReactionLike); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing video err=%v", err)
	}

	// Deleting video cleans both user_video_reactions and legacy video_reaction_visits.
	execSQL(t, cat, `INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at) VALUES ('v1', 'visit-1', 'like', 1, 1)`)
	if err := cat.DeleteVideo(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"user_video_reactions", "video_reaction_visits"} {
		var n int
		if err := cat.db.QueryRow(`SELECT COUNT(*) FROM ` + tbl + ` WHERE video_id='v1'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s leftover rows = %d err=%v", tbl, n, err)
		}
	}
}

func TestConcurrentIdenticalUserReactionOnlyCountsOnce(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "v1"})
	uid, _ := cat.CreateUser(ctx, "alice", "hash", "user")

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := cat.SetUserReaction(ctx, uid, "v1", VideoReactionLike)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if v := loadStoredVideo(t, cat, "v1"); v.Likes != 1 || v.Dislikes != 0 {
		t.Fatalf("concurrent counts = %d/%d, want 1/0", v.Likes, v.Dislikes)
	}
}

func TestSingleUserReactionMigrationAndDeleteUserRevertsCounters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rx.db")
	cat := openTestCatalogAt(t, path)
	seedTestVideos(t, cat, &Video{ID: "v1"}, &Video{ID: "v2"}, &Video{ID: "shared"})
	ts := time.Now().UnixMilli()
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at)
VALUES ('v1', 'visit-1', 'like', ?, ?), ('v2', 'visit-1', 'dislike', ?, ?);
UPDATE videos SET likes = 1 WHERE id = 'v1';
UPDATE videos SET dislikes = 1 WHERE id = 'v2';`, ts, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
	aliceID, _ := cat.CreateUser(ctx, "admin", "hash", "admin")
	_ = cat.Close()

	// Single-user migration maps legacy visit reactions onto the sole account idempotently.
	cat = openTestCatalogAt(t, path)
	if r1, _ := cat.UserReactionByVideoID(ctx, aliceID, "v1"); r1 != VideoReactionLike {
		t.Fatalf("migrated v1 = %q", r1)
	}
	if r2, _ := cat.UserReactionByVideoID(ctx, aliceID, "v2"); r2 != VideoReactionDislike {
		t.Fatalf("migrated v2 = %q", r2)
	}
	if res, err := cat.SetUserReaction(ctx, aliceID, "v1", VideoReactionLike); err != nil || res.Likes != 1 {
		t.Fatalf("re-like migrated v1 = %+v err=%v", res, err)
	}
	if batch, err := cat.UserReactionsByVideoIDs(ctx, aliceID, []string{"v1", "v2", "shared"}); err != nil || len(batch) != 2 {
		t.Fatalf("batch reactions = %+v err=%v", batch, err)
	}

	// DeleteUser reverts sole likes/dislikes (clearing last_liked_at) while preserving other users' likes.
	bobID, _ := cat.CreateUser(ctx, "bob", "hash", "user")
	_, _ = cat.SetUserReaction(ctx, aliceID, "shared", VideoReactionLike)
	_, _ = cat.SetUserReaction(ctx, bobID, "shared", VideoReactionLike)
	if err := cat.DeleteUser(ctx, aliceID); err != nil {
		t.Fatal(err)
	}
	if v1 := loadStoredVideo(t, cat, "v1"); v1.Likes != 0 || !v1.LastLikedAt.IsZero() {
		t.Fatalf("sole like not reverted: likes=%d lastLikedAt=%v", v1.Likes, v1.LastLikedAt)
	}
	if sh := loadStoredVideo(t, cat, "shared"); sh.Likes != 1 || sh.LastLikedAt.IsZero() {
		t.Fatalf("shared like wrong: likes=%d lastLikedAt=%v", sh.Likes, sh.LastLikedAt)
	}
	if v2 := loadStoredVideo(t, cat, "v2"); v2.Dislikes != 0 {
		t.Fatalf("sole dislike not reverted: %d", v2.Dislikes)
	}
}

func TestVideoShareCanOnlyBeClaimedByOneSession(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "video-1"})
	now := time.Now().Truncate(time.Millisecond)
	if err := cat.CreateVideoShare(ctx, "share-1", "token-hash-1", "video-1", now); err != nil {
		t.Fatal(err)
	}

	type result struct {
		share *VideoShare
		fresh bool
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, sess := range []string{"session-a", "session-b"} {
		wg.Add(1)
		go func(sess string) {
			defer wg.Done()
			<-start
			s, fresh, err := cat.ClaimVideoShare(ctx, "token-hash-1", sess, now, now.Add(24*time.Hour))
			results <- result{s, fresh, err}
		}(sess)
	}
	close(start)
	wg.Wait()
	close(results)

	winners, losers := 0, 0
	for got := range results {
		switch {
		case got.err == nil && got.fresh && got.share != nil:
			winners++
		case errors.Is(got.err, ErrVideoShareConsumed):
			losers++
		default:
			t.Fatalf("unexpected claim: fresh=%v share=%+v err=%v", got.fresh, got.share, got.err)
		}
	}
	if winners != 1 || losers != 1 {
		t.Fatalf("winners=%d losers=%d, want 1/1", winners, losers)
	}
}

func TestVideoShareLifecycleExpiryAndDeleteCascade(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "v2"}, &Video{ID: "v3"})
	now := time.Now().Truncate(time.Millisecond)
	exp := now.Add(24 * time.Hour)

	if err := cat.CreateVideoShare(ctx, "share-2", "tok-2", "v2", now); err != nil {
		t.Fatal(err)
	}
	first, fresh, err := cat.ClaimVideoShare(ctx, "tok-2", "sess-a", now, exp)
	if err != nil || !fresh || first.ID != "share-2" || first.VideoID != "v2" {
		t.Fatalf("first claim = %+v fresh=%v err=%v", first, fresh, err)
	}
	for _, sess := range []string{"sess-a", "sess-b"} {
		if _, _, err := cat.ClaimVideoShare(ctx, "tok-2", sess, now.Add(time.Minute), exp.Add(time.Hour)); !errors.Is(err, ErrVideoShareConsumed) {
			t.Fatalf("repeat claim (%s) err=%v, want ErrVideoShareConsumed", sess, err)
		}
	}
	if vid, err := cat.ActiveVideoShare(ctx, "share-2", "sess-a", exp.Add(-time.Millisecond)); err != nil || vid != "v2" {
		t.Fatalf("active share = %q err=%v", vid, err)
	}
	if _, err := cat.ActiveVideoShare(ctx, "share-2", "sess-a", exp); !errors.Is(err, ErrVideoShareUnavailable) {
		t.Fatalf("expired share err=%v", err)
	}
	// Creating a new share sweeps expired consumed shares.
	_ = cat.CreateVideoShare(ctx, "share-2b", "tok-2b", "v2", exp)
	if _, _, err := cat.videoShareByTokenHash(ctx, "tok-2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired share not cleaned: %v", err)
	}

	// Deleting a video removes its share links.
	_ = cat.CreateVideoShare(ctx, "share-3", "tok-3", "v3", now)
	_ = cat.DeleteVideo(ctx, "v3")
	if _, _, err := cat.ClaimVideoShare(ctx, "tok-3", "sess-a", now, exp); !errors.Is(err, ErrVideoShareUnavailable) {
		t.Fatalf("deleted video share err=%v, want ErrVideoShareUnavailable", err)
	}
}

func TestRemoteUploadJobLifecycleAndRecovery(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTagRules(t, cat)

	// Full lifecycle clears sensitive SourceURL upon completion and rejects terminal cancel.
	job, err := cat.CreateRemoteUploadJob(ctx, "job-1", "https://cdn.example/v.mp4?token=secret", "cdn.example/v.mp4", "显式标题", []string{"奶子"})
	if err != nil || job.State != RemoteUploadQueued || !job.CanCancel() {
		t.Fatalf("create job = %+v err=%v", job, err)
	}
	claimed, err := cat.ClaimNextRemoteUploadJob(ctx)
	if err != nil || claimed.ID != job.ID || claimed.State != RemoteUploadDownloading {
		t.Fatalf("claimed = %+v err=%v", claimed, err)
	}
	_ = cat.UpdateRemoteUploadProgress(ctx, job.ID, 128, 256)
	_ = cat.TransitionRemoteUploadJob(ctx, job.ID, RemoteUploadDownloading, RemoteUploadValidating)
	_ = cat.TransitionRemoteUploadJob(ctx, job.ID, RemoteUploadValidating, RemoteUploadSaving)
	_ = cat.PrepareRemoteUploadSaving(ctx, job.ID, ".job-1.part", "显式标题.mp4", "local-upload-1", "显式标题")

	now := time.Now()
	video := &Video{ID: "local-upload-1", DriveID: "local-upload", FileID: "显式标题.mp4", FileName: "显式标题.mp4", Title: "显式标题", Size: 128, Ext: "mp4", PublishedAt: now, CreatedAt: now}
	if err := cat.FinalizeRemoteUpload(ctx, job.ID, video, []string{"奶子"}, nil); err != nil {
		t.Fatal(err)
	}
	savedJob, _ := cat.GetRemoteUploadJob(ctx, job.ID)
	if savedJob.State != RemoteUploadCompleted || savedJob.SourceURL != "" || savedJob.CompletedVideoID != video.ID || savedJob.CanCancel() {
		t.Fatalf("completed job = %+v", savedJob)
	}
	if _, err := cat.CancelRemoteUploadJob(ctx, job.ID); !errors.Is(err, ErrRemoteUploadTerminal) {
		t.Fatalf("cancel completed err=%v", err)
	}

	// Recovery requeues in-flight jobs while finalizing cancellation requests and clearing their sensitive URLs.
	claimNew := func(id string) {
		_, err := cat.CreateRemoteUploadJob(ctx, id, "https://cdn.example/"+id+".mp4?sig=priv", "cdn.example", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cat.ClaimNextRemoteUploadJob(ctx); err != nil {
			t.Fatal(err)
		}
		_ = cat.SetRemoteUploadTempFile(ctx, id, "."+id+".part")
	}
	claimNew("a-requeue")
	claimNew("b-cancel")
	_, _ = cat.CancelRemoteUploadJob(ctx, "b-cancel")

	refs, err := cat.RecoverRemoteUploadJobs(ctx)
	if err != nil || len(refs) != 2 {
		t.Fatalf("recovery refs = %+v err=%v", refs, err)
	}
	if req, _ := cat.GetRemoteUploadJob(ctx, "a-requeue"); req.State != RemoteUploadQueued || req.SourceURL == "" || req.BytesDownloaded != 0 || !req.StartedAt.IsZero() {
		t.Fatalf("requeued = %+v", req)
	}
	if can, _ := cat.GetRemoteUploadJob(ctx, "b-cancel"); can.State != RemoteUploadCanceled || can.SourceURL != "" || !can.Terminal() {
		t.Fatalf("canceled = %+v", can)
	}
}
