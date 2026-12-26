package scriptcrawler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testFeedsDeclaration = `CRAWLER_FEEDS = '[{"id":"latest","label":"最新","default":true},{"id":"hot","label":"最热"}]'
`

func TestScriptPathAndConfiguration(t *testing.T) {
	t.Parallel()
	if IsConfigured(nil) || IsConfigured(map[string]string{"upload_drive_id": "pikpak"}) || IsConfigured(map[string]string{"script_path": " \t"}) {
		t.Fatal("IsConfigured accepted missing or blank script path")
	}

	root := filepath.Join(t.TempDir(), "crawler-scripts")
	credentials := map[string]string{"proxy": "http://localhost:8888"}
	if err := SetScriptPath(credentials, root, filepath.Join(root, "test.py")); err != nil {
		t.Fatal(err)
	}
	if credentials["script_file"] != "test.py" || credentials["script_path"] != "" || !IsConfigured(credentials) {
		t.Fatalf("imported script credentials = %+v", credentials)
	}
	moved := filepath.Join(t.TempDir(), "crawler-scripts")
	if got, err := ScriptPath(credentials, moved); err != nil || got != filepath.Join(moved, "test.py") {
		t.Fatalf("moved script = %q, %v", got, err)
	}

	external := filepath.Join(t.TempDir(), "external.py")
	if err := SetScriptPath(credentials, moved, external); err != nil {
		t.Fatal(err)
	}
	if credentials["script_file"] != "" || credentials["script_path"] != external {
		t.Fatalf("external script credentials = %+v", credentials)
	}
	if got, err := ScriptPath(credentials, root); err != nil || got != external {
		t.Fatalf("external script followed data directory: %q, %v", got, err)
	}

	for _, file := range []string{"../external.py", ".", filepath.Join(root, "absolute.py")} {
		if path, err := ScriptPath(map[string]string{"script_file": file}, root); err == nil {
			t.Fatalf("accepted escaping/absolute script_file %q as %q", file, path)
		}
	}
}

func TestMetadataAndFeedsParsing(t *testing.T) {
	t.Parallel()
	const header = "CRAWLER_NAME = 'Feeds'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"

	for _, protocol := range []string{"", "crawler.v1", "crawler.v2", "crawler.v4"} {
		source := "CRAWLER_NAME = 'Test'\n"
		if protocol != "" {
			source += "CRAWLER_PROTOCOL = '" + protocol + "'\n"
		}
		if _, err := ExtractMetadata(source); err == nil || !strings.Contains(err.Error(), "CRAWLER_PROTOCOL") {
			t.Fatalf("accepted protocol %q: %v", protocol, err)
		}
	}

	source := "\"\"\"\nCRAWLER_PROTOCOL = \"crawler.v1\"\n\"\"\"\n" + header + testFeedsDeclaration +
		"def nested():\n    CRAWLER_PROTOCOL = dynamic()\n    " + testFeedsDeclaration +
		"raise RuntimeError('must not execute metadata')\n"
	meta, err := ExtractMetadata(source)
	if err != nil || meta.Protocol != ProtocolV3 || meta.Name != "Feeds" || len(meta.Feeds) != 2 {
		t.Fatalf("metadata=%+v err=%v", meta, err)
	}
	for selected, expected := range map[string]string{"": "latest", "latest": "latest", "hot": "hot"} {
		if feed, err := meta.ResolveFeed(selected); err != nil || feed.ID != expected {
			t.Fatalf("selection=%q feed=%+v err=%v", selected, feed, err)
		}
	}
	if _, err := meta.ResolveFeed("removed"); err == nil {
		t.Fatal("unknown selection silently used the default")
	}

	// Indented CRAWLER_FEEDS is ignored and falls back to implicit default.
	meta, err = ExtractMetadata(header + "def nested():\n    " + testFeedsDeclaration)
	if err != nil || len(meta.Feeds) != 1 || meta.Feeds[0].ID != "default" || !meta.Feeds[0].Default {
		t.Fatalf("implicit default=%+v err=%v", meta, err)
	}

	for _, invalid := range []string{
		"CRAWLER_NAME = \"\"\nCRAWLER_PROTOCOL = \"crawler.v3\"",
		"CRAWLER_NAME = \"Test\"\nCRAWLER_PROTOCOL = \"crawler.\" + \"v3\"",
		"CRAWLER_NAME = 'Test'\n" + strings.Repeat("# filler\n", maxMetadataPreambleLines) + "CRAWLER_PROTOCOL = 'crawler.v3'\n",
		header + testFeedsDeclaration + testFeedsDeclaration,
		header + strings.Repeat("# filler\n", maxMetadataPreambleLines) + testFeedsDeclaration,
		header + "CRAWLER_FEEDS = make_feeds()\n",
	} {
		if _, err := ExtractMetadata(invalid); err == nil {
			t.Fatalf("accepted invalid metadata: %.80s", invalid)
		}
	}

	for _, raw := range []string{
		`[]`, `null`, `[null]`,
		`[{"id":"latest","label":"最新"}]`,
		`[{"id":"latest","label":"最新","default":true},{"id":"hot","label":"最热","default":true}]`,
		`[{"id":"latest","label":"最新","default":true},{"id":"latest","label":"另一个"}]`,
		`[{"id":"with spaces","label":"最新","default":true}]`,
		`[{"id":"最新","label":"最新","default":true}]`,
		`[{"id":"latest","label":" ","default":true}]`,
		`[{"id":"latest","label":"最新\n","default":true}]`,
		`[{"id":"latest","label":"最新","default":"true"}]`,
		`[{"id":"latest","label":"最新","default":true,"extra":1}]`,
		`[{"id":"latest","id":"hot","label":"最新","default":true}]`,
		`[{"id":"` + strings.Repeat("a", 65) + `","label":"最新","default":true}]`,
		`[{"id":"latest","label":"` + strings.Repeat("新", 81) + `","default":true}]`,
		strings.Repeat(" ", 64*1024+1),
	} {
		if _, err := parseFeeds(raw); err == nil {
			t.Fatalf("accepted invalid feeds: %.120s", raw)
		}
	}
}

func TestReadMetadataCacheInvalidatesOnModification(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cached.py")
	if err := os.WriteFile(path, []byte("CRAWLER_NAME = \"First Name\"\nCRAWLER_PROTOCOL = \"crawler.v3\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, err := ReadMetadata(path); err != nil || m.Name != "First Name" {
		t.Fatalf("first read = %+v err=%v", m, err)
	}
	if err := os.WriteFile(path, []byte("CRAWLER_NAME = \"Updated Crawler Name\"\nCRAWLER_PROTOCOL = \"crawler.v3\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)
	if m, err := ReadMetadata(path); err != nil || m.Name != "Updated Crawler Name" {
		t.Fatalf("invalidated read = %+v err=%v", m, err)
	}
}
