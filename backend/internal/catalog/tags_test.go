package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/tagging"
)

func TestTagCRUDAutoMatchManualLockAndRecreation(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTagRules(t, cat)

	// New video automatically matches existing user tag rules on UpsertVideo.
	seedTestVideos(t, cat,
		&Video{ID: "auto-new", Title: "大奶揉胸合集"},
		&Video{ID: "v-match", Title: "清纯短发合集"},
		&Video{ID: "v-plain", Title: "普通标题"},
	)
	if got := loadStoredVideo(t, cat, "auto-new").Tags; !slices.Equal(got, []string{"奶子"}) {
		t.Fatalf("new video tags = %v, want [奶子]", got)
	}

	// CreateTagAndClassify classifies matching existing videos only.
	if n, err := cat.CreateTagAndClassify(ctx, "清纯", "user"); err != nil || n != 1 {
		t.Fatalf("CreateTagAndClassify = %d err=%v, want 1", n, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "v-match").Tags, []string{"清纯"}) || len(loadStoredVideo(t, cat, "v-plain").Tags) != 0 {
		t.Fatalf("unexpected tags after create: match=%v plain=%v", loadStoredVideo(t, cat, "v-match").Tags, loadStoredVideo(t, cat, "v-plain").Tags)
	}

	// Manual tag validation, manual lock protection against SetAutoVideoTags, and selectable catalog filtering.
	if err := cat.SetManualVideoTags(ctx, "v-plain", []string{"不存在"}); err == nil {
		t.Fatal("SetManualVideoTags accepted unknown label")
	}
	if err := cat.SetManualVideoTags(ctx, "v-match", []string{"清纯"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.SetAutoVideoTags(ctx, "v-match", []string{"后入"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "v-match").Tags, []string{"清纯"}) {
		t.Fatalf("SetAutoVideoTags overwrote manual tags: %v", loadStoredVideo(t, cat, "v-match").Tags)
	}
	if _, err := cat.EnsureCrawlerTag(ctx, "爬虫来源"); err != nil {
		t.Fatal(err)
	}
	if canonical, ok, err := cat.LookupUserSelectableTagLabel(ctx, " 清纯 "); err != nil || !ok || canonical != "清纯" {
		t.Fatalf("selectable lookup = %q/%v err=%v", canonical, ok, err)
	}
	if _, ok, err := cat.LookupUserSelectableTagLabel(ctx, "爬虫来源"); err != nil || ok {
		t.Fatalf("crawler tag unexpectedly selectable: ok=%v err=%v", ok, err)
	}

	// DeleteTag removes manual/auto assignments; CreateTagAndClassify can cleanly recreate it.
	tag := mustTag(t, ctx, cat, "清纯")
	if removed, err := cat.DeleteTag(ctx, tag.ID); err != nil || removed != 1 {
		t.Fatalf("DeleteTag removed=%d err=%v", removed, err)
	}
	if len(loadStoredVideo(t, cat, "v-match").Tags) != 0 {
		t.Fatalf("deleted tag remained on video: %v", loadStoredVideo(t, cat, "v-match").Tags)
	}
	if _, ok, _ := cat.LookupUserSelectableTagLabel(ctx, "清纯"); ok {
		t.Fatal("deleted tag still selectable")
	}
	if n, err := cat.CreateTagAndClassify(ctx, "清纯", "user"); err != nil || n != 0 {
		// v-match is still manually locked, so re-creating does not override manual lock; unlock v-plain match instead.
		t.Fatalf("recreate on locked video = %d err=%v", n, err)
	}
	seedTestVideos(t, cat, &Video{ID: "v-recreate", Title: "清纯校园"})
	if !slices.Equal(loadStoredVideo(t, cat, "v-recreate").Tags, []string{"清纯"}) {
		t.Fatalf("recreated tag did not classify new video: %v", loadStoredVideo(t, cat, "v-recreate").Tags)
	}
}

func TestEnsureCrawlerTagPrefixAndExplicitSourceValidation(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)

	// Explicit EnsureTag rejects non-user generated/legacy sources.
	for _, src := range []string{"generated", "series", "collection", "unknown"} {
		if _, err := cat.EnsureTag(ctx, "bad-"+src, src); !errors.Is(err, ErrInvalidTagSource) {
			t.Fatalf("EnsureTag(%q) err=%v, want ErrInvalidTagSource", src, err)
		}
	}
	if _, err := cat.EnsureTag(ctx, "manual-only", "user"); err != nil {
		t.Fatal(err)
	}

	// Prefix backfill does not create an orphan tag when no matching videos exist.
	if added, err := cat.EnsureCrawlerTagForVideoIDPrefix(ctx, "scriptcrawler-empty-", "Empty Crawler"); err != nil || added != 0 {
		t.Fatalf("empty prefix added=%d err=%v", added, err)
	}
	if _, err := cat.getTagByLabel(ctx, "Empty Crawler"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty crawler tag created: %v", err)
	}

	// Prefix backfill tags auto and manually locked videos while preserving manual tags and ignoring other prefixes.
	seedTestVideos(t, cat,
		&Video{ID: "scriptcrawler-demo-001", DriveID: "demo"},
		&Video{ID: "scriptcrawler-demo-002", DriveID: "demo"},
		&Video{ID: "scriptcrawler-other-003", DriveID: "other"},
		&Video{ID: "direct-v", DriveID: "demo"},
	)
	_ = cat.SetManualVideoTags(ctx, "scriptcrawler-demo-002", []string{"manual-only"})
	_ = cat.SetManualVideoTags(ctx, "direct-v", []string{"manual-only"})

	if added, err := cat.EnsureCrawlerTagForVideoIDPrefix(ctx, "scriptcrawler-demo-", "Demo Crawler"); err != nil || added != 2 {
		t.Fatalf("prefix backfill added=%d err=%v, want 2", added, err)
	}
	if tag := mustTag(t, ctx, cat, "Demo Crawler"); tag.Source != "generated" {
		t.Fatalf("crawler tag source = %q", tag.Source)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "scriptcrawler-demo-001").Tags, []string{"Demo Crawler"}) ||
		!slices.Equal(loadStoredVideo(t, cat, "scriptcrawler-demo-002").Tags, []string{"manual-only", "Demo Crawler"}) ||
		len(loadStoredVideo(t, cat, "scriptcrawler-other-003").Tags) != 0 {
		t.Fatalf("prefix tag assignments mismatch")
	}
	if changed, err := cat.EnsureCrawlerTagForVideo(ctx, "direct-v", "Direct Crawler"); err != nil || !changed {
		t.Fatalf("direct crawler tag changed=%v err=%v", changed, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "direct-v").Tags, []string{"manual-only", "Direct Crawler"}) {
		t.Fatalf("direct video tags = %v", loadStoredVideo(t, cat, "direct-v").Tags)
	}
}

func TestDeleteVideoPreservesUnreferencedTags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source, origin string
	}{
		{"user", "user", ""},
		{"crawler", "generated", "crawler"},
		{"telegram", "generated", "telegram"},
	} {
		for _, tombstone := range []bool{false, true} {
			mode := "permanent"
			if tombstone {
				mode = "tombstone"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				cat, ctx := openTestCatalog(t)
				now := time.Now().UnixMilli()
				if _, err := cat.db.ExecContext(ctx, `
INSERT INTO tags (label, match_rules, source, origin, created_at, updated_at)
VALUES ('retained-tag', '{"keywords":["kept-rule"]}', ?, ?, ?, ?)`, tc.source, tc.origin, now, now); err != nil {
					t.Fatal(err)
				}
				orig := mustTag(t, ctx, cat, "retained-tag")
				seedTestVideos(t, cat, &Video{ID: "va", Size: 1024}, &Video{ID: "vb", Size: 1024})
				for _, id := range []string{"va", "vb"} {
					if _, err := cat.AddVideoTagAssignments(ctx, id, []TagAssignment{{Label: orig.Label, Source: "auto"}}); err != nil {
						t.Fatal(err)
					}
				}
				for i, id := range []string{"va", "vb"} {
					var err error
					if tombstone {
						err = cat.DeleteVideoWithTombstoneOptions(ctx, id, DeleteVideoTombstoneOptions{})
					} else {
						err = cat.DeleteVideo(ctx, id)
					}
					if err != nil {
						t.Fatal(err)
					}
					retained := mustTag(t, ctx, cat, orig.Label)
					if retained.ID != orig.ID || retained.Source != tc.source || retained.Count != 1-i {
						t.Fatalf("after deleting %s: tag = %+v, want count %d", id, retained, 1-i)
					}
				}
				if _, err := cat.DeleteTag(ctx, orig.ID); err != nil {
					t.Fatal(err)
				}
				if _, found, _ := cat.LookupTagLabel(ctx, orig.Label); found {
					t.Fatal("explicitly deleted tag still exists")
				}
			})
		}
	}
}

func TestDeletedTagsAndKeywordsSurviveReopenAndMaintenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tags.db")
	cat := openTestCatalogAt(t, path)
	seedTagRules(t, cat)

	// Delete a user tag and remove a keyword from another tag; add legacy collection + valid orphan tags.
	delTag := mustTag(t, ctx, cat, "美臀")
	if _, err := cat.DeleteTag(ctx, delTag.ID); err != nil {
		t.Fatal(err)
	}
	milk := mustTag(t, ctx, cat, "奶子")
	var keptKW []string
	for _, kw := range milk.MatchRules.Keywords {
		if kw != "大奶" {
			keptKW = append(keptKW, kw)
		}
	}
	if _, err := cat.UpdateTag(ctx, milk.ID, tagging.Rule{Keywords: keptKW}); err != nil {
		t.Fatal(err)
	}
	seedTestVideos(t, cat, &Video{ID: "keeper"})
	execSQL(t, cat,
		`INSERT INTO tags (label, source, origin, created_at, updated_at) VALUES
		  ('legacy-coll', 'collection', '', 1, 1),
		  ('user-orphan', 'user', '', 1, 1),
		  ('crawler-orphan', 'generated', 'crawler', 1, 1),
		  ('`+TelegramTagLabel+`', 'generated', 'telegram', 1, 1)`,
		`INSERT INTO video_tags (video_id, tag_id, source, created_at)
		 SELECT 'keeper', id, 'auto', 1 FROM tags WHERE label = 'legacy-coll'`,
	)
	_ = cat.Close()

	reopened := openTestCatalogAt(t, path)
	if err := reopened.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.getTagByLabel(ctx, "美臀"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted user tag recreated: %v", err)
	}
	if slices.Contains(mustTag(t, ctx, reopened, "奶子").MatchRules.Keywords, "大奶") {
		t.Fatal("deleted keyword restored after reopen")
	}
	if _, err := reopened.getTagByLabel(ctx, "legacy-coll"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("retired collection tag remained: %v", err)
	}
	for _, keep := range []string{"user-orphan", "crawler-orphan", TelegramTagLabel} {
		if _, err := reopened.getTagByLabel(ctx, keep); err != nil {
			t.Fatalf("valid orphan tag %s removed: %v", keep, err)
		}
	}
}

func TestDirectoryTagsBoundariesPriorityAndMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dirtags.db")
	cat := openTestCatalogAt(t, path)
	seedTagRules(t, cat)
	for label, kws := range map[string][]string{"旅行": {"旅行", "旅游"}, "跨目录": {"旅行2026", "2026旅行"}} {
		if _, err := cat.ensureTagWithRules(ctx, label, tagging.Rule{Keywords: kws}, "user"); err != nil {
			t.Fatal(err)
		}
	}

	// Priority: title > direct parent > ancestor; directory boundaries prevent cross-segment matches.
	for _, tc := range []struct {
		name, title, parent string
		dirs                []string
		want                []TagAssignment
	}{
		{"ancestor", "clip", "2026", []string{"旅行", "2026"}, []TagAssignment{{Label: "旅行", Source: "auto", Evidence: "上级目录:旅行"}}},
		{"parent priority", "clip", "旅游", []string{"旅行", "旅游"}, []TagAssignment{{Label: "旅行", Source: "auto", Evidence: "目录:旅游"}}},
		{"title priority", "旅行", "旅游", []string{"旅游"}, []TagAssignment{{Label: "旅行", Source: "auto", Evidence: "标题:旅行"}}},
		{"no cross-dir AV code", "clip", "123", []string{"ABP", "123"}, nil},
	} {
		got, err := cat.MatchTagAssignments(ctx, tc.title, "clip.mp4", "", tc.parent, tc.dirs...)
		if err != nil || len(got) != len(tc.want) || (len(got) > 0 && !reflect.DeepEqual(got, tc.want)) {
			t.Fatalf("%s: got %+v err=%v, want %+v", tc.name, got, err, tc.want)
		}
	}

	// Stored ancestor directory names survive reopen, support tag edits/retagging, and update on drive migration.
	dirNames := []string{"旅行 ABP-123", "2026"}
	seedTestVideos(t, cat,
		&Video{ID: "dir-v", FileName: "clip.mp4", Title: "clip", DirName: "2026", AncestorDirNames: dirNames, Size: 100},
		&Video{ID: "legacy-parent", FileName: "clip.mp4", Title: "clip", DirName: "旅行", Size: 100},
	)
	if err := cat.MigrateVideoToDrive(ctx, "dir-v", VideoDriveMigration{DriveID: "new", FileID: "new-f", DirName: "2026", AncestorDirNames: dirNames}); err != nil {
		t.Fatal(err)
	}
	// Simulate upgrading an older catalog lacking ancestor_dir_names while preserving parent-dir matching.
	execSQL(t, cat, `DROP INDEX IF EXISTS idx_videos_canonical_drive_dirpath; DROP TRIGGER sync_video_dir_path_on_insert; DROP TRIGGER sync_video_dir_path_on_update; ALTER TABLE videos DROP COLUMN dir_path; ALTER TABLE videos DROP COLUMN ancestor_dir_names`)
	_ = cat.Close()

	cat = openTestCatalogAt(t, path)
	if !hasTableColumn(t, cat, "videos", "ancestor_dir_names") {
		t.Fatal("ancestor_dir_names column not re-added on open")
	}
	if err := cat.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, cat, "legacy-parent"); !slices.Equal(v.Tags, []string{"旅行"}) {
		t.Fatalf("legacy parent-dir video lost tag: %+v", v)
	}

	// Drive migration replaces ancestor directory names (including clearing to nil).
	seedTestVideos(t, cat, &Video{ID: "move", DirName: "2026", AncestorDirNames: []string{"旧目录", "2026"}})
	if err := cat.MigrateVideoToDrive(ctx, "move", VideoDriveMigration{DriveID: "new", FileID: "nf", DirName: "目标", AncestorDirNames: nil}); err != nil {
		t.Fatal(err)
	}
	if got := loadStoredVideo(t, cat, "move").AncestorDirNames; len(got) != 0 {
		t.Fatalf("migrated ancestor dirs = %v, want nil", got)
	}

	// Batch tag sync must preserve case-distinct Base64 video IDs.
	seedTestVideos(t, cat,
		&Video{ID: "YWFhLm1wNA", FileName: "aaa.mp4", Title: "旅行 clip 1", Size: 100},
		&Video{ID: "YWFHLm1wNA", FileName: "aaG.mp4", Title: "旅行 clip 2", Size: 100},
	)
	if err := cat.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"YWFhLm1wNA", "YWFHLm1wNA"} {
		if got := loadStoredVideo(t, cat, id).Tags; !slices.Equal(got, []string{"旅行"}) {
			t.Fatalf("case-distinct video %s tags = %v, want [旅行]", id, got)
		}
	}
}
