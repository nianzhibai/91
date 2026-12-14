package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/atomicfile"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

type rawZipEntry struct {
	name string
	body []byte
	mode os.FileMode
}

func readZipFile(t *testing.T, file *zip.File) []byte {
	t.Helper()
	if file == nil {
		t.Fatal("ZIP entry missing")
	}
	in, err := file.Open()
	must(t, err)
	defer in.Close()
	body, err := io.ReadAll(in)
	must(t, err)
	return body
}

func writeRawZip(t *testing.T, path string, entries []rawZipEntry) {
	t.Helper()
	out, err := os.Create(path)
	must(t, err)
	w := zip.NewWriter(out)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		f, err := w.CreateHeader(h)
		must(t, err)
		_, err = f.Write(e.body)
		must(t, err)
	}
	must(t, w.Close())
	must(t, out.Close())
}

func writePayloadArchive(t *testing.T, archivePath string, payload []rawZipEntry) {
	t.Helper()
	sel := FullBackupSelection()
	m := Manifest{
		FormatVersion: FormatVersion, AppVersion: "v1.2.3", CreatedAt: time.Now().UTC(),
		SourceDataRoot: "/source/data", SourcePreview: "/source/data/previews",
		Included: includedForSelection(sel, false), Selection: &sel, FileCount: len(payload),
	}
	for _, e := range payload {
		m.Files = append(m.Files, ManifestFile{Path: e.name, Size: int64(len(e.body)), SHA256: sha256Hex(e.body), Mode: 0o600})
		m.TotalSize += int64(len(e.body))
	}
	body, err := json.Marshal(m)
	must(t, err)
	writeRawZip(t, archivePath, append([]rawZipEntry{{name: manifestName, body: body}}, payload...))
}

func rewriteZip(t *testing.T, src, dst string, mutate func(string, []byte) []byte) {
	t.Helper()
	r, err := zip.OpenReader(src)
	must(t, err)
	defer r.Close()
	out, err := os.Create(dst)
	must(t, err)
	w := zip.NewWriter(out)
	for _, sf := range r.File {
		h := sf.FileHeader
		f, err := w.CreateHeader(&h)
		must(t, err)
		if !sf.FileInfo().IsDir() {
			_, err = f.Write(mutate(sf.Name, readZipFile(t, sf)))
			must(t, err)
		}
	}
	must(t, w.Close())
	must(t, out.Close())
}

func rewriteManifest(t *testing.T, src, dst string, mutate func(*Manifest)) {
	t.Helper()
	rewriteZip(t, src, dst, func(name string, body []byte) []byte {
		if name != manifestName {
			return body
		}
		var m Manifest
		must(t, json.Unmarshal(body, &m))
		mutate(&m)
		updated, err := json.Marshal(m)
		must(t, err)
		return updated
	})
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func TestVerifyArchiveRejectsUnsafeTamperedAndNewerArchives(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	writeTestFile(t, filepath.Join(env.root, "uploads", "safe.mp4"), []byte("safe"))
	validPath := resolveBackupPath(t, env, createAndWaitForBackup(t, env.manager).ID)

	var last OperationProgress
	verified, err := VerifyArchive(ctx, validPath, VerifyOptions{CurrentVersion: "v1.2.3", Progress: func(p OperationProgress) { last = p }})
	must(t, err)
	if last.Phase != "database" || last.ProcessedBytes != verified.Manifest.TotalSize || last.ProcessedFiles != verified.Manifest.FileCount {
		t.Fatalf("final verify progress = %+v, manifest = %+v", last, verified.Manifest)
	}

	badZips := map[string]string{
		"traversal": filepath.Join(env.root, "t.zip"), "duplicate": filepath.Join(env.root, "d.zip"),
		"symlink": filepath.Join(env.root, "s.zip"), "corrupt": filepath.Join(env.root, "c.zip"),
		"tampered": filepath.Join(env.root, "m.zip"), "newer": filepath.Join(env.root, "n.zip"),
	}
	writeRawZip(t, badZips["traversal"], []rawZipEntry{{name: manifestName, body: []byte(`{"formatVersion":3,"fileCount":1,"totalSize":1}`)}, {name: "../escape", body: []byte("x")}})
	writeRawZip(t, badZips["duplicate"], []rawZipEntry{{name: manifestName, body: []byte(`{"formatVersion":3,"fileCount":1,"totalSize":1}`)}, {name: "payload/database.sqlite", body: []byte("a")}, {name: "payload/database.sqlite", body: []byte("b")}})
	writeRawZip(t, badZips["symlink"], []rawZipEntry{{name: manifestName, body: []byte(`{"formatVersion":3,"fileCount":1,"totalSize":6}`)}, {name: "payload/previews/link", body: []byte("target"), mode: os.ModeSymlink | 0o777}})
	writePayloadArchive(t, badZips["corrupt"], []rawZipEntry{{name: "payload/database.sqlite", body: []byte("not sqlite")}})
	rewriteZip(t, validPath, badZips["tampered"], func(name string, body []byte) []byte {
		if name == "payload/database.sqlite" {
			return append(body, '#')
		}
		return body
	})
	rewriteManifest(t, validPath, badZips["newer"], func(m *Manifest) { m.AppVersion = "v99.0.0" })
	for name, path := range badZips {
		if _, err := VerifyArchive(ctx, path, VerifyOptions{CurrentVersion: "v1.2.3"}); err == nil {
			t.Fatalf("%s archive accepted", name)
		}
	}

	// Selected-file snapshotting must not follow escaping parent symlinks.
	selRoot, selDst, outside := filepath.Join(t.TempDir(), "r"), filepath.Join(t.TempDir(), "s"), filepath.Join(t.TempDir(), "o")
	writeTestFile(t, filepath.Join(outside, "secret.mp4"), []byte("secret"))
	must(t, os.MkdirAll(selRoot, 0o755))
	must(t, os.Symlink(outside, filepath.Join(selRoot, "escaped")))
	must(t, snapshotSelectedFile(ctx, selRoot, selDst, filepath.Join(selRoot, "escaped", "secret.mp4")))
	if _, err := os.Stat(filepath.Join(selDst, "escaped", "secret.mp4")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink copied: %v", err)
	}

	// Separate file and directory entry count limits.
	must(t, validateArchiveEntryCounts(maxArchiveFiles+1, maxArchiveDirectories))
	if validateArchiveEntryCounts(maxArchiveFiles+2, 0) == nil || validateArchiveEntryCounts(1, maxArchiveDirectories+1) == nil {
		t.Fatal("oversized file or directory counts accepted")
	}
	tooManyDirs := filepath.Join(t.TempDir(), "dirs.zip")
	entries := make([]rawZipEntry, 0, maxArchiveDirectories+2)
	entries = append(entries, rawZipEntry{name: manifestName, body: []byte(`{"formatVersion":3,"fileCount":0,"totalSize":0}`)})
	for i := 0; i <= maxArchiveDirectories; i++ {
		entries = append(entries, rawZipEntry{name: fmt.Sprintf("payload/previews/d-%04d/", i), mode: os.ModeDir | 0o755})
	}
	writeRawZip(t, tooManyDirs, entries)
	if _, err := InspectArchive(tooManyDirs); err == nil {
		t.Fatal("oversized directory set accepted")
	}
}

func TestVerifyArchiveRejectsProtocolAndScopeViolations(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	writeTestFile(t, filepath.Join(env.root, "uploads", "scope.mp4"), []byte("scope"))
	fullPath := resolveBackupPath(t, env, createAndWaitForBackup(t, env.manager).ID)

	for _, tc := range []struct {
		id     string
		mutate func(*Manifest)
	}{
		{"video-site-91-full-v1", func(m *Manifest) { m.FormatVersion = 1 }},
		{"video-site-91-full-v2", func(m *Manifest) { m.FormatVersion = 2 }},
		{"video-site-91-full-nosel", func(m *Manifest) { m.Selection = nil }},
	} {
		dst := filepath.Join(env.manager.backupDir, tc.id+".zip")
		rewriteManifest(t, fullPath, dst, tc.mutate)
		if _, err := InspectArchive(dst); err == nil {
			t.Fatalf("%s accepted by InspectArchive", tc.id)
		}
		if _, err := env.manager.PrepareRestore(ctx, tc.id); err == nil {
			t.Fatalf("%s accepted by PrepareRestore", tc.id)
		}
	}

	badInc := filepath.Join(env.root, "bad-included.zip")
	rewriteManifest(t, fullPath, badInc, func(m *Manifest) { m.Included = []string{"database"} })
	if _, err := VerifyArchive(ctx, badInc, VerifyOptions{CurrentVersion: "v1.2.3"}); err == nil {
		t.Fatal("incomplete included declaration accepted")
	}

	seedDrive(t, env.cat, "cloud", "quark", nil)
	tag, err := env.cat.EnsureTag(ctx, "empty-tag", "user")
	must(t, err)
	seedVideo(t, env.cat, &catalog.Video{ID: "cloud-video", DriveID: "cloud", FileID: "f", Title: "V", Size: 5})
	cloudPath := resolveBackupPath(t, env, createAndWaitForBackup(t, env.manager, BackupSelection{CloudDrives: true}).ID)

	mismatch := filepath.Join(env.root, "scope-mismatch.zip")
	rewriteManifest(t, cloudPath, mismatch, func(m *Manifest) {
		sel := BackupSelection{UserInfo: true}
		m.Selection, m.Included = &sel, []string{"database"}
	})
	if _, err := VerifyArchive(ctx, mismatch, VerifyOptions{CurrentVersion: "v1.2.3"}); err == nil {
		t.Fatal("rows outside selection accepted")
	}

	// Empty tags accepted; dangling video_tags and dropped required tables rejected.
	dbPath := filepath.Join(t.TempDir(), "scope.sqlite")
	must(t, os.WriteFile(dbPath, readBackupEntry(t, cloudPath, "payload/database.sqlite"), 0o600))
	sel := BackupSelection{CloudDrives: true}
	must(t, validateArchiveDatabaseScope(ctx, dbPath, Manifest{Selection: &sel}))
	db := openSQLite(t, dbPath)
	for _, bad := range []struct {
		vid string
		tid int64
	}{{"missing-video", tag.ID}, {"cloud-video", tag.ID + 1000}} {
		_, err := db.Exec(`DELETE FROM video_tags; INSERT INTO video_tags(video_id, tag_id, source, created_at) VALUES (?, ?, 'auto', 1)`, bad.vid, bad.tid)
		must(t, err)
		if validateArchiveDatabaseScope(ctx, dbPath, Manifest{Selection: &sel}) == nil {
			t.Fatalf("dangling video_tags (%s, %d) accepted", bad.vid, bad.tid)
		}
	}
	_, err = db.Exec(`DELETE FROM video_tags; DROP TABLE video_reaction_visits`)
	must(t, err)
	must(t, db.Close())
	dbBytes, err := os.ReadFile(dbPath)
	must(t, err)
	missingTable := filepath.Join(env.root, "missing-table.zip")
	writePayloadArchive(t, missingTable, []rawZipEntry{{name: "payload/database.sqlite", body: dbBytes}})
	if _, err := VerifyArchive(ctx, missingTable, VerifyOptions{CurrentVersion: "v1.2.3"}); err == nil || !strings.Contains(err.Error(), "video_reaction_visits") {
		t.Fatalf("missing required table error = %v", err)
	}
}

func TestRestoreMarkerLimitsAndJSONSidecarBounds(t *testing.T) {
	dataRoot := t.TempDir()
	marker := restoreMarker{
		MarkerVersion: 1, BackupID: backupNamePrefix + "marker", DataRoot: dataRoot,
		StageRoot: filepath.Join(dataRoot, restoreStageDirName, "s1"), State: "pending",
		Operations: []restoreSwitch{{
			Name: "database", Kind: "file", Target: filepath.Join(dataRoot, "91.db"),
			Staged: filepath.Join(dataRoot, ".91.db.restore-stage-s1"), Rollback: filepath.Join(dataRoot, ".91.db.restore-rollback-s1"), State: "pending",
		}},
	}
	must(t, validateRestoreMarker(marker, dataRoot))
	unsafe := marker
	unsafe.StageRoot = filepath.Dir(dataRoot)
	if validateRestoreMarker(unsafe, dataRoot) == nil || validateRestoreOperationCount(maxRestoreOperations+1) == nil ||
		manifestRestoreOperationCount(Manifest{Included: []string{"database", "previews", "uploads"}, LocalStorage: make([]LocalStorageRoot, maxRestoreOperations)}) <= maxRestoreOperations {
		t.Fatal("restore marker bounds failed")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")
	must(t, atomicfile.WriteJSON(p, map[string]int{"g": 1}, 0o600))
	must(t, atomicfile.WriteJSON(p, map[string]int{"g": 2}, 0o600))
	var state map[string]int
	must(t, readJSONFile(p, &state))
	if state["g"] != 2 {
		t.Fatalf("generation = %d", state["g"])
	}
	oversized := filepath.Join(dir, "oversized.json")
	f, err := os.OpenFile(oversized, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	must(t, err)
	must(t, f.Truncate(maxJSONSidecarBytes+1))
	must(t, f.Close())
	if err := readJSONFile(oversized, &state); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized sidecar error = %v", err)
	}
}

func TestSelectiveBackupRemovesExcludedSecretsFromSQLiteBytes(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	pwSecret, tokSecret := "pw-"+strings.Repeat("p", 3000), "tok-"+strings.Repeat("d", 3000)
	_, err := env.cat.CreateUser(ctx, "excluded", pwSecret, "user")
	must(t, err)
	seedDrive(t, env.cat, "excluded-local", "localstorage", map[string]string{"path": filepath.Join(env.root, "local"), "token": tokSecret})
	seedDrive(t, env.cat, "selected-cloud", "quark", nil)

	record := createAndWaitForBackup(t, env.manager, BackupSelection{CloudDrives: true})
	dbBytes := readBackupEntry(t, resolveBackupPath(t, env, record.ID), "payload/database.sqlite")
	if bytes.Contains(dbBytes, []byte(pwSecret)) || bytes.Contains(dbBytes, []byte(tokSecret)) {
		t.Fatal("excluded secret leaked into compacted SQLite bytes")
	}
}

func TestTelegramAndYTDLPBackupSanitizeCredentialsAndRuntimeState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "source.db")
	c, err := catalog.Open(path)
	must(t, err)
	defer c.Close()

	db := openSQLite(t, path)
	_, err = db.Exec(`INSERT INTO telegram_settings(id,config,bot_token,api_id,api_hash,version) VALUES(1,'{"enabled":true}','123:PRIVATE_TOKEN',1234,'PRIVATE_API_HASH','legacy')`)
	must(t, err)
	_, err = c.TelegramPaused(ctx, 123)
	must(t, err)
	must(t, c.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: 1, ChatID: 42, MessageID: 1, SenderID: 42},
		&catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: "PRIVATE_ID", UniqueID: "stable"}, "tg-job", "video", 100))
	must(t, c.StageTelegramMediaGroupUpdate(ctx, catalog.TelegramMediaGroupUpdate{BotID: 123, ChatID: 42, MessageID: 2, UpdateID: 2, MediaGroupID: "album", Payload: `{"caption":"PRIVATE_ALBUM"}`}))
	seedVideo(t, c, &catalog.Video{ID: "local-upload-video", DriveID: "local-upload", FileID: "video.mp4", Title: "video"})
	_, err = db.Exec(`UPDATE remote_upload_jobs SET state='completed',completed_video_id='local-upload-video'; UPDATE telegram_files SET video_id='local-upload-video';
		INSERT INTO telegram_upload_cleanups(video_id,source_drive_id,source_file_id,size_bytes,mod_time_ns,file_identity,created_at,updated_at) VALUES('m','telegram-local','old.media',5,123,'PRIVATE_IDENT',1,1)`)
	must(t, err)

	must(t, c.AcceptTelegramExternalLink(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: 10, ChatID: 42, MessageID: 10, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://youtube.com/watch?v=PRIVATE_URL", StorageTarget: catalog.TelegramLocalDriveID}, "yt-1", "YouTube", 100))
	must(t, c.TransitionRemoteUploadJob(ctx, "yt-1", catalog.RemoteUploadQueued, catalog.RemoteUploadDownloading))
	_, err = c.ClaimExternalMediaSource(ctx, "yt-1", "Youtube", "vid123", "Title", "YouTube", &catalog.YTDLPSource{URL: "https://youtube.com/watch?v=PRIVATE_URL"})
	must(t, err)
	_, err = c.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: "yt-1.media", JobID: "yt-1"})
	must(t, err)
	must(t, c.TransitionRemoteUploadJob(ctx, "yt-1", catalog.RemoteUploadDownloading, catalog.RemoteUploadSaving))
	must(t, c.FinalizeRemoteUpload(ctx, "yt-1", &catalog.Video{ID: "tg-yt-1", DriveID: catalog.TelegramLocalDriveID, FileID: "yt-1.media", FileName: "T.mp4", Title: "T", Size: 123}, nil, nil))

	for _, includeUploads := range []bool{false, true} {
		snapshot := filepath.Join(t.TempDir(), "snap.db")
		must(t, c.BackupTo(ctx, snapshot))
		_, err = filterSnapshotDatabase(ctx, snapshot, BackupSelection{UploadStorage: includeUploads, UserInfo: !includeUploads})
		must(t, err)
		must(t, compactSnapshotDatabase(ctx, snapshot))

		archive := openSQLite(t, snapshot)
		for _, table := range []string{"telegram_settings", "telegram_connections", "telegram_receipts", "telegram_media_group_updates", "telegram_upload_cleanups"} {
			if queryInt(t, archive, `SELECT COUNT(*) FROM `+table) != 0 {
				t.Fatalf("%s not cleared", table)
			}
		}
		want := map[bool]int{false: 0, true: 1}[includeUploads]
		if queryInt(t, archive, `SELECT COUNT(*) FROM telegram_files`) != want || queryInt(t, archive, `SELECT COUNT(*) FROM external_media_sources`) != want {
			t.Fatalf("upload-scoped mappings mismatch for includeUploads=%v", includeUploads)
		}
		raw, err := os.ReadFile(snapshot)
		must(t, err)
		for _, secret := range []string{"PRIVATE_TOKEN", "PRIVATE_API_HASH", "PRIVATE_ALBUM", "PRIVATE_IDENT", "PRIVATE_URL"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("secret %s leaked into compacted snapshot", secret)
			}
		}
		if includeUploads {
			var id, payload string
			must(t, archive.QueryRow(`SELECT file_id FROM telegram_files`).Scan(&id))
			must(t, archive.QueryRow(`SELECT source_payload FROM remote_upload_jobs WHERE id='tg-job'`).Scan(&payload))
			if id != "" || payload != "" {
				t.Fatal("downloadable source retained in archive")
			}
			// Selective restore merges external_media_sources.
			targetPath := filepath.Join(t.TempDir(), "target.db")
			tc, err := catalog.Open(targetPath)
			must(t, err)
			must(t, tc.Close())
			must(t, mergeSelectiveRestoreDatabase(ctx, targetPath, snapshot, BackupSelection{UploadStorage: true}))
			restored, err := catalog.Open(targetPath)
			must(t, err)
			defer restored.Close()
			if vid, err := restored.ExternalMediaVideoID(ctx, "youtube", "vid123"); err != nil || vid != "tg-yt-1" {
				t.Fatalf("restored external_media_sources = %q err=%v", vid, err)
			}
		}
	}
	if priv, err := c.GetTelegramSettings(ctx); err != nil || priv.BotToken != "123:PRIVATE_TOKEN" {
		t.Fatal("backup altered live telegram credentials")
	}
	for _, table := range []string{"telegram_receipts", "telegram_media_group_updates", "telegram_upload_cleanups"} {
		if queryInt(t, db, `SELECT COUNT(*) FROM `+table) == 0 {
			t.Fatalf("sanitization altered live %s", table)
		}
	}
}
