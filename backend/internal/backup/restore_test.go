package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/atomicfile"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/videoid"
)

func TestRestoreSwitchesAllDataPreservesTargetRuntimeConfigAndClearsSessions(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	previewPath := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "video-1")
	writeTestFile(t, previewPath, []byte("old-preview"))
	writeTestFile(t, mediaasset.ThumbnailPath(env.cfg.Storage.LocalPreviewDir, "video-1"), []byte("old-thumb"))
	writeTestFile(t, filepath.Join(env.root, "uploads", "old.mp4"), []byte("old-upload"))
	writeTestFile(t, filepath.Join(env.root, "uploads", "conflict.mp4"), []byte("backup-conflict"))
	scriptPath := filepath.Join(env.root, "crawler-scripts", "restore.py")
	writeTestFile(t, scriptPath, []byte("print('restore')"))

	seedVideo(t, env.cat, &catalog.Video{ID: "video-1", DriveID: "drive-1", FileID: "r1", FileName: "v.mp4", Title: "Backup", ThumbnailURL: "/p/thumb/video-1", PreviewLocal: previewPath, PreviewStatus: "ready", FingerprintStatus: "ready"})
	seedVideo(t, env.cat, &catalog.Video{ID: "video-missing", DriveID: "drive-1", FileID: "r2", FileName: "m.mp4", Title: "Missing", ThumbnailURL: "/p/thumb/video-missing", PreviewLocal: mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "video-missing"), PreviewStatus: "ready"})
	seedDrive(t, env.cat, "crawler-1", "scriptcrawler", map[string]string{"script_path": scriptPath})
	missingLocal := filepath.Join(env.root, "missing-local-disk")
	seedDrive(t, env.cat, "local-missing", "localstorage", map[string]string{"path": missingLocal})
	must(t, env.cat.CreateSession(ctx, "old-session", time.Hour, 0))
	must(t, env.cat.CreateVideoShare(ctx, "old-share", "old-token", "video-1", time.Now()))
	_, err := env.cat.CreateRemoteUploadJob(ctx, "old-remote-job", "https://source.example/private.mp4", "p.mp4", "R", nil)
	must(t, err)

	record := createAndWaitForBackup(t, env.manager)
	must(t, env.cat.MarkRemoteUploadCanceled(ctx, "old-remote-job"))
	_, err = env.cat.DeleteExpiredRemoteUploadJobs(ctx, time.Now().Add(time.Hour))
	must(t, err)
	_, err = env.cat.CreateRemoteUploadJob(ctx, "target-remote-job", "https://target.example/c.mp4", "c.mp4", "T", nil)
	must(t, err)
	_, err = env.cat.CreateUser(ctx, "post-backup-user", "hash", "user")
	must(t, err)
	seedVideo(t, env.cat, &catalog.Video{ID: "orphan-target", DriveID: "drive-1", FileID: "o", Title: "Orphan"})
	writeTestFile(t, previewPath, []byte("new-preview"))
	writeTestFile(t, filepath.Join(env.root, "uploads", "new.mp4"), []byte("new-upload"))
	writeTestFile(t, filepath.Join(env.root, "uploads", "conflict.mp4"), []byte("target-conflict"))
	env.cfg.Server = config.Server{Listen: "0.0.0.0:7777", AllowedOrigins: []string{"https://target.example"}}
	logOn := true
	env.cfg.Logging = config.Logging{FileEnabled: &logOn, Directory: filepath.Join(env.root, "logs"), MaxFileSizeMB: 25, MaxTotalSizeMB: 300}
	env.cfg.Preview = config.Preview{Enabled: false, FFmpegPath: "/target/bin/ffmpeg", FFprobePath: "/target/bin/ffprobe"}
	writeTestConfig(t, env.configPath, env.cfg)

	restored, report := applyAndCommitRestore(t, env, record.ID)
	if report.VerificationStatus != "verified" || len(report.MissingAssets) < 2 {
		t.Fatalf("restore report = %+v", report)
	}
	if u, err := restored.GetUserByUsername(ctx, "post-backup-user"); err != nil || u.Password != "hash" {
		t.Fatalf("post-backup user = %+v err=%v", u, err)
	}
	if _, err := restored.GetVideo(ctx, "orphan-target"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("orphan target survived: %v", err)
	}
	if valid, _, err := restored.ValidateSession(ctx, "old-session"); err != nil || valid {
		t.Fatalf("session survived: %v %v", valid, err)
	}
	if v, err := restored.GetVideo(ctx, "video-1"); err != nil || v.PreviewStatus != "ready" || v.PreviewLocal != filepath.Base(previewPath) {
		t.Fatalf("video-1 = %+v err=%v", v, err)
	}
	if v, err := restored.GetVideo(ctx, "video-missing"); err != nil || v.PreviewStatus != "pending" || v.PreviewLocal != "" || v.ThumbnailURL != "" {
		t.Fatalf("missing assets not reset: %+v err=%v", v, err)
	}
	if pending, err := restored.ListVideosByThumbnailStatus(ctx, "drive-1", "pending", 10); err != nil || len(pending) != 1 {
		t.Fatalf("pending thumbs = %+v err=%v", pending, err)
	}
	if j, err := restored.GetRemoteUploadJob(ctx, "old-remote-job"); err != nil || j.State != catalog.RemoteUploadCanceled || j.SourceURL != "" {
		t.Fatalf("old remote job = %+v err=%v", j, err)
	}
	if j, err := restored.GetRemoteUploadJob(ctx, "target-remote-job"); err != nil || j.State != catalog.RemoteUploadQueued {
		t.Fatalf("target remote job = %+v err=%v", j, err)
	}
	must(t, restored.CreateVideoShare(ctx, "old-share", "old-token", "video-1", time.Now().Add(time.Hour)))
	for p, want := range map[string]string{
		previewPath: "old-preview", filepath.Join(env.root, "uploads", "new.mp4"): "new-upload",
		filepath.Join(env.root, "uploads", "old.mp4"): "old-upload", filepath.Join(env.root, "uploads", "conflict.mp4"): "target-conflict",
	} {
		assertFileContent(t, p, want)
	}
	if cfg, err := config.Load(env.configPath); err != nil || cfg.Server.Listen != "0.0.0.0:7777" || cfg.Preview.Enabled ||
		cfg.Preview.FFmpegPath != "/target/bin/ffmpeg" || cfg.Logging.Directory != filepath.Join(env.root, "logs") {
		t.Fatalf("target config overwritten: %+v err=%v", cfg, err)
	}
	if d, err := restored.GetDrive(ctx, "local-missing"); err != nil || d.Credentials["path"] != missingLocal {
		t.Fatalf("target local drive overwritten: %+v err=%v", d, err)
	}
}

func TestRestoreRollbackAndInterruptedRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("rollback restores files users sessions and config", func(t *testing.T) {
		env := newTestBackupEnv(t)
		writeTestFile(t, filepath.Join(env.root, "uploads", "state.txt"), []byte("backup"))
		record := createAndWaitForBackup(t, env.manager)
		writeTestFile(t, filepath.Join(env.root, "uploads", "state.txt"), []byte("current"))
		ownerID, err := env.cat.CreateUser(ctx, "owner", "h1", "admin")
		must(t, err)
		auditorID, err := env.cat.CreateUser(ctx, "auditor", "h2", "admin")
		must(t, err)
		must(t, env.cat.SetUserBanned(ctx, auditorID, true))
		must(t, env.cat.CreateSession(ctx, "rb-session", time.Hour, ownerID))

		applied, _ := prepareAndApplyRestore(t, env, record.ID)
		must(t, RollbackAppliedRestore(applied, errors.New("injected failure")))
		assertFileContent(t, filepath.Join(env.root, "uploads", "state.txt"), "current")
		oldCat, err := catalog.Open(env.cfg.Storage.DBPath)
		must(t, err)
		defer oldCat.Close()
		if u, err := oldCat.GetUserByUsername(ctx, "auditor"); err != nil || !u.Banned {
			t.Fatalf("rolled back auditor = %+v err=%v", u, err)
		}
		if valid, uid, err := oldCat.ValidateSession(ctx, "rb-session"); err != nil || !valid || uid != ownerID {
			t.Fatalf("rolled back session = %v/%d err=%v", valid, uid, err)
		}
		if cfg, err := config.Load(env.configPath); err != nil || cfg.Server.Listen != env.cfg.Server.Listen {
			t.Fatalf("rolled back config = %+v err=%v", cfg, err)
		}
	})

	t.Run("interrupted rollback resumes cleanly on restart", func(t *testing.T) {
		env := newTestBackupEnv(t)
		statePath := filepath.Join(env.root, "uploads", "state.txt")
		writeTestFile(t, statePath, []byte("backup"))
		record := createAndWaitForBackup(t, env.manager)
		writeTestFile(t, statePath, []byte("current"))
		_, err := env.cat.CreateUser(ctx, "current-user", "hash", "user")
		must(t, err)
		applied, _ := prepareAndApplyRestore(t, env, record.ID)

		// Crash mid-rollback after renaming uploads back, before marker records it.
		interrupted := applied.marker
		var uploadOp *restoreSwitch
		for i := range interrupted.Operations {
			if interrupted.Operations[i].Name == "uploads" {
				uploadOp = &interrupted.Operations[i]
				break
			}
		}
		must(t, os.Rename(uploadOp.Target, uploadOp.Staged))
		must(t, os.Rename(uploadOp.Rollback, uploadOp.Target))
		interrupted.State, interrupted.LastError = "rolling-back", "injected crash"
		must(t, atomicfile.WriteJSON(applied.markerPath, interrupted, 0o600))

		if reapplied, err := ApplyPendingRestore(env.root); err != nil || reapplied != nil {
			t.Fatalf("resumed rollback = %+v err=%v", reapplied, err)
		}
		assertFileContent(t, statePath, "current")
		curCat, err := catalog.Open(env.cfg.Storage.DBPath)
		must(t, err)
		defer curCat.Close()
		if _, err := curCat.GetUserByUsername(ctx, "current-user"); err != nil {
			t.Fatalf("resumed rollback kept restored DB: %v", err)
		}
	})
}

func TestPrepareRestoreBarrierAndCrossKindDriveConflict(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	seedDrive(t, env.cat, "shared-drive", "quark", nil)
	seedVideo(t, env.cat, &catalog.Video{ID: "v1", DriveID: "shared-drive", FileID: "f1", Title: "V"})
	record := createAndWaitForBackup(t, env.manager, BackupSelection{CloudDrives: true})

	seedDrive(t, env.cat, "shared-drive", "scriptcrawler", nil)
	if _, err := env.manager.PrepareRestore(ctx, record.ID); err == nil || !strings.Contains(err.Error(), "conflicts between restored kind") {
		t.Fatalf("cross-kind error = %v", err)
	}
	if _, err := os.Stat(env.manager.pendingPath); !os.IsNotExist(err) {
		t.Fatalf("failed restore left pending marker: %v", err)
	}
	_, err := env.cat.CreateUser(ctx, "after-conflict", "hash", "user")
	must(t, err)

	seedDrive(t, env.cat, "shared-drive", "quark", nil)
	_, err = env.manager.PrepareRestore(ctx, record.ID)
	must(t, err)
	var marker restoreMarker
	must(t, readJSONFile(env.manager.pendingPath, &marker))
	if len(marker.Report.Manifest.Files) != 0 {
		t.Fatalf("marker retained %d file entries", len(marker.Report.Manifest.Files))
	}
	wCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := env.cat.CreateUser(wCtx, "blocked", "hash", "user"); err == nil {
		t.Fatal("catalog write succeeded past restore barrier")
	}
}

func TestSelectiveCloudBackupRestoresOnlySelectedResources(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	seedDrive(t, env.cat, "cloud", "quark", nil)
	cloudPreview := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "cloud-v")
	writeTestFile(t, cloudPreview, []byte("backup-preview"))
	seedVideo(t, env.cat, &catalog.Video{ID: "cloud-v", DriveID: "cloud", FileID: "cf", Title: "at backup", PreviewLocal: cloudPreview, PreviewStatus: "ready"})
	seedVideo(t, env.cat, &catalog.Video{ID: "up-before", DriveID: "local-upload", FileID: "before.mp4", Title: "before"})
	writeTestFile(t, filepath.Join(env.root, "uploads", "before.mp4"), []byte("before"))

	record := createAndWaitForBackup(t, env.manager, BackupSelection{CloudDrives: true})
	if m, err := InspectArchive(resolveBackupPath(t, env, record.ID)); err != nil || m.Selection == nil || !m.Selection.CloudDrives || manifestIncludes(m, "uploads") {
		t.Fatalf("selective manifest = %+v err=%v", m, err)
	}
	seedVideo(t, env.cat, &catalog.Video{ID: "cloud-v", DriveID: "cloud", FileID: "cf", Title: "after backup", PreviewLocal: cloudPreview, PreviewStatus: "ready"})
	writeTestFile(t, cloudPreview, []byte("target-preview"))
	seedVideo(t, env.cat, &catalog.Video{ID: "up-after", DriveID: "local-upload", FileID: "after.mp4", Title: "after"})
	writeTestFile(t, filepath.Join(env.root, "uploads", "after.mp4"), []byte("after"))
	env.cfg.Server.Listen = "127.0.0.1:9933"
	writeTestConfig(t, env.configPath, env.cfg)

	restored, _ := applyAndCommitRestore(t, env, record.ID)
	if v, err := restored.GetVideo(ctx, "cloud-v"); err != nil || v.Title != "at backup" {
		t.Fatalf("cloud-v = %+v err=%v", v, err)
	}
	for _, id := range []string{"up-before", "up-after"} {
		if _, err := restored.GetVideo(ctx, id); err != nil {
			t.Fatalf("unselected upload %s lost: %v", id, err)
		}
	}
	assertFileContent(t, cloudPreview, "backup-preview")
	assertFileContent(t, filepath.Join(env.root, "uploads", "after.mp4"), "after")
	if cfg, err := config.Load(env.configPath); err != nil || cfg.Server.Listen != "127.0.0.1:9933" {
		t.Fatalf("unselected config replaced: %+v err=%v", cfg, err)
	}
}

func TestRestoreMergesUsersAndRemapsReactionsWithoutWatchEvents(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	now := time.Now()
	seedDrive(t, env.cat, "cloud", "quark", nil)
	seedVideo(t, env.cat, &catalog.Video{ID: "v1", DriveID: "cloud", FileID: "f1", Title: "V1", Size: 1, Ext: "mp4"})
	aliceID, err := env.cat.CreateUser(ctx, "alice", "hash-a", "admin")
	must(t, err)
	srcBobID, err := env.cat.CreateUser(ctx, "Bob", "src-bob", "user")
	must(t, err)
	_, err = env.cat.SetUserReaction(ctx, srcBobID, "v1", catalog.VideoReactionLike)
	must(t, err)
	_, err = env.cat.RecordUserVideoEvents(ctx, srcBobID, []catalog.UserVideoEventInput{{VideoID: "v1", Kind: catalog.UserVideoEventComplete, WatchMS: 5000, DurationMS: 5000}}, now)
	must(t, err)
	rawDB := openSQLite(t, env.cfg.Storage.DBPath+"?_pragma=busy_timeout(5000)")
	_, err = rawDB.ExecContext(ctx, `INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at) VALUES ('v1', 'visit-1', 'like', ?, ?)`, now.UnixMilli(), now.UnixMilli())
	must(t, err)
	must(t, rawDB.Close())

	record := createAndWaitForBackup(t, env.manager, BackupSelection{CloudDrives: true, UserInfo: true})
	must(t, env.cat.DeleteUser(ctx, aliceID))
	must(t, env.cat.DeleteUser(ctx, srcBobID))
	targetOnlyID, err := env.cat.CreateUser(ctx, "target-only", "t-hash", "user")
	must(t, err)
	dstBobID, err := env.cat.CreateUser(ctx, "bob", "dst-bob", "admin")
	must(t, err)
	must(t, env.cat.SetUserBanned(ctx, dstBobID, true))
	must(t, env.cat.CreateSession(ctx, "target-session", time.Hour, targetOnlyID))

	restored, _ := applyAndCommitRestore(t, env, record.ID)
	if u, err := restored.GetUserByUsername(ctx, "alice"); err != nil || u.Password != "hash-a" || u.Role != "admin" {
		t.Fatalf("alice = %+v err=%v", u, err)
	}
	if _, err := restored.GetUserByUsername(ctx, "target-only"); err != nil {
		t.Fatalf("target-only lost: %v", err)
	}
	if u, err := restored.GetUserByUsername(ctx, "Bob"); err != nil || u.Username != "bob" || u.Password != "dst-bob" || !u.Banned {
		t.Fatalf("target bob overwritten: %+v err=%v", u, err)
	}
	if valid, _, err := restored.ValidateSession(ctx, "target-session"); err != nil || valid {
		t.Fatalf("session not cleared: %v %v", valid, err)
	}
	if r, err := restored.UserReactionByVideoID(ctx, dstBobID, "v1"); err != nil || r != catalog.VideoReactionLike {
		t.Fatalf("remapped reaction = %q err=%v", r, err)
	}
	if seen, err := restored.UserSeenVideoIDs(ctx, dstBobID, []string{"v1"}); err != nil || len(seen) != 1 {
		t.Fatalf("remapped seen = %v err=%v", seen, err)
	}
	if replayed, err := restored.SetUserReaction(ctx, dstBobID, "v1", catalog.VideoReactionLike); err != nil || replayed.Likes != 1 {
		t.Fatalf("idempotent re-like = %+v err=%v", replayed, err)
	}
	if sig, err := restored.LoadUserWatchSignals(ctx, dstBobID, now); err != nil || len(sig.Events) != 0 {
		t.Fatalf("watch events leaked: %+v err=%v", sig, err)
	}
	var visitReaction string
	must(t, openSQLite(t, env.cfg.Storage.DBPath+"?_pragma=busy_timeout(5000)").QueryRow(`SELECT reaction FROM video_reaction_visits WHERE video_id='v1' AND visit_id='visit-1'`).Scan(&visitReaction))
	if visitReaction != string(catalog.VideoReactionLike) {
		t.Fatalf("legacy visit reaction = %q", visitReaction)
	}
}

func TestSelectiveLocalStorageRestoreIsolatesDrivesAndPreservesNamespaces(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	enc := func(rel string) string { return base64.RawURLEncoding.EncodeToString([]byte(filepath.ToSlash(rel))) }
	rootA, rootB := filepath.Join(env.root, "src-a"), filepath.Join(env.root, "src-b")
	relMovie, relAlias := filepath.Join("videos", "movie.mp4"), filepath.Join("videos", "alias.mp4")
	movieFID, aliasFID := enc(relMovie), enc(relAlias)
	previewA, thumbA := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "va"), mediaasset.ThumbnailPath(env.cfg.Storage.LocalPreviewDir, "va")

	writeTestFile(t, filepath.Join(rootA, relMovie), []byte("video-a"))
	writeTestFile(t, filepath.Join(rootA, relAlias), []byte("alias-bytes"))
	writeTestFile(t, filepath.Join(rootA, "unrelated.txt"), []byte("keep"))
	writeTestFile(t, previewA, []byte("preview-a"))
	writeTestFile(t, thumbA, []byte("thumb-a"))
	writeTestFile(t, filepath.Join(rootB, relMovie), []byte("video-b"))

	seedDrive(t, env.cat, "local-a", "localstorage", map[string]string{"path": rootA})
	seedDrive(t, env.cat, "local-b", "localstorage", map[string]string{"path": rootB})
	seedVideo(t, env.cat, &catalog.Video{ID: "va", DriveID: "local-a", FileID: movieFID, Title: "va", ThumbnailURL: "/p/thumb/va", PreviewLocal: previewA, PreviewStatus: "ready"})
	seedVideo(t, env.cat, &catalog.Video{ID: "vb", DriveID: "local-b", FileID: movieFID, Title: "vb"})
	_, err := env.cat.CreateTagAndClassify(ctx, "localrestore", "user")
	must(t, err)
	must(t, env.cat.SetManualVideoTags(ctx, "va", []string{"localrestore"}))
	seedVideo(t, env.cat, &catalog.Video{ID: "retired-alias", DriveID: "local-a", FileID: aliasFID, Size: 11})
	must(t, env.cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "retired-alias", CanonicalVideoID: "va"}}))

	record := createAndWaitForBackup(t, env.manager, BackupSelection{LocalStorage: true})
	archivePath := resolveBackupPath(t, env, record.ID)
	if m, err := InspectArchive(archivePath); err != nil || len(m.LocalStorage) != 2 {
		t.Fatalf("localstorage manifest = %+v err=%v", m, err)
	}
	zr, err := zip.OpenReader(archivePath)
	must(t, err)
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/unrelated.txt") {
			t.Fatalf("unreferenced file archived: %s", f.Name)
		}
	}
	must(t, zr.Close())

	writeTestFile(t, filepath.Join(rootA, relMovie), []byte("target-a"))
	seedVideo(t, env.cat, &catalog.Video{ID: "va", DriveID: "local-a", FileID: movieFID, Title: "target-a"})

	restored, _ := applyAndCommitRestore(t, env, record.ID)
	if v, err := restored.GetVideo(ctx, "va"); err != nil || v.Title != "target-a" {
		t.Fatalf("target local video modified: %+v err=%v", v, err)
	}
	assertFileContent(t, filepath.Join(rootA, relMovie), "target-a")
	assertFileContent(t, filepath.Join(rootA, "unrelated.txt"), "keep")

	drives, err := restored.ListDrives(ctx)
	must(t, err)
	var isolated []*catalog.Drive
	for _, d := range drives {
		if d != nil && strings.HasPrefix(d.ID, "localstorage-restore-") {
			isolated = append(isolated, d)
		}
	}
	if len(isolated) != 2 {
		t.Fatalf("isolated drive count = %d, want 2", len(isolated))
	}
	findByBody := func(want string) *catalog.Drive {
		for _, d := range isolated {
			if body, err := os.ReadFile(filepath.Join(d.Credentials["path"], relMovie)); err == nil && string(body) == want {
				return d
			}
		}
		t.Fatalf("isolated drive for %q not found", want)
		return nil
	}
	driveA, driveB := findByBody("video-a"), findByBody("video-b")
	aid := videoid.ForDrive("localstorage", driveA.ID, movieFID)
	if ra, err := restored.GetVideo(ctx, aid); err != nil || ra.PreviewLocal != mediaasset.PreviewFilename(aid) || ra.ThumbnailURL != "/p/thumb/"+aid {
		t.Fatalf("remapped local video = %+v err=%v", ra, err)
	}
	assertFileContent(t, mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, aid), "preview-a")
	assertFileContent(t, mediaasset.ThumbnailPath(env.cfg.Storage.LocalPreviewDir, aid), "thumb-a")
	if meta, err := restored.ListVideoTagMetadata(ctx, []string{aid}); err != nil || meta[aid]["localrestore"].Source == "" {
		t.Fatalf("remapped tags = %#v err=%v", meta, err)
	}
	aliasID := videoid.ForDrive("localstorage", driveA.ID, aliasFID)
	if alias, err := restored.GetMergedVideo(ctx, aliasID); err != nil || alias.CanonicalVideoID != aid || alias.DriveID != driveA.ID {
		t.Fatalf("remapped alias = %+v err=%v", alias, err)
	}
	assertFileContent(t, filepath.Join(driveA.Credentials["path"], relAlias), "alias-bytes")
	if _, err := restored.GetVideo(ctx, videoid.ForDrive("localstorage", driveB.ID, movieFID)); err != nil {
		t.Fatalf("driveB restored video missing: %v", err)
	}
}

func TestSelectiveUploadStorageRestoreMergesTargetContent(t *testing.T) {
	ctx := context.Background()
	env := newTestBackupEnv(t)
	uploadRoot := filepath.Join(env.root, "uploads")
	srcP := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "u-src")
	confP := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "u-conf")
	dstP := mediaasset.PreviewPath(env.cfg.Storage.LocalPreviewDir, "u-dst")

	writeTestFile(t, filepath.Join(uploadRoot, "src.mp4"), []byte("src"))
	writeTestFile(t, filepath.Join(uploadRoot, "conf.mp4"), []byte("src-conf"))
	writeTestFile(t, srcP, []byte("src-p"))
	writeTestFile(t, confP, []byte("src-conf-p"))
	seedVideo(t, env.cat, &catalog.Video{ID: "u-src", DriveID: "local-upload", FileID: "src.mp4", Title: "backupmerge src", PreviewLocal: srcP, PreviewStatus: "ready"})
	seedVideo(t, env.cat, &catalog.Video{ID: "u-conf", DriveID: "local-upload", FileID: "conf.mp4", Title: "backupmerge conf", PreviewLocal: confP, PreviewStatus: "ready"})
	tag, err := env.cat.EnsureTag(ctx, "backupmerge", "user")
	must(t, err)
	_, err = env.cat.ClassifyTagByID(ctx, tag.ID)
	must(t, err)
	_, err = env.cat.CreateRemoteUploadJob(ctx, "src-job", "https://src.example/a.mp4", "a.mp4", "S", nil)
	must(t, err)

	record := createAndWaitForBackup(t, env.manager, BackupSelection{UploadStorage: true})
	must(t, env.cat.DeleteVideo(ctx, "u-src"))
	must(t, os.Remove(filepath.Join(uploadRoot, "src.mp4")))
	must(t, os.Remove(srcP))
	_, err = env.cat.DeleteTag(ctx, tag.ID)
	must(t, err)
	must(t, env.cat.MarkRemoteUploadCanceled(ctx, "src-job"))
	_, err = env.cat.DeleteExpiredRemoteUploadJobs(ctx, time.Now().Add(time.Hour))
	must(t, err)

	seedVideo(t, env.cat, &catalog.Video{ID: "u-conf", DriveID: "local-upload", FileID: "conf.mp4", Title: "targetmerge conf", PreviewLocal: confP, PreviewStatus: "ready"})
	seedVideo(t, env.cat, &catalog.Video{ID: "u-dst", DriveID: "local-upload", FileID: "dst.mp4", Title: "targetmerge dst", PreviewLocal: dstP, PreviewStatus: "ready"})
	writeTestFile(t, filepath.Join(uploadRoot, "conf.mp4"), []byte("dst-conf"))
	writeTestFile(t, confP, []byte("dst-conf-p"))
	writeTestFile(t, filepath.Join(uploadRoot, "dst.mp4"), []byte("dst"))
	writeTestFile(t, dstP, []byte("dst-p"))
	_, err = env.cat.CreateTagAndClassify(ctx, "targetmerge", "user")
	must(t, err)
	_, err = env.cat.CreateRemoteUploadJob(ctx, "dst-job", "https://dst.example/b.mp4", "b.mp4", "T", nil)
	must(t, err)

	restored, _ := applyAndCommitRestore(t, env, record.ID)
	if v, err := restored.GetVideo(ctx, "u-conf"); err != nil || v.Title != "targetmerge conf" {
		t.Fatalf("conflict = %+v err=%v", v, err)
	}
	for p, want := range map[string]string{
		filepath.Join(uploadRoot, "src.mp4"): "src", filepath.Join(uploadRoot, "dst.mp4"): "dst",
		filepath.Join(uploadRoot, "conf.mp4"): "dst-conf", srcP: "src-p", dstP: "dst-p", confP: "dst-conf-p",
	} {
		assertFileContent(t, p, want)
	}
	meta, err := restored.ListVideoTagMetadata(ctx, []string{"u-conf"})
	must(t, err)
	if _, ok1 := meta["u-conf"]["backupmerge"]; !ok1 {
		t.Fatalf("backup tag missing: %#v", meta)
	}
	if _, ok2 := meta["u-conf"]["targetmerge"]; !ok2 {
		t.Fatalf("target tag missing: %#v", meta)
	}
	if j, err := restored.GetRemoteUploadJob(ctx, "src-job"); err != nil || j.State != catalog.RemoteUploadCanceled || j.SourceURL != "" {
		t.Fatalf("src-job = %+v err=%v", j, err)
	}
	if j, err := restored.GetRemoteUploadJob(ctx, "dst-job"); err != nil || j.State != catalog.RemoteUploadQueued {
		t.Fatalf("dst-job = %+v err=%v", j, err)
	}
}

func TestBackupAndRestorePreserveUnreferencedTags(t *testing.T) {
	type tagDef struct {
		Label, MatchRules, Source, Origin string
		CreatedAt, UpdatedAt              int64
	}
	readTags := func(t *testing.T, path string) map[string]tagDef {
		t.Helper()
		rows, err := openSQLite(t, path+"?mode=ro").Query(`SELECT label, match_rules, source, origin, created_at, updated_at FROM tags`)
		must(t, err)
		defer rows.Close()
		defs := map[string]tagDef{}
		for rows.Next() {
			var td tagDef
			must(t, rows.Scan(&td.Label, &td.MatchRules, &td.Source, &td.Origin, &td.CreatedAt, &td.UpdatedAt))
			defs[td.Label] = td
		}
		return defs
	}
	env := newTestBackupEnv(t)
	ctx := context.Background()
	db := openSQLite(t, env.cfg.Storage.DBPath)
	_, err := db.Exec(`INSERT INTO tags (label, match_rules, source, origin, created_at, updated_at) VALUES
		('empty-custom', '{"keywords":["future"]}', 'user', '', 12345, 23456),
		('empty-crawler', '{}', 'generated', 'crawler', 12346, 23457),
		('TG', '{}', 'generated', 'telegram', 12347, 23458)`)
	must(t, err)
	must(t, db.Close())

	original := readTags(t, env.cfg.Storage.DBPath)
	record := createAndWaitForBackup(t, env.manager, BackupSelection{UserInfo: true})
	archiveDB := filepath.Join(t.TempDir(), "archive.sqlite")
	writeTestFile(t, archiveDB, readBackupEntry(t, resolveBackupPath(t, env, record.ID), "payload/database.sqlite"))
	if archived := readTags(t, archiveDB); len(archived) != len(original) {
		t.Fatalf("archived tags = %#v, want %#v", archived, original)
	}
	tags, _ := env.cat.ListTags(ctx)
	for _, tag := range tags {
		_, err = env.cat.DeleteTag(ctx, tag.ID)
		must(t, err)
	}
	_, err = env.cat.EnsureTag(ctx, "target-only", "user")
	must(t, err)
	original["target-only"] = readTags(t, env.cfg.Storage.DBPath)["target-only"]

	applyAndCommitRestore(t, env, record.ID)
	actual := readTags(t, env.cfg.Storage.DBPath)
	if len(actual) != len(original) {
		t.Fatalf("restored tags = %#v, want %#v", actual, original)
	}
	for label, want := range original {
		if actual[label] != want {
			t.Fatalf("tag %s = %#v, want %#v", label, actual[label], want)
		}
	}
}

func seedBackupDuplicateRecord(t *testing.T, cat *catalog.Catalog, id string, occurrences int) {
	t.Helper()
	ctx := context.Background()
	seedDrive(t, cat, "cloud", "quark", nil)
	seedVideo(t, cat, &catalog.Video{
		ID: "kept-" + id, DriveID: "cloud", FileID: "kept-" + id, FileName: id + ".mp4", Size: 123, ContentHash: id,
		ParentID: "cloud-parent", DirName: "Originals", AncestorDirIDs: []string{"0", "cloud-parent"},
	})
	for range occurrences {
		if inserted, err := cat.InsertScannedVideo(ctx, &catalog.Video{ID: id, DriveID: "local-upload", FileID: id, FileName: id + ".mp4", Size: 123, ContentHash: id}, nil); err != nil || inserted {
			t.Fatalf("seed dup: inserted=%v err=%v", inserted, err)
		}
	}
}

func TestRestoreMergesDuplicateHistoryAndDropsRevivedCleanupJobs(t *testing.T) {
	ctx := context.Background()
	t.Run("merges duplicate history idempotently and tolerates legacy archives", func(t *testing.T) {
		dir := t.TempDir()
		srcPath, dstPath := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
		for _, item := range []struct {
			path, id string
			n        int
		}{{srcPath, "src-only", 3}, {dstPath, "dst-only", 1}} {
			cat, err := catalog.Open(item.path)
			must(t, err)
			seedBackupDuplicateRecord(t, cat, "shared", item.n)
			seedBackupDuplicateRecord(t, cat, item.id, 1)
			must(t, cat.Close())
		}
		for range 2 {
			must(t, mergeSelectiveRestoreDatabase(ctx, dstPath, srcPath, FullBackupSelection()))
		}
		db := openSQLite(t, dstPath)
		if queryInt(t, db, `SELECT COUNT(*) FROM duplicate_records`) != 3 || queryInt(t, db, `SELECT occurrences FROM duplicate_records WHERE video_id='shared'`) != 3 {
			t.Fatal("duplicate history merge recounted or lost rows")
		}
		var parent, name, ancestors string
		must(t, db.QueryRow(`SELECT json_extract(canonical_snapshot, '$.parentId'), json_extract(canonical_snapshot, '$.dirName'), json_extract(canonical_snapshot, '$.ancestorDirIds') FROM duplicate_records WHERE video_id='src-only'`).Scan(&parent, &name, &ancestors))
		if parent != "cloud-parent" || name != "Originals" || ancestors != `["0","cloud-parent"]` {
			t.Fatalf("lost historical location: %s/%s/%s", parent, name, ancestors)
		}

		srcDB := openSQLite(t, srcPath)
		_, err := srcDB.Exec(`DROP TABLE duplicate_records;
			INSERT INTO deleted_videos (id,drive_id,reason,canonical_video_id,deleted_at) VALUES ('legacy-dup','cloud','duplicate','kept-shared',1);
			INSERT INTO crawler_seen_sources (kind,drive_id,source_id,status,canonical_video_id,first_seen_at,last_seen_at) VALUES ('scriptcrawler','crawler','legacy-src','duplicate','kept-shared',1,2)`)
		must(t, err)
		must(t, srcDB.Close())
		must(t, mergeSelectiveRestoreDatabase(ctx, dstPath, srcPath, FullBackupSelection()))
		reopened, err := catalog.Open(dstPath)
		must(t, err)
		must(t, reopened.Close())
		if queryInt(t, db, `SELECT COUNT(*) FROM duplicate_records`) != 3 ||
			queryInt(t, db, `SELECT COUNT(*) FROM merged_videos WHERE video_id='legacy-dup' AND canonical_video_id='kept-shared'`) != 1 ||
			queryInt(t, db, `SELECT COUNT(*) FROM crawler_seen_sources WHERE source_id='legacy-src' AND status='duplicate'`) != 1 {
			t.Fatal("legacy archive restore altered history or dropped tombstones")
		}
	})

	t.Run("drops cleanup jobs of revived videos", func(t *testing.T) {
		dir := t.TempDir()
		srcPath, dstPath := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
		for _, path := range []string{srcPath, dstPath} {
			cat, err := catalog.Open(path)
			must(t, err)
			seedDrive(t, cat, "cloud", "quark", nil)
			for _, id := range []string{"kept", "retired"} {
				seedVideo(t, cat, &catalog.Video{ID: id, DriveID: "cloud", FileID: id, FileName: id + ".mp4", Size: 123})
			}
			if path == dstPath {
				must(t, cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "retired", CanonicalVideoID: "kept"}}))
			}
			must(t, cat.Close())
		}
		must(t, mergeSelectiveRestoreDatabase(ctx, dstPath, srcPath, FullBackupSelection()))
		db := openSQLite(t, dstPath)
		if queryInt(t, db, `SELECT COUNT(*) FROM videos WHERE id = 'retired'`) != 1 || queryInt(t, db, `SELECT COUNT(*) FROM duplicate_asset_cleanup_jobs`) != 0 {
			t.Fatal("revived video did not clear cleanup job")
		}
	})
}

func TestRewriteRestoredDatabasePortablePathsAndLegacyMetadata(t *testing.T) {
	workingDir, err := os.Getwd()
	must(t, err)
	moves := []pathRewrite{{from: workingDir, to: t.TempDir()}}
	for _, value := range []string{"video.mp4", "nested/video.mp4", "demo.py"} {
		if got := rewriteRestoredPath(value, moves); got != value {
			t.Fatalf("portable ref %q rewritten to %q", value, got)
		}
	}
	if got := rewriteRestoredPath(filepath.Join(workingDir, "legacy.mp4"), moves); got != filepath.Join(moves[0].to, "legacy.mp4") {
		t.Fatalf("legacy path not rewritten: %q", got)
	}

	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	cat, err := catalog.Open(path)
	must(t, err)
	seedVideo(t, cat, &catalog.Video{ID: "legacy", DriveID: "cloud", FileID: "a", FileName: "a.mp4", Size: 123, FingerprintStatus: "ready"})
	seedVideo(t, cat, &catalog.Video{ID: "current", DriveID: "cloud", FileID: "b", FileName: "b.mp4", Size: 456, SampledSHA256: "s2:abc", FingerprintStatus: "ready"})
	must(t, cat.Close())

	db := openSQLite(t, path)
	_, err = db.Exec(`UPDATE videos SET content_hash = ' ABCDEF ', sampled_sha256 = 'abc', fingerprint_status = 'ready' WHERE id = 'legacy'`)
	must(t, err)
	_, err = rewriteRestoredDatabase(ctx, path, catalogRewrite{stagePreviewDir: filepath.Join(dir, "s"), sourcePreviewRoot: filepath.Join(dir, "a"), targetPreviewRoot: filepath.Join(dir, "b")})
	must(t, err)
	var hash, sampled, status string
	must(t, db.QueryRow(`SELECT content_hash, sampled_sha256, fingerprint_status FROM videos WHERE id = 'legacy'`).Scan(&hash, &sampled, &status))
	if hash != "abcdef" || sampled != "abc" || status != "pending" {
		t.Fatalf("legacy rewrite = %q/%q/%q", hash, sampled, status)
	}
	must(t, db.QueryRow(`SELECT sampled_sha256, fingerprint_status FROM videos WHERE id = 'current'`).Scan(&sampled, &status))
	if sampled != "s2:abc" || status != "ready" {
		t.Fatalf("current fingerprint = %q/%q", sampled, status)
	}
}

func TestTelegramRestorePortabilityAndReceiverPause(t *testing.T) {
	ctx := context.Background()
	t.Run("restores portable telegram library videos and preserves live library", func(t *testing.T) {
		env := newTestBackupEnv(t)
		root := filepath.Join(t.TempDir(), "PRIVATE_TG_HOST_PATH", "library")
		seed := func(id, body string) {
			t.Helper()
			fileID, dir := id+".media", "海边旅行-"+id
			writeTestFile(t, filepath.Join(root, dir, fileID), []byte(body))
			_, err := env.cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: fileID, JobID: id, Directory: dir, GroupKey: id})
			must(t, err)
			seedVideo(t, env.cat, &catalog.Video{ID: id, DriveID: catalog.TelegramLocalDriveID, FileID: fileID, FileName: id + ".mp4", Title: id, Size: int64(len(body)), Ext: "mp4"})
		}
		seed("source", "saved video")
		relocated := filepath.Join(t.TempDir(), "relocated")
		must(t, os.Rename(filepath.Dir(root), relocated))
		root = filepath.Join(relocated, "library")
		env.cfg.Telegram.LocalFilesRoot = relocated
		writeTestFile(t, filepath.Join(relocated, "sessions/bot.session.json"), []byte("PRIVATE_SESSION"))
		writeTestFile(t, filepath.Join(root, "unregistered.media"), []byte("unregistered"))

		record := createAndWaitForBackup(t, env.manager, BackupSelection{UploadStorage: true})
		zr, err := zip.OpenReader(resolveBackupPath(t, env, record.ID))
		must(t, err)
		found := false
		for _, f := range zr.File {
			if f.Name == "payload/uploads/telegram-source.media" {
				found = true
			}
			if strings.Contains(f.Name, "unregistered") || strings.Contains(f.Name, "bot.session.json") {
				t.Fatalf("unrelated TG file exported: %s", f.Name)
			}
			if f.Name == "payload/database.sqlite" && bytes.Contains(readZipFile(t, f), []byte("PRIVATE_TG_HOST_PATH")) {
				t.Fatal("private TG host path leaked")
			}
		}
		must(t, zr.Close())
		if !found {
			t.Fatal("TG video missing from backup")
		}

		must(t, env.cat.DeleteVideo(ctx, "source"))
		must(t, env.cat.DeleteTelegramLocalFile(ctx, "source.media"))
		must(t, os.Remove(filepath.Join(root, "海边旅行-source", "source.media")))
		seed("target", "live video")

		restored, _ := applyAndCommitRestore(t, env, record.ID)
		v, err := restored.GetVideo(ctx, "source")
		if err != nil || v.DriveID != "local-upload" {
			t.Fatalf("restored TG video = %+v err=%v", v, err)
		}
		assertFileContent(t, filepath.Join(env.root, "uploads", v.FileID), "saved video")
		if live, err := restored.GetVideo(ctx, "target"); err != nil || live.DriveID != catalog.TelegramLocalDriveID {
			t.Fatalf("live TG video replaced: %+v err=%v", live, err)
		}
		if f, err := restored.TelegramLocalFile(ctx, "target.media"); err != nil || f.Directory != "海边旅行-target" || f.GroupKey != "target" {
			t.Fatalf("live TG album lost: %+v err=%v", f, err)
		}
		assertFileContent(t, filepath.Join(root, "海边旅行-target", "target.media"), "live video")
	})

	t.Run("selective restore merges file map and pauses receiver", func(t *testing.T) {
		srcPath, dstPath := filepath.Join(t.TempDir(), "src.db"), filepath.Join(t.TempDir(), "dst.db")
		for _, p := range []string{srcPath, dstPath} {
			c, err := catalog.Open(p)
			must(t, err)
			must(t, c.Close())
		}
		srcDB := openSQLite(t, srcPath)
		_, err := srcDB.Exec(`INSERT INTO videos(id,drive_id,file_id,title,published_at,created_at,updated_at) VALUES('tg-video','local-upload','v.mp4','video',1,1,1);
			INSERT INTO remote_upload_jobs(id,source_kind,state,completed_video_id,created_at,updated_at) VALUES('tg-job','telegram','completed','tg-video',1,1);
			INSERT INTO telegram_files(bot_id,file_unique_id,file_id,job_id,video_id) VALUES(123,'stable','','tg-job','tg-video')`)
		must(t, err)
		must(t, srcDB.Close())
		must(t, mergeSelectiveRestoreDatabase(ctx, dstPath, srcPath, BackupSelection{UploadStorage: true}))

		target, err := catalog.Open(dstPath)
		must(t, err)
		defer target.Close()
		if id, err := target.TelegramVideoID(ctx, 123, "stable"); err != nil || id != "tg-video" {
			t.Fatalf("mapping=%s err=%v", id, err)
		}
		if paused, err := target.TelegramPaused(ctx, 123); err != nil || !paused {
			t.Fatalf("receiver not paused: %v %v", paused, err)
		}
	})
}
