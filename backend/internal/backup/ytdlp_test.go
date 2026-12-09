package backup

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestYTDLPBackupSanitizesSourceAndPreservesExternalMediaSources(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "source.db")
	c, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.AcceptTelegramExternalLink(
		ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 10, ChatID: 42, MessageID: 10, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://youtube.com/watch?v=PRIVATE_TOKEN_URL", StorageTarget: catalog.TelegramLocalDriveID},
		"ytdlp-job-1",
		"YouTube",
		100,
	); err != nil {
		t.Fatal(err)
	}
	if err := c.TransitionRemoteUploadJob(ctx, "ytdlp-job-1", catalog.RemoteUploadQueued, catalog.RemoteUploadDownloading); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ClaimExternalMediaSource(ctx, "ytdlp-job-1", "Youtube", "vid123", "Title", "YouTube", &catalog.YTDLPSource{
		Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://youtube.com/watch?v=PRIVATE_TOKEN_URL",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: "ytdlp-job-1.media", JobID: "ytdlp-job-1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.TransitionRemoteUploadJob(ctx, "ytdlp-job-1", catalog.RemoteUploadDownloading, catalog.RemoteUploadSaving); err != nil {
		t.Fatal(err)
	}
	if err := c.FinalizeRemoteUpload(ctx, "ytdlp-job-1", &catalog.Video{
		ID: "telegram-local-ytdlp-job-1", DriveID: catalog.TelegramLocalDriveID, FileID: "ytdlp-job-1.media", FileName: "Title.mp4", Title: "Title", Size: 123,
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := c.BackupTo(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := filterSnapshotDatabase(ctx, snapshot, BackupSelection{UploadStorage: true}); err != nil {
		t.Fatal(err)
	}
	if err := compactSnapshotDatabase(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(snapshot)
	if err != nil || bytes.Contains(raw, []byte("PRIVATE_TOKEN_URL")) {
		t.Fatal("yt-dlp source URL/payload leaked into portable backup")
	}

	// Selective restore merges external_media_sources alongside restored video.
	targetPath := filepath.Join(t.TempDir(), "target.db")
	targetCat, err := catalog.Open(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	targetCat.Close()
	if err := mergeSelectiveRestoreDatabase(ctx, targetPath, snapshot, BackupSelection{UploadStorage: true}); err != nil {
		t.Fatal(err)
	}
	restored, err := catalog.Open(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	videoID, err := restored.ExternalMediaVideoID(ctx, "youtube", "vid123")
	if err != nil || videoID != "telegram-local-ytdlp-job-1" {
		t.Fatalf("restored external_media_sources mismatch: id=%q err=%v", videoID, err)
	}

	// Verify upload storage deselected clears external_media_sources.
	snapshotNoUpload := filepath.Join(t.TempDir(), "snapshot-no-upload.db")
	if err := c.BackupTo(ctx, snapshotNoUpload); err != nil {
		t.Fatal(err)
	}
	if _, err := filterSnapshotDatabase(ctx, snapshotNoUpload, BackupSelection{UserInfo: true}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", snapshotNoUpload)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM external_media_sources`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("external_media_sources retained without upload storage: %d %v", count, err)
	}
}
