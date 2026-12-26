package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/tagging"
)

func assignmentLabels(assignments []TagAssignment) []string {
	labels := make([]string, len(assignments))
	for i, a := range assignments {
		labels[i] = a.Label
	}
	return labels
}

func TestReplaceAutoVideoTagsPriorityEvidenceAndManualLock(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "replace", Title: "ordinary", FileName: "ordinary.mp4"},
		&Video{ID: "manual", Title: "ordinary", FileName: "manual.mp4"},
		&Video{ID: "priority", Title: "source-tag clip", FileName: "priority.mp4"},
	)
	for _, label := range []string{"old-auto", "new-auto", "crawler-tag", "manual-tag", "source-tag"} {
		if _, err := cat.EnsureTag(ctx, label, "user"); err != nil {
			t.Fatal(err)
		}
	}

	// Preserves independent crawler source, replaces old auto, and skips no-op timestamp bumps.
	_, _ = cat.AddVideoTagAssignments(ctx, "replace", []TagAssignment{
		{Label: "old-auto", Source: "legacy", Evidence: "old"},
		{Label: "crawler-tag", Source: "crawler", Evidence: "script"},
	})
	if _, err := cat.ReplaceAutoVideoTags(ctx, "replace", []TagAssignment{{Label: "new-auto", Source: "auto", Evidence: "标题:new-auto"}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "replace").Tags, []string{"new-auto", "crawler-tag"}) {
		t.Fatalf("replace tags = %v", loadStoredVideo(t, cat, "replace").Tags)
	}
	execSQL(t, cat, `UPDATE videos SET updated_at = 123 WHERE id = 'replace'`)
	if _, err := cat.ReplaceAutoVideoTags(ctx, "replace", []TagAssignment{{Label: "new-auto", Source: "auto", Evidence: "标题:new-auto"}}); err != nil {
		t.Fatal(err)
	}
	var ts int64
	if err := cat.db.QueryRow(`SELECT updated_at FROM videos WHERE id = 'replace'`).Scan(&ts); err != nil || ts != 123 {
		t.Fatalf("idempotent replace bumped updated_at to %d", ts)
	}

	// Refreshes evidence when auto evidence changes, but never downgrades higher-priority crawler assignment.
	if changed, err := cat.ReplaceAutoVideoTags(ctx, "replace", []TagAssignment{{Label: "new-auto", Source: "auto", Evidence: "文件名:new-auto"}}); err != nil || !changed {
		t.Fatalf("evidence refresh changed=%v err=%v", changed, err)
	}
	if meta, _ := cat.ListVideoTagMetadata(ctx, []string{"replace"}); meta["replace"]["new-auto"].Evidence != "文件名:new-auto" {
		t.Fatalf("refreshed evidence = %+v", meta["replace"]["new-auto"])
	}
	_, _ = cat.AddVideoTagAssignments(ctx, "priority", []TagAssignment{{Label: "source-tag", Source: "crawler", Evidence: "脚本标签"}})
	if changed, err := cat.ReplaceAutoVideoTags(ctx, "priority", []TagAssignment{{Label: "source-tag", Source: "auto", Evidence: "标题:source-tag"}}); err != nil || changed {
		t.Fatalf("auto replaced crawler-owned tag: changed=%v err=%v", changed, err)
	}

	// Manual lock blocks ReplaceAutoVideoTags.
	_ = cat.SetManualVideoTags(ctx, "manual", []string{"manual-tag"})
	if _, err := cat.ReplaceAutoVideoTags(ctx, "manual", []TagAssignment{{Label: "new-auto", Source: "auto"}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "manual").Tags, []string{"manual-tag"}) {
		t.Fatalf("manual tags overwritten: %v", loadStoredVideo(t, cat, "manual").Tags)
	}
}

func TestRetagVideosBatchAndPostStartupMaintenance(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTagRules(t, cat)
	seedTestVideos(t, cat,
		&Video{ID: "a-auto", Title: "fresh-keyword clip", FileName: "a.mp4"},
		&Video{ID: "b-manual", Title: "fresh-keyword clip", FileName: "b.mp4"},
	)
	fresh, _ := cat.EnsureTag(ctx, "fresh-keyword", "user")
	stale, _ := cat.EnsureTag(ctx, "stale-tag", "user")
	_ = cat.insertVideoTag(ctx, "a-auto", stale.ID, "legacy", "legacy")
	_ = cat.syncVideoTagsJSON(ctx, "a-auto", false)
	_ = cat.SetManualVideoTags(ctx, "b-manual", []string{"stale-tag"})

	matcher := tagging.NewMatcher([]tagging.TagRule{{Label: fresh.Label, Rule: tagging.Rule{Keywords: []string{"fresh-keyword"}}}})
	processed, lastID, done, err := cat.RetagVideosBatch(ctx, matcher, "", 10)
	if err != nil || processed != 2 || lastID != "b-manual" || !done {
		t.Fatalf("retag = %d/%q/%v err=%v", processed, lastID, done, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "a-auto").Tags, []string{"fresh-keyword"}) ||
		!slices.Equal(loadStoredVideo(t, cat, "b-manual").Tags, []string{"stale-tag"}) {
		t.Fatalf("batch retag mismatch: auto=%v manual=%v", loadStoredVideo(t, cat, "a-auto").Tags, loadStoredVideo(t, cat, "b-manual").Tags)
	}

	// Post-startup maintenance classifies raw untagged videos, preserves manual locks, and no-op migrate keeps timestamps.
	now := time.Now().UnixMilli()
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO videos (id, drive_id, file_id, title, tags, tags_manual, published_at, created_at, updated_at)
VALUES ('raw-auto','drive','f1','巨乳后入合集','[]',0,?,?,?), ('raw-manual','drive','f2','巨乳后入合集','[]',1,?,?,?)`,
		now, now, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	if err := cat.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "raw-auto").Tags, []string{"奶子", "后入"}) || len(loadStoredVideo(t, cat, "raw-manual").Tags) != 0 {
		t.Fatalf("reconcile mismatch: auto=%v manual=%v", loadStoredVideo(t, cat, "raw-auto").Tags, loadStoredVideo(t, cat, "raw-manual").Tags)
	}
	var beforeTS, afterTS int64
	_ = cat.db.QueryRow(`SELECT updated_at FROM videos WHERE id = 'raw-auto'`).Scan(&beforeTS)
	time.Sleep(5 * time.Millisecond)
	if err := cat.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_ = cat.db.QueryRow(`SELECT updated_at FROM videos WHERE id = 'raw-auto'`).Scan(&afterTS)
	if afterTS != beforeTS {
		t.Fatalf("no-op migrate modified updated_at: %d -> %d", beforeTS, afterTS)
	}
}

func TestUpdateTagAndReconcileScopesToEditedTag(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "rule-target", Title: "special phrase", FileName: "target.mp4"})
	target, _ := cat.EnsureTag(ctx, "display-label", "user")
	_, _ = cat.EnsureTag(ctx, "other-label", "user")
	_, _ = cat.AddVideoTagAssignments(ctx, "rule-target", []TagAssignment{{Label: "other-label", Source: "auto", Evidence: "existing"}})
	orphan, _ := cat.ensureTagDefinition(ctx, "unrelated-generated", tagging.Rule{}, "generated")

	// UpdateTagAndReconcile adds and removes matches for target only without touching unrelated tags.
	updated, changed, err := cat.UpdateTagAndReconcile(ctx, target.ID, tagging.Rule{Keywords: []string{"special phrase"}})
	if err != nil || changed != 1 || !slices.Equal(updated.MatchRules.Keywords, []string{"special phrase"}) {
		t.Fatalf("update+reconcile = %+v changed=%d err=%v", updated, changed, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "rule-target").Tags, []string{"display-label", "other-label"}) {
		t.Fatalf("matched tags = %v", loadStoredVideo(t, cat, "rule-target").Tags)
	}
	if _, err := cat.getTagByID(ctx, orphan.ID); err != nil {
		t.Fatalf("targeted reconcile pruned unrelated tag: %v", err)
	}
	if _, changed, err := cat.UpdateTagAndReconcile(ctx, target.ID, tagging.Rule{Keywords: []string{"other phrase"}}); err != nil || changed != 1 {
		t.Fatalf("unmatch reconcile changed=%d err=%v", changed, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "rule-target").Tags, []string{"other-label"}) {
		t.Fatalf("after unmatch tags = %v", loadStoredVideo(t, cat, "rule-target").Tags)
	}

	// Separate UpdateTag + ClassifyTagByID also works cleanly.
	if _, err := cat.UpdateTag(ctx, target.ID, tagging.Rule{Keywords: []string{"special phrase"}}); err != nil {
		t.Fatal(err)
	}
	if classified, err := cat.ClassifyTagByID(ctx, target.ID); err != nil || classified != 1 {
		t.Fatalf("ClassifyTagByID = %d err=%v", classified, err)
	}
}

func TestAVCodeMatchingAndPrefixReconcile(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTagRules(t, cat)

	// AV codes map to AV without creating standalone series tags; CreateTagAndClassify maps code labels to AV.
	if _, err := cat.CreateTagAndClassify(ctx, "SSNI-001", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.getTagByLabel(ctx, "SSNI-001"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("standalone AV code tag created: %v", err)
	}
	if got, err := cat.MatchTagAssignments(ctx, "FC2PPV-4162750", "FC2PPV-4162750.mp4", "", ""); err != nil || !slices.Equal(assignmentLabels(got), []string{"AV"}) {
		t.Fatalf("AV match = %+v err=%v", got, err)
	}
	if _, err := cat.getTagByLabel(ctx, "FC2PPV"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("AV matching created FC2PPV series tag: %v", err)
	}

	// Editing AV prefixes updates only AV scope and preserves user tags that collide with removed prefixes.
	obaUser, _ := cat.EnsureTag(ctx, "OBA", "user")
	_, _ = cat.UpdateTag(ctx, obaUser.ID, tagging.Rule{Keywords: []string{"keep-oba-tag"}})
	_, _ = cat.EnsureTag(ctx, "unrelated", "user")
	seedTestVideos(t, cat,
		&Video{ID: "old-av", Title: "OBA-334456", FileName: "OBA-334456.mp4"},
		&Video{ID: "new-av", Title: "FHD-78824", FileName: "FHD-78824.mp4"},
		&Video{ID: "oba-user-v", Title: "keep-oba-tag", FileName: "ordinary.mp4"},
		&Video{ID: "polluted", Title: "IPX-778-FHD(1) sample", Tags: []string{"IPX-778-FHD(1)"}},
	)
	_, _ = cat.AddVideoTagAssignments(ctx, "old-av", []TagAssignment{{Label: "unrelated", Source: "auto", Evidence: "survive"}})

	av := mustTag(t, ctx, cat, avTagLabel)
	prefixes := make([]string, 0, len(av.MatchRules.AVCodePrefixes)+1)
	for _, p := range av.MatchRules.AVCodePrefixes {
		if p != "OBA" {
			prefixes = append(prefixes, p)
		}
	}
	prefixes = append(prefixes, "FHD")
	if _, changed, err := cat.UpdateTagAndReconcile(ctx, av.ID, tagging.Rule{MatchAVCode: true, AVCodePrefixes: prefixes}); err != nil || changed != 2 {
		t.Fatalf("AV prefix reconcile changed=%d err=%v", changed, err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "old-av").Tags, []string{"unrelated"}) ||
		!slices.Equal(loadStoredVideo(t, cat, "new-av").Tags, []string{"AV"}) ||
		!slices.Equal(loadStoredVideo(t, cat, "oba-user-v").Tags, []string{"OBA"}) {
		t.Fatalf("reconciled tags mismatch: old=%v new=%v oba=%v",
			loadStoredVideo(t, cat, "old-av").Tags, loadStoredVideo(t, cat, "new-av").Tags, loadStoredVideo(t, cat, "oba-user-v").Tags)
	}
	if got := mustTag(t, ctx, cat, "OBA"); got.ID != obaUser.ID || got.Source != "user" {
		t.Fatalf("user OBA tag altered: %+v", got)
	}

	// ReconcileVideoTags collapses polluted AV-code tags into AV and keeps custom AV prefix edits.
	if err := cat.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loadStoredVideo(t, cat, "polluted").Tags, []string{"AV"}) {
		t.Fatalf("polluted video tags = %v, want [AV]", loadStoredVideo(t, cat, "polluted").Tags)
	}
	if got := mustTag(t, ctx, cat, avTagLabel); slices.Contains(got.MatchRules.AVCodePrefixes, "OBA") || !slices.Contains(got.MatchRules.AVCodePrefixes, "FHD") {
		t.Fatalf("maintenance reset AV prefixes: %v", got.MatchRules.AVCodePrefixes)
	}
}

func TestDisablingOrDeletingAVTagStopsMatching(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTagRules(t, cat)
	seedTestVideos(t, cat, &Video{ID: "av-clip", Title: "SSNI-001", FileName: "SSNI-001.mp4"})

	// Disabling all AV prefixes removes AV assignments and stops matching.
	av := mustTag(t, ctx, cat, avTagLabel)
	if updated, _, err := cat.UpdateTagAndReconcile(ctx, av.ID, tagging.Rule{}); err != nil || !updated.MatchRules.IsEmpty() {
		t.Fatalf("disable AV rule = %+v err=%v", updated, err)
	}
	if len(loadStoredVideo(t, cat, "av-clip").Tags) != 0 {
		t.Fatalf("disabled AV retained tags: %v", loadStoredVideo(t, cat, "av-clip").Tags)
	}

	// Deleting AV tag disables matching permanently across maintenance and removes retired invalid AV series tags.
	if _, err := cat.DeleteTag(ctx, av.ID); err != nil {
		t.Fatal(err)
	}
	seedRetiredAVSeries(t, cat, "FINAL")
	seedTestVideos(t, cat, &Video{ID: "invalid-series", Title: "ordinary"})
	_, _ = cat.AddVideoTagAssignments(ctx, "invalid-series", []TagAssignment{{Label: "FINAL", Source: "auto"}})

	if err := cat.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := cat.MatchTagAssignments(ctx, "FC2PPV-4162750", "FC2PPV-4162750.mp4", "", ""); err != nil || len(got) != 0 {
		t.Fatalf("deleted AV still matched: %+v err=%v", got, err)
	}
	for _, gone := range []string{"AV", "FINAL"} {
		if _, err := cat.getTagByLabel(ctx, gone); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("tag %s unexpectedly exists: %v", gone, err)
		}
	}
}
