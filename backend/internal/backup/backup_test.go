package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"gopkg.in/yaml.v3"
)

type testBackupEnv struct {
	root, configPath string
	cfg              *config.Config
	cat              *catalog.Catalog
	manager          *Manager
}

func newTestBackupEnv(t *testing.T) *testBackupEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		Server:  config.Server{Listen: "127.0.0.1:9192", AllowedOrigins: []string{"https://source.example"}},
		Storage: config.Storage{DataDir: root, DBPath: filepath.Join(root, "91.db"), LocalPreviewDir: filepath.Join(root, "previews")},
		Preview: config.Preview{Enabled: true, FFmpegPath: "/source/bin/ffmpeg", FFprobePath: "/source/bin/ffprobe"},
	}
	configPath := filepath.Join(root, "config.yaml")
	writeTestConfig(t, configPath, cfg)
	must(t, os.MkdirAll(cfg.Storage.LocalPreviewDir, 0o755))
	cat, err := catalog.Open(cfg.Storage.DBPath)
	must(t, err)
	manager, err := NewManager(Config{Catalog: cat, AppConfig: cfg, ConfigPath: configPath, AppVersion: "v1.2.3", RestartManaged: true})
	if err != nil {
		_ = cat.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close(); _ = cat.Close() })
	return &testBackupEnv{root: root, configPath: configPath, cfg: cfg, cat: cat, manager: manager}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeTestConfig(t *testing.T, path string, cfg *config.Config) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	must(t, err)
	must(t, os.WriteFile(path, data, 0o600))
}

func writeTestFile(t *testing.T, path string, body []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, body, 0o644))
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	if body, err := os.ReadFile(path); err != nil || string(body) != want {
		t.Fatalf("%s = %q err=%v, want %q", path, body, err, want)
	}
}

func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func seedDrive(t *testing.T, cat *catalog.Catalog, id, kind string, creds map[string]string) {
	t.Helper()
	rootID := "0"
	if kind == "localstorage" || kind == "scriptcrawler" {
		rootID = "/"
	}
	must(t, cat.UpsertDrive(context.Background(), &catalog.Drive{ID: id, Kind: kind, Name: id, RootID: rootID, Credentials: creds}))
}

func seedVideo(t *testing.T, cat *catalog.Catalog, v *catalog.Video) {
	t.Helper()
	now := time.Now()
	if v.PublishedAt.IsZero() {
		v.PublishedAt, v.CreatedAt, v.UpdatedAt = now, now, now
	}
	must(t, cat.UpsertVideo(context.Background(), v))
}

func createAndWaitForBackup(t *testing.T, manager *Manager, selection ...BackupSelection) BackupRecord {
	t.Helper()
	_, err := manager.Create(context.Background(), selection...)
	must(t, err)
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		status := manager.Current()
		if status != nil && status.State == "completed" {
			result, err := manager.List(context.Background())
			must(t, err)
			if len(result.Backups) == 0 {
				t.Fatal("backup completed without archive")
			}
			record := result.Backups[0]
			archivePath, _, err := manager.resolveBackup(record.ID)
			must(t, err)
			sum, size, err := hashFile(context.Background(), archivePath)
			must(t, err)
			if sum != record.SHA256 || size != record.Size {
				t.Fatalf("digest mismatch: record=%s/%d file=%s/%d", record.SHA256, record.Size, sum, size)
			}
			return record
		}
		if status != nil && (status.State == "failed" || status.State == "canceled") {
			t.Fatalf("backup ended as %s: %s", status.State, status.Error)
		}
	}
	t.Fatal("timed out waiting for backup")
	return BackupRecord{}
}

func resolveBackupPath(t *testing.T, env *testBackupEnv, recordID string) string {
	t.Helper()
	path, _, err := env.manager.resolveBackup(recordID)
	must(t, err)
	return path
}

func readBackupEntry(t *testing.T, archivePath, name string) []byte {
	t.Helper()
	reader, err := zip.OpenReader(archivePath)
	must(t, err)
	defer reader.Close()
	for _, file := range reader.File {
		if file.Name == name {
			return readZipFile(t, file)
		}
	}
	t.Fatalf("entry %s missing from %s", name, archivePath)
	return nil
}

func prepareAndApplyRestore(t *testing.T, env *testBackupEnv, recordID string) (*AppliedRestore, ValidationReport) {
	t.Helper()
	report, err := env.manager.PrepareRestore(context.Background(), recordID)
	must(t, err)
	env.manager.Close()
	must(t, env.cat.Close())
	applied, err := ApplyPendingRestore(env.root)
	must(t, err)
	if applied == nil {
		t.Fatal("pending restore was not applied")
	}
	return applied, report
}

func applyAndCommitRestore(t *testing.T, env *testBackupEnv, recordID string) (*catalog.Catalog, ValidationReport) {
	t.Helper()
	applied, report := prepareAndApplyRestore(t, env, recordID)
	restored, err := catalog.Open(env.cfg.Storage.DBPath)
	if err != nil {
		_ = RollbackAppliedRestore(applied, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	must(t, CommitAppliedRestore(applied))
	return restored, report
}

func TestCatalogBackupToIncludesUncheckpointedWALData(t *testing.T) {
	env := newTestBackupEnv(t)
	_, err := env.cat.CreateUser(context.Background(), "wal-user", "hash", "user")
	must(t, err)
	if wal, err := os.Stat(env.cfg.Storage.DBPath + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("expected non-empty WAL: info=%v err=%v", wal, err)
	}
	snapshot := filepath.Join(env.root, "snapshot.sqlite")
	must(t, env.cat.BackupTo(context.Background(), snapshot))
	if got := queryInt(t, openSQLite(t, snapshot+"?mode=ro"), `SELECT COUNT(*) FROM users WHERE username = 'wal-user'`); got != 1 {
		t.Fatalf("snapshot user count = %d, want 1", got)
	}
}

func TestFullBackupContentsExclusionsAndRenamedArchiveCompat(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	adminID, err := env.cat.CreateUser(ctx, "backup-admin", "admin-hash", "admin")
	must(t, err)
	_, err = env.cat.CreateUser(ctx, "backup-user", "user-hash", "user")
	must(t, err)
	must(t, env.cat.CreateSession(ctx, "backup-session", time.Hour, adminID))
	for range 3 {
		_, err := env.cat.RecordLoginAttempt(ctx, "203.0.113.31", false, time.Now(), 30*time.Minute, 3)
		must(t, err)
	}
	for rel, body := range map[string]string{
		"previews/cover.jpg": "cover", "previews/teaser.mp4": "teaser", "previews/framesigs/video.fsig": "fsig",
		"uploads/upload.mp4": "upload", "crawler-scripts/crawler.py": "print('ok')",
		"crawler-scripts/import-revision/91Porn.py": "print('v2')", "scriptcrawlers/demo/videos/crawl.mp4": "crawl",
		"scriptcrawlers/demo/.crawl/workspace.tmp": "tmp", "spider91/legacy.mp4": "legacy",
		"previews/ignored.part": "part", "crawler-scripts/__pycache__/ignored.pyc": "pyc", "upload-tmp/ignored.mp4": "tmp",
	} {
		writeTestFile(t, filepath.Join(env.root, rel), []byte(body))
	}
	outside := filepath.Join(env.root, "outside-secret")
	writeTestFile(t, outside, []byte("secret"))
	must(t, os.Symlink(outside, filepath.Join(env.root, "previews", "linked-secret")))

	record := createAndWaitForBackup(t, env.manager)
	if !strings.HasPrefix(record.Name, backupNamePrefix) || strings.HasPrefix(record.Name, legacyBackupNamePrefix) ||
		record.VerificationStatus != "verified" || !ValidSHA256(record.SHA256) {
		t.Fatalf("backup record = %+v", record)
	}
	archivePath := resolveBackupPath(t, env, record.ID)
	reader, err := zip.OpenReader(archivePath)
	must(t, err)
	files := make(map[string]*zip.File, len(reader.File))
	for _, f := range reader.File {
		files[f.Name] = f
	}
	for _, want := range []string{
		"manifest.json", "payload/database.sqlite", "payload/previews/cover.jpg", "payload/previews/teaser.mp4",
		"payload/previews/framesigs/video.fsig", "payload/uploads/upload.mp4", "payload/crawler-scripts/crawler.py",
		"payload/crawler-scripts/import-revision/91Porn.py", "payload/scriptcrawlers/demo/videos/crawl.mp4", "payload/spider91/legacy.mp4",
	} {
		if files[want] == nil {
			t.Errorf("missing %s", want)
		}
	}
	for _, excluded := range []string{
		"payload/config.yaml", "payload/previews/ignored.part", "payload/crawler-scripts/__pycache__/ignored.pyc",
		"payload/previews/linked-secret", "payload/scriptcrawlers/demo/.crawl/workspace.tmp",
	} {
		if files[excluded] != nil {
			t.Errorf("unexpectedly included %s", excluded)
		}
	}
	dbPath := filepath.Join(t.TempDir(), "database.sqlite")
	must(t, os.WriteFile(dbPath, readZipFile(t, files["payload/database.sqlite"]), 0o600))
	must(t, reader.Close())

	db := openSQLite(t, dbPath+"?mode=ro")
	if queryInt(t, db, `SELECT COUNT(*) FROM users WHERE role = 'admin'`) != 1 ||
		queryInt(t, db, `SELECT COUNT(*) FROM users WHERE username = 'backup-user'`) != 1 ||
		queryInt(t, db, `SELECT COUNT(*) FROM admin_sessions`) != 0 ||
		queryInt(t, db, `SELECT COUNT(*) FROM login_failures`) != 0 ||
		queryInt(t, db, `SELECT COUNT(*) FROM banned_login_ips`) != 0 {
		t.Fatal("archived database retained ephemeral auth state or lost users")
	}
	if banned, err := env.cat.IsLoginIPBanned(ctx, "203.0.113.31"); err != nil || !banned {
		t.Fatalf("backup changed live login protection: %v %v", banned, err)
	}
	if m, err := InspectArchive(archivePath); err != nil || m.Selection == nil || !m.Selection.UserInfo {
		t.Fatalf("manifest = %+v err=%v", m, err)
	}
	if cfg, err := config.Load(env.configPath); err != nil || cfg.Server.Listen != env.cfg.Server.Listen {
		t.Fatalf("backup mutated live config: %+v %v", cfg, err)
	}

	// Legacy and current prefixes remain listable and downloadable after rename.
	for _, name := range []string{"video-site-91-full-renamed.zip", "91-backup-renamed.zip"} {
		renamedPath := filepath.Join(env.manager.backupDir, name)
		must(t, os.Rename(archivePath, renamedPath))
		archivePath = renamedPath
		if listed, err := env.manager.List(ctx); err != nil || len(listed.Backups) != 1 || listed.Backups[0].Name != name || listed.Backups[0].VerificationStatus == "invalid" {
			t.Fatalf("list %q = %+v err=%v", name, listed, err)
		}
		file, _, gotName, err := env.manager.OpenBackup(strings.TrimSuffix(name, ".zip"))
		must(t, err)
		_ = file.Close()
		if gotName != name {
			t.Fatalf("OpenBackup = %q, want %q", gotName, name)
		}
	}
}

func TestBackupTaskIsExclusiveCancelableAndRejectsLowDisk(t *testing.T) {
	env := newTestBackupEnv(t)
	writeTestFile(t, filepath.Join(env.root, "uploads", "data.mp4"), bytes.Repeat([]byte("x"), 8<<20))
	_, err := env.manager.Create(context.Background())
	must(t, err)
	if _, err := env.manager.Create(context.Background()); !errors.Is(err, ErrTaskRunning) {
		t.Fatalf("concurrent Create = %v, want ErrTaskRunning", err)
	}
	must(t, env.manager.Cancel())
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if st := env.manager.Current(); st != nil && st.State == "canceled" {
			break
		} else if st != nil && st.State == "completed" {
			t.Fatal("backup completed despite immediate cancellation")
		}
	}
	if st := env.manager.Current(); st == nil || st.State != "canceled" {
		t.Fatalf("status after cancel = %+v", st)
	}
	env.manager.mu.Lock()
	env.manager.estimateUntil = time.Time{}
	env.manager.mu.Unlock()
	env.manager.availableBytes = func(string) (int64, error) { return 1, nil }
	if _, err := env.manager.Create(context.Background()); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("low-disk Create = %v, want ErrInsufficientSpace", err)
	}
}

func TestStartupCleanupAndUploadExpiryPreserveCompletedBackups(t *testing.T) {
	env := newTestBackupEnv(t)
	completedPath := filepath.Join(env.root, "backups", "video-site-91-full-kept.zip")
	interruptedPath := filepath.Join(env.root, "backups", "video-site-91-full-interrupted.zip.part")
	orphanSnapshot := filepath.Join(env.root, ".backup-snapshots", "orphan", "payload", "file")
	writeTestFile(t, completedPath, []byte("completed"))
	writeTestFile(t, interruptedPath, []byte("partial"))
	writeTestFile(t, orphanSnapshot, []byte("snapshot"))

	env.manager.Close()
	restarted, err := NewManager(Config{Catalog: env.cat, AppConfig: env.cfg, ConfigPath: env.configPath, AppVersion: "v1.2.3"})
	must(t, err)
	defer restarted.Close()
	for _, removed := range []string{interruptedPath, orphanSnapshot} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("stale artifact %s survived cleanup: %v", removed, err)
		}
	}
	assertFileContent(t, completedPath, "completed")

	now := time.Unix(1_800_000_000, 0).UTC()
	restarted.now = func() time.Time { return now }
	session, err := restarted.BeginUpload(context.Background(), BeginUploadInput{FileName: "unfinished.zip", Size: 1})
	must(t, err)
	if _, err := restarted.FinalizeUpload(context.Background(), session.ID, strings.Repeat("0", 64)); !errors.Is(err, ErrUploadIncomplete) {
		t.Fatalf("incomplete finalize = %v, want ErrUploadIncomplete", err)
	}
	now = now.Add(UploadTTL + time.Second)
	must(t, restarted.cleanupExpiredUploads())
	if _, err := restarted.UploadStatus(session.ID); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("expired upload = %v, want ErrUploadNotFound", err)
	}
	assertFileContent(t, completedPath, "completed")
}

func TestChunkUploadResumeAndHashMismatchRetry(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	writeTestFile(t, filepath.Join(env.root, "uploads", "large.mp4"), bytes.Repeat([]byte{0x5a}, int(ChunkSize)+4096))
	record := createAndWaitForBackup(t, env.manager)
	archiveBytes, err := os.ReadFile(resolveBackupPath(t, env, record.ID))
	must(t, err)
	archiveHash := sha256Hex(archiveBytes)

	session, err := env.manager.BeginUpload(ctx, BeginUploadInput{FileName: "migration.zip", Size: int64(len(archiveBytes))})
	must(t, err)
	if session.TotalChunks < 2 {
		t.Fatalf("total chunks = %d, want >= 2", session.TotalChunks)
	}
	putChunk := func(mgr *Manager, index int) error {
		start := int64(index) * session.ChunkSize
		_, err := mgr.PutChunk(ctx, session.ID, index, bytes.NewReader(archiveBytes[start:min(start+session.ChunkSize, int64(len(archiveBytes)))]))
		return err
	}
	lastIndex := session.TotalChunks - 1
	errs := make(chan error, 2)
	go func() { errs <- putChunk(env.manager, lastIndex) }()
	go func() { errs <- putChunk(env.manager, 0) }()
	for range 2 {
		must(t, <-errs)
	}
	must(t, putChunk(env.manager, 0)) // idempotent repeat

	env.manager.Close()
	resumed, err := NewManager(Config{Catalog: env.cat, AppConfig: env.cfg, ConfigPath: env.configPath, AppVersion: "v1.2.3", RestartManaged: true})
	must(t, err)
	defer resumed.Close()
	if status, err := resumed.UploadStatus(session.ID); err != nil || len(status.Received) != 2 {
		t.Fatalf("resumed status = %+v err=%v", status, err)
	}
	for i := 1; i < lastIndex; i++ {
		must(t, putChunk(resumed, i))
	}

	// Corrupt byte on disk: failed whole-file SHA-256 clears checkpoints and allows full retry.
	part, err := os.OpenFile(resumed.uploadPartPath(session.ID), os.O_WRONLY, 0o600)
	must(t, err)
	_, err = part.WriteAt([]byte{archiveBytes[0] ^ 0xff}, 0)
	must(t, err)
	must(t, part.Close())
	if _, err := resumed.FinalizeUpload(ctx, session.ID, archiveHash); err == nil {
		t.Fatal("corrupt upload finalized")
	}
	if st, err := resumed.UploadStatus(session.ID); err != nil || st.State != "uploading" || len(st.Received) != 0 {
		t.Fatalf("status after mismatch = %+v err=%v", st, err)
	}
	for i := 0; i < session.TotalChunks; i++ {
		must(t, putChunk(resumed, i))
	}
	if imported, err := resumed.FinalizeUpload(ctx, session.ID, archiveHash); err != nil || !imported.Imported || imported.VerificationStatus != "verified" {
		t.Fatalf("retransmitted finalize = %+v err=%v", imported, err)
	}
}

func TestRangeUploadAndCancelInterruptsActiveStream(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	writeTestFile(t, filepath.Join(env.root, "uploads", "range.mp4"), []byte("range-upload"))
	record := createAndWaitForBackup(t, env.manager)
	archiveBytes, err := os.ReadFile(resolveBackupPath(t, env, record.ID))
	must(t, err)

	session, err := env.manager.BeginRangeUpload(ctx, BeginUploadInput{FileName: "transfer.zip", Size: int64(len(archiveBytes)), SHA256: sha256Hex(archiveBytes)}, 16<<20)
	must(t, err)
	var streamed int64
	updated, wrote, err := env.manager.PutRange(ctx, session.ID, 0, bytes.NewReader(archiveBytes), func(n int64) { streamed += n })
	if err != nil || !wrote || streamed != int64(len(archiveBytes)) || len(updated.Received) != 1 {
		t.Fatalf("PutRange = wrote:%v streamed:%d err:%v", wrote, streamed, err)
	}
	if _, wrote, err := env.manager.PutRange(ctx, session.ID, 0, bytes.NewReader(archiveBytes), nil); err != nil || wrote {
		t.Fatalf("idempotent PutRange = wrote:%v err:%v", wrote, err)
	}
	if imported, err := env.manager.FinalizeUpload(ctx, session.ID, sha256Hex(archiveBytes)); err != nil || !imported.Imported || !strings.EqualFold(imported.SHA256, record.SHA256) {
		t.Fatalf("imported = %+v err=%v", imported, err)
	}

	// Cancel interrupts an in-flight streaming range and removes staging.
	active, err := env.manager.BeginRangeUpload(ctx, BeginUploadInput{FileName: "cancel.zip", Size: 16 << 20, SHA256: strings.Repeat("a", 64)}, 16<<20)
	must(t, err)
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	started, result, writeDone := make(chan struct{}, 1), make(chan error, 1), make(chan error, 1)
	go func() {
		_, wrote, e := env.manager.PutRange(ctx, active.ID, 0, reader, func(int64) {
			select {
			case started <- struct{}{}:
			default:
			}
		})
		if e == nil && wrote {
			e = errors.New("canceled range wrote")
		}
		result <- e
	}()
	go func() { _, e := writer.Write(make([]byte, 1<<20)); writeDone <- e }()
	<-started
	must(t, env.manager.CancelUpload(active.ID))
	if <-result == nil {
		t.Fatal("canceled range returned nil")
	}
	<-writeDone
	if _, err := env.manager.UploadStatus(active.ID); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("canceled upload status = %v", err)
	}
}
