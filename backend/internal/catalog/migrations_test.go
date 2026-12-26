package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func seedRetiredAVSeries(t *testing.T, cat *Catalog, label string) Tag {
	t.Helper()
	ctx := context.Background()
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO tags (label, match_rules, source, origin, created_at, updated_at)
VALUES (?, '{}', 'generated', 'av_series', 1, 1)`, label); err != nil {
		t.Fatal(err)
	}
	tag, err := cat.getTagByLabel(ctx, label)
	if err != nil {
		t.Fatal(err)
	}
	return tag
}

func TestOpenMigratesLegacyVideoSchemaAndRetiredColumns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	nowMS := time.Now().UnixMilli()
	if _, err := raw.Exec(`
CREATE TABLE videos (
	id TEXT PRIMARY KEY, drive_id TEXT NOT NULL, file_id TEXT NOT NULL, content_hash TEXT DEFAULT '',
	parent_id TEXT, title TEXT NOT NULL, author TEXT, tags TEXT, duration_seconds INTEGER DEFAULT 0,
	size_bytes INTEGER DEFAULT 0, ext TEXT, quality TEXT, thumbnail_url TEXT, preview_file_id TEXT,
	preview_local TEXT, preview_status TEXT DEFAULT 'pending', views INTEGER DEFAULT 0,
	favorites INTEGER DEFAULT 0, comments INTEGER DEFAULT 0, likes INTEGER DEFAULT 0, dislikes INTEGER DEFAULT 0,
	category TEXT, tags_manual INTEGER DEFAULT 0, badges TEXT, description TEXT,
	transcode_status TEXT DEFAULT '', transcode_error TEXT DEFAULT '', transcoded_file_id TEXT DEFAULT '', transcoded_size INTEGER DEFAULT 0,
	llm_tagged_at INTEGER DEFAULT 0,
	published_at INTEGER NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE INDEX idx_legacy_videos_category ON videos(category);
CREATE INDEX idx_legacy_videos_description ON videos(description);
CREATE TABLE drives (
	id TEXT PRIMARY KEY, kind TEXT NOT NULL, name TEXT NOT NULL, root_id TEXT DEFAULT '', scan_root_id TEXT DEFAULT '',
	credentials TEXT DEFAULT '{}', status TEXT DEFAULT 'ok', last_error TEXT DEFAULT '', skip_dir_ids TEXT DEFAULT '[]',
	teaser_enabled INTEGER NOT NULL DEFAULT 0, created_at INTEGER DEFAULT 0, updated_at INTEGER DEFAULT 0
);
INSERT INTO drives (id, kind, name, root_id, credentials, skip_dir_ids, teaser_enabled)
VALUES ('drive', 'onedrive', 'OD', 'root', '{"refresh_token":"keep"}', '["skip"]', 1);
CREATE TABLE tags (
	id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT NOT NULL UNIQUE, aliases TEXT NOT NULL DEFAULT '[]',
	match_rules TEXT NOT NULL DEFAULT '{}', source TEXT NOT NULL DEFAULT 'user', origin TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
INSERT INTO tags (id, label, aliases, match_rules, source, created_at, updated_at)
VALUES (1, '旅行', '["旅游"]', '{"keywords":["旅行"]}', 'user', 1, 1),
       (2, 'legacy-ai', '[]', '{}', 'user', 1, 1);
CREATE TABLE video_tags (
	video_id TEXT NOT NULL, tag_id INTEGER NOT NULL, source TEXT NOT NULL DEFAULT 'auto',
	evidence TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, PRIMARY KEY (video_id, tag_id)
);
INSERT INTO video_tags (video_id, tag_id, source, evidence, created_at)
VALUES ('legacy-video', 2, 'llm', 'retired', 1);
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at INTEGER NOT NULL);
INSERT INTO settings (key, value, updated_at) VALUES
	('preview.enabled', '0', 1), ('drives.teaser_enabled.default_open_migrated', '0', 1),
	('tags.auto_generate_enabled', '1', 1);
`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
INSERT INTO videos (
	id, drive_id, file_id, content_hash, parent_id, title, author, tags, duration_seconds, size_bytes,
	ext, quality, thumbnail_url, preview_file_id, preview_local, preview_status, views, category,
	description, transcode_status, published_at, created_at, updated_at
) VALUES (
	'legacy-video', 'drive', 'file-legacy', 'hash-legacy', 'parent-1', 'Legacy Video', 'Legacy Author', '["旧标签"]',
	180, 1024, 'mp4', 'HD', '/thumb.jpg', 'preview-file', '/preview.mp4', 'ready', 7, 'legacy-category',
	'legacy description', 'ready', ?, ?, ?
)`, nowMS, nowMS, nowMS); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// Open twice to verify idempotent upgrade.
	for pass := range 2 {
		cat := openTestCatalogAt(t, path)
		for _, col := range []string{"category", "quality", "description", "transcode_status", "transcode_error", "transcoded_file_id", "transcoded_size", "llm_tagged_at"} {
			if hasTableColumn(t, cat, "videos", col) {
				t.Fatalf("pass %d: retired column videos.%s remained", pass, col)
			}
		}
		if hasTableColumn(t, cat, "drives", "teaser_enabled") || hasTableColumn(t, cat, "tags", "aliases") {
			t.Fatalf("pass %d: retired drives.teaser_enabled or tags.aliases remained", pass)
		}
		if hasIndex(t, cat, "idx_legacy_videos_category") {
			t.Fatalf("pass %d: legacy category index remained", pass)
		}
		for _, idx := range []string{"idx_videos_drive", "idx_videos_pub", "idx_videos_views", "idx_videos_crawler_upload"} {
			if !hasIndex(t, cat, idx) {
				t.Fatalf("pass %d: expected index %s missing", pass, idx)
			}
		}
		got, err := cat.GetVideo(ctx, "legacy-video")
		if err != nil || got.Title != "Legacy Video" || got.Author != "Legacy Author" || got.Views != 7 || got.ThumbnailUpdatedAt.UnixMilli() != nowMS {
			t.Fatalf("pass %d: migrated video = %+v err=%v", pass, got, err)
		}
		// Legacy JSON tags without relations must NOT be backfilled, and retired llm tags must be gone.
		if len(got.Tags) != 0 {
			t.Fatalf("pass %d: migrated video tags = %v, want empty", pass, got.Tags)
		}
		if drive, err := cat.GetDrive(ctx, "drive"); err != nil || drive.Credentials["refresh_token"] != "keep" || !slices.Equal(drive.SkipDirIDs, []string{"skip"}) {
			t.Fatalf("pass %d: migrated drive = %+v err=%v", pass, drive, err)
		}
		for _, key := range []string{"preview.enabled", "drives.teaser_enabled.default_open_migrated", "tags.auto_generate_enabled"} {
			if val, err := cat.GetSetting(ctx, key, "missing"); err != nil || val != "missing" {
				t.Fatalf("pass %d: retired setting %s=%q err=%v", pass, key, val, err)
			}
		}
		// Retired tag aliases must no longer match, while keywords still match.
		if matched, err := cat.MatchTags(ctx, "旅游"); err != nil || len(matched) != 0 {
			t.Fatalf("pass %d: retired alias matched %v err=%v", pass, matched, err)
		}
		if matched, err := cat.MatchTags(ctx, "旅行日记"); err != nil || !slices.Equal(matched, []string{"旅行"}) {
			t.Fatalf("pass %d: keyword match = %v err=%v", pass, matched, err)
		}
		_ = cat.Close()
	}
}

func TestBuiltinTagsMigrateToUserTagsAndRollBackOnFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Fresh catalog starts with zero tags even after maintenance.
	fresh, _ := openTestCatalog(t)
	if err := fresh.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if tags, err := fresh.ListTags(ctx); err != nil || len(tags) != 0 {
		t.Fatalf("fresh catalog tags = %+v err=%v, want empty", tags, err)
	}

	// Legacy builtin/system tags convert to user tags without altering rules, assignments, or manual locks.
	path := filepath.Join(t.TempDir(), "builtin.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(schemaSQL + `
INSERT INTO tags (id,label,match_rules,source,origin,created_at,updated_at) VALUES
 (21,'我的关键词','{"keywords":["custom phrase"]}','builtin','',1,2),
 (22,'臀','{"keywords":["custom-only"]}',' SYSTEM ','',3,4),
 (23,'AV','{"matchAvCode":true,"avCodePrefixes":["SSNI","FHD"]}','builtin','',5,6),
 (25,'爬虫来源','{}','generated','crawler',9,10);
INSERT INTO videos (id,drive_id,file_id,title,tags,tags_manual,published_at,created_at,updated_at)
 VALUES ('legacy','drive','file','custom phrase SSNI-001','["我的关键词","臀","AV","爬虫来源"]',1,1,1,1);
INSERT INTO video_tags (video_id,tag_id,source,evidence,created_at) VALUES
 ('legacy',21,'auto','标题:custom phrase',11),
 ('legacy',22,'manual','人工分类',12),
 ('legacy',23,'auto','标题:SSNI-001',13),
 ('legacy',25,'crawler','爬虫:爬虫来源',14);
INSERT INTO settings (key,value,updated_at) VALUES ('tags.builtin_pack_enabled','false',1);`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_ = raw.Close()

	cat := openTestCatalogAt(t, path)
	for label, wantID := range map[string]int64{"我的关键词": 21, "臀": 22, "AV": 23} {
		tag, err := cat.getTagByLabel(ctx, label)
		if err != nil || tag.ID != wantID || tag.Source != "user" {
			t.Fatalf("migrated tag %s = %+v err=%v", label, tag, err)
		}
	}
	if v := loadStoredVideo(t, cat, "legacy"); !slices.Equal(v.Tags, []string{"我的关键词", "臀", "AV", "爬虫来源"}) || !cat.hasManualTags(ctx, "legacy") {
		t.Fatalf("legacy video changed: %+v", v)
	}
	if val, err := cat.GetSetting(ctx, "tags.builtin_pack_enabled", "missing"); err != nil || val != "missing" {
		t.Fatalf("retired setting remained: %q %v", val, err)
	}

	// Failure mid-conversion rolls back both tag updates and setting cleanup.
	rb, _ := openTestCatalog(t)
	execSQL(t, rb, `
INSERT INTO tags (label,match_rules,source,created_at,updated_at) VALUES
 ('first','{"keywords":["first"]}','builtin',1,1),('second','{}','builtin',1,1);
INSERT INTO settings (key,value,updated_at) VALUES ('tags.builtin_pack_enabled','true',1);
CREATE TRIGGER reject_tag_conv BEFORE UPDATE OF source ON tags
WHEN OLD.label='second' BEGIN SELECT RAISE(ABORT,'injected'); END;`)
	if err := rb.normalizeStoredTagSources(ctx); err == nil {
		t.Fatal("expected migration failure")
	}
	var count int
	if err := rb.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tags WHERE source='builtin'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("partial conversion: count=%d err=%v", count, err)
	}
	if val, err := rb.GetSetting(ctx, "tags.builtin_pack_enabled", ""); err != nil || val != "true" {
		t.Fatalf("failed migration removed setting: %q %v", val, err)
	}
}

func TestAVSeriesRetirementMigratesAndRollsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "avseries.db")
	cat := openTestCatalogAt(t, path)
	seedTagRules(t, cat)
	ssni := seedRetiredAVSeries(t, cat, "SSNI")
	seedRetiredAVSeries(t, cat, "FINAL")
	user, err := cat.EnsureTag(ctx, "OBA", "user")
	if err != nil {
		t.Fatal(err)
	}
	crawler, err := cat.EnsureCrawlerTag(ctx, "FC2PPV")
	if err != nil {
		t.Fatal(err)
	}
	seedTestVideos(t, cat,
		&Video{ID: "auto-series"},
		&Video{ID: "manual-series"},
		&Video{ID: "user-prefix"},
		&Video{ID: "crawler-prefix"},
	)
	if err := cat.SetManualVideoTags(ctx, "manual-series", []string{"SSNI", "OBA"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.insertVideoTag(ctx, "auto-series", ssni.ID, "auto", "标题:SSNI-001"); err != nil {
		t.Fatal(err)
	}
	if err := cat.syncVideoTagsJSON(ctx, "auto-series", false); err != nil {
		t.Fatal(err)
	}
	if err := cat.SetManualVideoTags(ctx, "user-prefix", []string{user.Label}); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.EnsureCrawlerTagForVideo(ctx, "crawler-prefix", crawler.Label); err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()

	// Reopening migrates retired av_series into AV while preserving user/crawler tags and manual lock.
	cat = openTestCatalogAt(t, path)
	for id, want := range map[string][]string{
		"auto-series": {"AV"}, "manual-series": {"AV", "OBA"},
		"user-prefix": {"OBA"}, "crawler-prefix": {"FC2PPV"},
	} {
		if v := loadStoredVideo(t, cat, id); !slices.Equal(v.Tags, want) {
			t.Fatalf("%s tags = %v, want %v", id, v.Tags, want)
		}
	}
	if !cat.hasManualTags(ctx, "manual-series") {
		t.Fatal("migration unlocked manual-series")
	}
	for _, retired := range []string{"SSNI", "FINAL"} {
		if _, err := cat.getTagByLabel(ctx, retired); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("retired %s remained: %v", retired, err)
		}
	}

	// Disabled/deleted AV must not be restored when retiring av_series.
	dis, _ := openTestCatalog(t)
	seedTagRules(t, dis)
	av := mustTag(t, ctx, dis, "AV")
	if _, err := dis.DeleteTag(ctx, av.ID); err != nil {
		t.Fatal(err)
	}
	seedTestVideos(t, dis, &Video{ID: "disabled-series"})
	seedRetiredAVSeries(t, dis, "SSNI")
	if err := dis.SetManualVideoTags(ctx, "disabled-series", []string{"SSNI"}); err != nil {
		t.Fatal(err)
	}
	if err := dis.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, dis, "disabled-series"); len(v.Tags) != 0 {
		t.Fatalf("disabled AV video retained tags: %v", v.Tags)
	}
	if _, err := dis.getTagByLabel(ctx, "AV"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted AV tag was resurrected: %v", err)
	}

	// Cleanup failure rolls back completely.
	rb, _ := openTestCatalog(t)
	seedTagRules(t, rb)
	seedTestVideos(t, rb, &Video{ID: "rollback-series"})
	seedRetiredAVSeries(t, rb, "SSNI")
	if err := rb.SetManualVideoTags(ctx, "rollback-series", []string{"SSNI"}); err != nil {
		t.Fatal(err)
	}
	before := loadStoredVideo(t, rb, "rollback-series")
	execSQL(t, rb, `CREATE TRIGGER reject_series_del BEFORE DELETE ON tags
WHEN OLD.origin = 'av_series' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if err := rb.removeAutomaticTaggingArtifacts(ctx); err == nil {
		t.Fatal("expected cleanup failure")
	}
	if after := loadStoredVideo(t, rb, "rollback-series"); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed migration changed video: before=%+v after=%+v", before, after)
	}
	if _, err := rb.getTagByLabel(ctx, "SSNI"); err != nil {
		t.Fatalf("SSNI lost after rollback: %v", err)
	}
}

func TestManagedPathMigrationAtomicAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat := openTestCatalogAt(t, filepath.Join(root, "catalog.db"))
	previewDir := filepath.Join(root, "new", "previews")
	if err := os.MkdirAll(filepath.Join(root, "new", "crawler-scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new", "crawler-scripts", "test.py"), []byte("imported script"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(root, "gone", "previews")
	now := time.Now().Truncate(time.Millisecond)
	seedTestVideos(t, cat, &Video{
		ID: "video", DriveID: "cloud", FileID: "file", Title: "Kept",
		PreviewLocal: filepath.Join(oldDir, "video.mp4"), PreviewStatus: "ready", PreviewUpdatedAt: now,
		Views: 42, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	})
	before := loadStoredVideo(t, cat, "video")
	if _, err := cat.db.Exec(`INSERT INTO duplicate_asset_cleanup_jobs(video_id, preview_local, created_at, updated_at) VALUES ('cleanup', ?, 1, 1)`, filepath.Join(oldDir, "cleanup.mp4")); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"version": 1, "video": map[string]any{"id": "deleted", "previewLocal": filepath.Join(oldDir, "deleted.mp4")}, "unknown": "preserved"}
	encoded, _ := json.Marshal(payload)
	if _, err := cat.db.Exec(`INSERT INTO deleted_videos(id, restore_payload, deleted_at) VALUES ('deleted', ?, 1)`, string(encoded)); err != nil {
		t.Fatal(err)
	}
	for _, drive := range []*Drive{
		{ID: "imported", Kind: "scriptcrawler", Name: "Imported", Credentials: map[string]string{"script_path": filepath.Join(root, "gone", "crawler-scripts", "test.py"), "proxy": "http://localhost:8888"}},
		{ID: "external", Kind: "scriptcrawler", Name: "External", Credentials: map[string]string{"script_path": filepath.Join(root, "external.py")}},
	} {
		if err := cat.UpsertDrive(ctx, drive); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := cat.MigrateManagedPaths(ctx, previewDir); err != nil {
		t.Fatal(err)
	}
	after := loadStoredVideo(t, cat, "video")
	before.PreviewLocal = "video.mp4"
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("video changed: got %+v, want %+v", after, before)
	}
	if jobs, err := cat.ListDuplicateAssetCleanupJobs(ctx, 10); err != nil || len(jobs) != 1 || jobs[0].PreviewLocal != "cleanup.mp4" {
		t.Fatalf("cleanup jobs = %+v err=%v", jobs, err)
	}
	if imp, _ := cat.GetDrive(ctx, "imported"); imp.Credentials["script_file"] != "test.py" || imp.Credentials["script_path"] != "" || imp.Credentials["proxy"] != "http://localhost:8888" {
		t.Fatalf("imported crawler = %+v", imp)
	}
	if ext, _ := cat.GetDrive(ctx, "external"); ext.Credentials["script_path"] != filepath.Join(root, "external.py") || ext.Credentials["script_file"] != "" {
		t.Fatalf("external crawler = %+v", ext)
	}
	if changed, err := cat.MigrateManagedPaths(ctx, filepath.Join(root, "another-move", "previews")); err != nil || changed != 0 {
		t.Fatalf("second move rewrote portable data: changed=%d err=%v", changed, err)
	}

	// Malformed restore_payload aborts migration atomically without partial updates.
	rb, _ := openTestCatalog(t)
	oldPath := filepath.Join(t.TempDir(), "old", "video.mp4")
	seedTestVideos(t, rb, &Video{ID: "video", DriveID: "cloud", FileID: "file", PreviewLocal: oldPath, PreviewStatus: "ready"})
	execSQL(t, rb, `INSERT INTO deleted_videos(id, restore_payload, deleted_at) VALUES ('bad', '{', 1)`)
	if _, err := rb.MigrateManagedPaths(ctx, filepath.Join(t.TempDir(), "previews")); err == nil {
		t.Fatal("malformed payload did not abort migration")
	}
	if v := loadStoredVideo(t, rb, "video"); v.PreviewLocal != oldPath {
		t.Fatalf("partial commit changed preview path: %+v", v)
	}
}

func TestPortablePreviewReferenceAndScriptMatching(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "previews")
	for _, tc := range []struct{ value, want string }{
		{filepath.Join(root, "nested", "custom.mp4"), "nested/custom.mp4"},
		{"nested/custom.mp4", "nested/custom.mp4"},
		{"./data/previews/video.mp4", "video.mp4"},
		{"data/previews/video.mp4", "video.mp4"},
		{filepath.Join(root+"-private", "secret.mp4"), filepath.Join(root+"-private", "secret.mp4")},
	} {
		if got := portablePreviewReference(root, "video", tc.value); got != tc.want {
			t.Fatalf("portablePreviewReference(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}

	oldRoot := filepath.Join(t.TempDir(), "crawler-scripts")
	newRoot := filepath.Join(t.TempDir(), "crawler-scripts")
	for _, dir := range []string{oldRoot, newRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	oldPath, newPath := filepath.Join(oldRoot, "demo.py"), filepath.Join(newRoot, "demo.py")
	if err := os.WriteFile(oldPath, []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("imported"), 0o600); err != nil {
		t.Fatal(err)
	}
	if relocatedImportedScript(oldPath, newRoot) {
		t.Fatal("mismatched external script treated as imported")
	}
	if err := os.WriteFile(newPath, []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !relocatedImportedScript(oldPath, newRoot) {
		t.Fatal("matching script not recognized")
	}
}

func TestMigrateHidesZeroSizeVideosAndClearsRemoteThumbnails(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	for _, d := range []*Drive{
		{ID: "onedrive-main", Kind: "onedrive", Name: "OneDrive", RootID: "root"},
		{ID: "p123-main", Kind: "p123", Name: "123Pan", RootID: "root"},
		{ID: "crawler-main", Kind: "scriptcrawler", Name: "Crawler", RootID: "/"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	seedTestVideos(t, cat,
		&Video{ID: "empty-video", DriveID: "onedrive-main", Size: 0, ThumbnailURL: "https://westus21-mediap.svc.ms/transform/thumbnail?tempauth=expired"},
		&Video{ID: "normal-video", DriveID: "onedrive-main", Size: 123, ThumbnailURL: "/p/thumb/normal-video"},
		&Video{ID: "orphan-empty", DriveID: "unknown-drive", Size: 0},
		&Video{ID: "legacy-hide", DriveID: "onedrive-main", Hidden: true},
		&Video{ID: "p123-remote", DriveID: "p123-main", Size: 10, ThumbnailURL: "https://download.123pan.com/thumb/a"},
		&Video{ID: "crawler-remote", DriveID: "crawler-main", Size: 10, ThumbnailURL: "https://example.invalid/thumb.jpg"},
		&Video{ID: "crawler-local", DriveID: "crawler-main", Size: 10, ThumbnailURL: "/p/thumb/crawler-local"},
	)
	execSQL(t, cat, `UPDATE videos SET size_bytes = NULL WHERE id = 'empty-video'`)

	if err := cat.migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Zero-size known-drive video is hidden with SizeUnavailable; normal & orphan are untouched.
	empty := loadStoredVideo(t, cat, "empty-video")
	if !empty.Hidden || !empty.SizeUnavailable || empty.ThumbnailURL != "" {
		t.Fatalf("empty video = %+v", empty)
	}
	if hidden, err := cat.ListLegacyHiddenVideos(ctx); err != nil || len(hidden) != 1 || hidden[0].ID != "legacy-hide" {
		t.Fatalf("legacy hidden = %v err=%v", hidden, err)
	}
	if err := cat.UpdateVideoMeta(ctx, empty.ID, VideoMetaPatch{ExpectedSource: empty, ResetContent: true, Size: 42, ResumeAfterInvalidSize: true}); err != nil {
		t.Fatal(err)
	}
	if recovered := loadStoredVideo(t, cat, empty.ID); recovered.Hidden || recovered.Size != 42 {
		t.Fatalf("recovered = %+v", recovered)
	}
	if loadStoredVideo(t, cat, "normal-video").Hidden || loadStoredVideo(t, cat, "orphan-empty").Hidden {
		t.Fatal("normal or orphan video unexpectedly hidden")
	}

	// Remote thumbnails cleared (and reset to pending) while local /p/thumb/ URLs preserved.
	for id, wantURL := range map[string]string{
		"normal-video":   "/p/thumb/normal-video",
		"p123-remote":    "",
		"crawler-remote": "",
		"crawler-local":  "/p/thumb/crawler-local",
	} {
		if got := loadStoredVideo(t, cat, id).ThumbnailURL; got != wantURL {
			t.Fatalf("%s thumbnail = %q, want %q", id, got, wantURL)
		}
	}
	var status string
	if err := cat.db.QueryRowContext(ctx, `SELECT thumbnail_status FROM videos WHERE id = 'p123-remote'`).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("p123-remote status = %q err=%v, want pending", status, err)
	}
}

func TestLegacyDeletedAndMergedVideoMigrations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Legacy deleted_videos with sampledSha256 inside restore_payload + source_deleted + duplicate tombstone.
	path := filepath.Join(t.TempDir(), "legacy-del.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE deleted_videos (
	id TEXT PRIMARY KEY, drive_id TEXT NOT NULL DEFAULT '', file_id TEXT NOT NULL DEFAULT '',
	parent_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
	file_name TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '', source_deleted INTEGER NOT NULL DEFAULT 0,
	canonical_video_id TEXT NOT NULL DEFAULT '', restore_payload TEXT NOT NULL DEFAULT '',
	deleted_at INTEGER NOT NULL
);
CREATE TABLE crawler_seen_sources (
	kind TEXT NOT NULL, drive_id TEXT NOT NULL, source_id TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'imported', canonical_video_id TEXT NOT NULL DEFAULT '',
	sampled_sha256 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
	first_seen_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL,
	PRIMARY KEY (kind, drive_id, source_id)
);
INSERT INTO deleted_videos (id, drive_id, file_id, content_hash, file_name, size_bytes, restore_payload, deleted_at)
VALUES ('old', 'one', 'f', 'ABC', 'old.mp4', 10, '{"version":1,"video":{"id":"old","sampledSha256":"S2:SAMPLE"}}', 1);
INSERT INTO deleted_videos (id, drive_id, file_id, parent_id, file_name, size_bytes, source_deleted, deleted_at)
VALUES ('scriptcrawler-crawler-a-source-1', 'crawler-a', 'file', 'parent', 'gone.mp4', 123, 1, 1);
INSERT INTO deleted_videos (id, drive_id, file_id, file_name, size_bytes, content_hash, reason, canonical_video_id, source_deleted, deleted_at)
VALUES ('B', 'drive', 'file-b', 'b.mp4', 10, 'hash', 'duplicate', 'A', 1, 123);
INSERT INTO crawler_seen_sources (kind, drive_id, source_id, status, canonical_video_id, sampled_sha256, size_bytes, first_seen_at, last_seen_at)
VALUES ('scriptcrawler', 'crawler-a', 'source-1', 'imported', 'scriptcrawler-crawler-a-source-1', 'sampled', 123, 1, 1);`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_ = raw.Close()

	cat := openTestCatalogAt(t, path)
	// Blacklist fingerprints migrated from restore_payload block both crawler and scan ingress.
	if skipped, err := cat.SkipBlacklistedCrawlerSource(ctx, &Video{SampledSHA256: "s2:sample", Size: 10}, CrawlerSourceSeen{Kind: "scriptcrawler", DriveID: "crawler", SourceID: "src"}); err != nil || !skipped {
		t.Fatalf("migrated fingerprint skip=%t err=%v", skipped, err)
	}
	if blocked, err := cat.IsDeletedVideoCandidate(ctx, "new", "two", "g", "abc", "new.mp4", 10); err != nil || !blocked {
		t.Fatalf("migrated hash blocked=%t err=%v", blocked, err)
	}
	// Source-deleted crawler tombstone survives migration along with crawler_seen_sources.
	if seen, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "crawler-a"); err != nil || !slices.Equal(seen, []string{"source-1"}) {
		t.Fatalf("crawler seen = %v err=%v", seen, err)
	}
	// Legacy duplicate tombstone moved to merged_videos and removed from deleted_videos.
	if m, err := cat.GetMergedVideo(ctx, "B"); err != nil || m.CanonicalVideoID != "A" || m.SourceState != MergedSourceGone {
		t.Fatalf("migrated merged video = %+v err=%v", m, err)
	}
	if del, err := cat.IsVideoDeleted(ctx, "B"); err != nil || del {
		t.Fatalf("migrated duplicate remained in deleted_videos: del=%v err=%v", del, err)
	}
}

func TestOneShotBackfillMigrationsAreIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backfill.db")
	cat := openTestCatalogAt(t, path)

	if err := cat.UpsertDrive(ctx, &Drive{ID: "drive", Kind: "local", Name: "drive", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	uid, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	seedTestVideos(t, cat,
		&Video{ID: "old-video", DriveID: "drive", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"}, Size: 100, PublishedAt: now, CreatedAt: now},
		&Video{ID: "legacy-nested", DriveID: "drive", ParentID: "sub", DirName: "旧目录", Size: 100, PublishedAt: now, CreatedAt: now},
		&Video{ID: "legacy-root", DriveID: "drive", ParentID: "root", DirName: "片库", Size: 100, PublishedAt: now, CreatedAt: now},
		&Video{ID: "hidden-vid", DriveID: "drive", Hidden: true, Size: 100, PublishedAt: now, CreatedAt: now},
	)
	// Simulate pre-upgrade dir_path absence + pre-upgrade seen table without migration flag.
	execSQL(t, cat,
		`DROP INDEX IF EXISTS idx_videos_canonical_drive_dirpath`,
		`DROP TRIGGER sync_video_dir_path_on_insert`,
		`DROP TRIGGER sync_video_dir_path_on_update`,
		`ALTER TABLE videos DROP COLUMN dir_path`,
		`DELETE FROM user_video_seen`,
		`DELETE FROM settings WHERE key = '`+userVideoSeenBackfillKey+`'`,
	)
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_events (user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at)
VALUES (?, 'old-video', 'shorts', 'complete', 9000, 9000, 0, ?), (?, 'hidden-vid', 'shorts', 'complete', 9000, 9000, 0, ?)`,
		uid, now.UnixMilli(), uid, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
VALUES (?, 'legacy-nested', 'like', ?, ?)`,
		uid, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()

	reopened := openTestCatalogAt(t, path)
	for id, want := range map[string]string{"old-video": "旅行/2025", "legacy-nested": "旧目录", "legacy-root": ""} {
		var dirPath string
		if err := reopened.db.QueryRowContext(ctx, `SELECT dir_path FROM videos WHERE id = ?`, id).Scan(&dirPath); err != nil || dirPath != want {
			t.Fatalf("%s dir_path = %q err=%v, want %q", id, dirPath, err, want)
		}
	}
	seenMap, err := reopened.UserSeenVideoIDs(ctx, uid, []string{"old-video", "legacy-nested", "hidden-vid"})
	if err != nil || len(seenMap) != 2 {
		t.Fatalf("backfilled seenMap = %v err=%v, want old-video and legacy-nested only", seenMap, err)
	}
	// Resetting seen and reopening must NOT re-run the one-time backfill.
	if cleared, err := reopened.ResetUserVideoSeen(ctx, uid); err != nil || cleared != 2 {
		t.Fatalf("reset seen = %d err=%v", cleared, err)
	}
	_ = reopened.Close()

	third := openTestCatalogAt(t, path)
	if after, err := third.UserSeenVideoIDs(ctx, uid, []string{"old-video", "legacy-nested"}); err != nil || len(after) != 0 {
		t.Fatalf("seen backfill ran twice: %v err=%v", after, err)
	}
}
