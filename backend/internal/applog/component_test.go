package applog

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestCanonicalComponentAndSortOrder(t *testing.T) {
	cases := map[string]string{
		"p115":                    ComponentDrive,
		"PIKPAK":                  ComponentDrive,
		"dirtree":                 ComponentDrive,
		"scanner":                 ComponentScan,
		"skip-cleanup":            ComponentScan,
		"preview":                 ComponentMedia,
		"thumb":                   ComponentMedia,
		"thumbnail-maintenance":   ComponentMedia,
		"fingerprint":             ComponentMedia,
		"scriptcrawler":           ComponentCrawler,
		"scriptcrawler:script":    ComponentCrawler,
		"crawlerupload":           ComponentCrawler,
		"telegram-upload":         ComponentTelegram,
		"remote-upload":           ComponentUpload,
		"dedupe-maintenance":      ComponentCatalog,
		"blacklist-source-delete": ComponentCatalog,
		"scan-all":                ComponentNightly,
		"restore":                 ComponentBackup,
		"auth":                    ComponentAPI,
		"shorts":                  ComponentAPI,
		"logging":                 ComponentServer,
		"config":                  ComponentServer,
		"custom-plugin":           "custom-plugin",
		"  ":                      "",
	}
	for input, want := range cases {
		if got := CanonicalComponent(input); got != want {
			t.Errorf("CanonicalComponent(%q) = %q, want %q", input, got, want)
		}
	}

	got := []string{"zeta", ComponentServer, ComponentMedia, "alpha", ComponentDrive}
	SortComponents(got)
	want := []string{ComponentDrive, ComponentMedia, ComponentServer, "alpha", "zeta"}
	if !slices.Equal(got, want) {
		t.Fatalf("SortComponents = %v, want %v", got, want)
	}
}

func TestStoreMigratesLegacyComponentsAndRebuildsFTS(t *testing.T) {
	dir := t.TempDir()
	store := openTestStore(t, dir, 4<<20, 0)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing pre-consolidation logs.db containing legacy names.
	dbPath := filepath.Join(dir, dbFileName)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct {
		component string
		message   string
	}{
		{"thumbnail-maintenance", "reconciled local thumbnails"},
		{"p115", "list cooling down"},
		{"dedupe-maintenance", "duplicate merged"},
		{"logging", "runtime log store enabled"},
	} {
		if _, err := rawDB.Exec(
			`INSERT INTO logs(id, ts_ns, level, source, component, message) VALUES(?, ?, 'info', 'app', ?, ?)`,
			i+1, int64(1700000000+i)*1e9, row.component, row.message,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, dir, 4<<20, 0)
	meta, err := reopened.Meta(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantComponents := []string{ComponentDrive, ComponentMedia, ComponentCatalog, ComponentServer}
	if !slices.Equal(meta.Components, wantComponents) {
		t.Fatalf("migrated meta.Components = %v, want %v", meta.Components, wantComponents)
	}

	// Verify both indexed component queries and FTS5 searches see migrated values.
	snap, err := reopened.Query(context.Background(), Query{Components: []string{ComponentDrive, ComponentMedia}})
	if err != nil || len(snap.Entries) != 2 {
		t.Fatalf("multi-component query after migration = %+v, err=%v", snap, err)
	}
	ftsSnap, err := reopened.Query(context.Background(), Query{Search: "catalog"})
	if err != nil || len(ftsSnap.Entries) != 1 || ftsSnap.Entries[0].Component != ComponentCatalog {
		t.Fatalf("FTS5 query for migrated component = %+v, err=%v", ftsSnap, err)
	}
}

func TestBackendOnlyEmitsCanonicalComponents(t *testing.T) {
	backendRoot := filepath.Clean(filepath.Join("..", ".."))
	rawLiteralPat := regexp.MustCompile(
		`"component"\s*,\s*"([^"]+)"` +
			`|Component:\s*"([^"]+)"` +
			`|applog\.(?:NewTask|WithComponent)\([^,]+,\s*"([^"]+)"`,
	)

	var violations []string
	for _, subdir := range []string{"cmd", "internal"} {
		root := filepath.Join(backendRoot, subdir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			for _, match := range rawLiteralPat.FindAllStringSubmatch(string(data), -1) {
				val := ""
				for _, group := range match[1:] {
					if group != "" {
						val = group
						break
					}
				}
				if val != "" {
					rel, _ := filepath.Rel(backendRoot, path)
					violations = append(violations, rel+": raw component literal "+val)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("use applog.Component* constants instead of raw component literals:\n%s", strings.Join(violations, "\n"))
	}
}

func TestHubSubscribeNormalizesLegacyComponentFilter(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 4<<20, 0)
	ch, cancel := store.Subscribe(Query{Components: []string{"preview"}})
	defer cancel()

	id := store.Submit(Record{Level: LevelInfo, Component: ComponentMedia, Message: "ready"})
	got := <-ch
	if got.ID != id || got.Component != ComponentMedia {
		t.Fatalf("live record = %+v, want id=%d component=%q", got, id, ComponentMedia)
	}
}
