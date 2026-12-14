package catalog

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/tagging"
)

func openTestCatalog(t *testing.T) (*Catalog, context.Context) {
	t.Helper()
	return openTestCatalogAt(t, filepath.Join(t.TempDir(), "catalog.db")), context.Background()
}

func openTestCatalogAt(t *testing.T, path string) *Catalog {
	t.Helper()
	cat, err := Open(path)
	if err != nil {
		t.Fatalf("open catalog %s: %v", path, err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func seedTestVideos(t *testing.T, cat *Catalog, videos ...*Video) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	for _, v := range videos {
		cp := *v
		if cp.DriveID == "" {
			cp.DriveID = "drive"
		}
		if cp.FileID == "" {
			cp.FileID = "file-" + cp.ID
		}
		if cp.Title == "" {
			cp.Title = cp.ID
		}
		if cp.PublishedAt.IsZero() {
			cp.PublishedAt = now
		}
		if cp.CreatedAt.IsZero() {
			cp.CreatedAt = now
		}
		if cp.UpdatedAt.IsZero() {
			cp.UpdatedAt = now
		}
		if err := cat.UpsertVideo(ctx, &cp); err != nil {
			t.Fatalf("seed video %s: %v", cp.ID, err)
		}
	}
}

func loadStoredVideo(t *testing.T, cat *Catalog, id string) *Video {
	t.Helper()
	v, err := cat.GetVideo(context.Background(), id)
	if err != nil {
		t.Fatalf("get video %s: %v", id, err)
	}
	return v
}

func execSQL(t *testing.T, cat *Catalog, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := cat.db.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

func seedTagRules(t *testing.T, cat *Catalog) {
	t.Helper()
	for _, def := range []struct {
		label string
		rule  tagging.Rule
	}{
		{"AV", avTagRule},
		{"奶子", tagging.Rule{Keywords: []string{"奶子", "大奶", "巨乳", "美乳", "大胸", "揉胸", "揉奶"}}},
		{"后入", tagging.Rule{Keywords: []string{"后入"}}},
		{"美臀", tagging.Rule{Keywords: []string{"屁股", "翘臀", "美臀", "蜜桃臀", "大屁股"}}},
	} {
		if _, err := cat.ensureTagWithRules(context.Background(), def.label, def.rule, "user"); err != nil {
			t.Fatal(err)
		}
	}
}

func mustTag(t *testing.T, ctx context.Context, cat *Catalog, label string) Tag {
	t.Helper()
	tags, err := cat.ListTags(ctx)
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	for _, tag := range tags {
		if tag.Label == label {
			return tag
		}
	}
	t.Fatalf("tag %q not found", label)
	return Tag{}
}

func hasTableColumn(t *testing.T, cat *Catalog, table, column string) bool {
	t.Helper()
	rows, err := cat.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		if strings.EqualFold(name, column) {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	return false
}

func hasIndex(t *testing.T, cat *Catalog, name string) bool {
	t.Helper()
	var count int
	if err := cat.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'index' AND name = ?`, name).Scan(&count); err != nil {
		t.Fatalf("query index %s: %v", name, err)
	}
	return count > 0
}

func makeSet(values ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}

func blacklistVideo(t *testing.T, cat *Catalog, id string) {
	t.Helper()
	if err := cat.DeleteVideoGroup(context.Background(), id, VideoDeletionOptions{}, time.Time{}, nil, nil); err != nil {
		t.Fatalf("blacklist %s: %v", id, err)
	}
}

func admitScanned(t *testing.T, cat *Catalog, v *Video) bool {
	t.Helper()
	added, err := cat.InsertScannedVideo(context.Background(), v, nil)
	if err != nil {
		t.Fatalf("admit %s: %v", v.ID, err)
	}
	return added
}

func seedSettled(t *testing.T, cat *Catalog, id, driveID string, created time.Time) {
	t.Helper()
	if err := cat.UpsertVideo(context.Background(), &Video{
		ID: id, DriveID: driveID, FileID: id, FileName: id + ".mp4", Title: id, Size: 1000,
		CreatedAt: created, PublishedAt: created, UpdatedAt: created,
	}); err != nil {
		t.Fatal(err)
	}
	execSQL(t, cat, `UPDATE videos SET sampled_sha256 = 's2:`+id+`', fingerprint_status = 'ready',
		media_status = 'ready', preview_status = 'ready', preview_local = '`+id+`.mp4',
		thumbnail_url = '/p/thumb/`+id+`', thumbnail_status = 'ready', duration_seconds = 60
		WHERE id = '`+id+`'`)
}

func listDueWork(t *testing.T, cat *Catalog, driveID string, previews bool, now time.Time) []string {
	t.Helper()
	ctx := context.Background()
	fps, err := cat.ListDueFingerprints(ctx, driveID, now, 100000)
	if err != nil {
		t.Fatal(err)
	}
	assets, err := cat.ListDueAssets(ctx, driveID, previews, now, 100000)
	if err != nil {
		t.Fatal(err)
	}
	return append(fps, assets...)
}

func dueStepIDs(t *testing.T, cat *Catalog, driveID string, previews bool, need func(GenerationSteps) bool) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	for _, id := range listDueWork(t, cat, driveID, previews, time.Now()) {
		_, steps, err := cat.GenerationWork(ctx, id, previews)
		if err != nil {
			t.Fatal(err)
		}
		if need(steps) {
			out = append(out, id)
		}
	}
	return out
}

func sameTagList(got, want []string) bool {
	return slices.Equal(got, want)
}
