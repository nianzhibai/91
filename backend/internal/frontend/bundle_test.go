package frontend

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const (
	officialRepository  = "https://github.com/owner/web"
	nostalgicRepository = "owner/nostalgic"
)

func testBundleVersions(t *testing.T, webVersion, nostalgicVersion string) string {
	t.Helper()
	packager, err := New(t.TempDir(), "", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	official, err := packager.Install(bytes.NewReader(testNamedArchive(t, "web", webVersion, "1.0.0", "official-"+webVersion, nil)), InstallOptions{Repository: officialRepository})
	if err != nil {
		t.Fatal(err)
	}
	nostalgic, err := packager.Install(bytes.NewReader(testNamedArchive(t, "nostalgic", nostalgicVersion, "1.0.0", "nostalgic-"+nostalgicVersion, nil)), InstallOptions{Repository: nostalgicRepository})
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "dist")
	if err := packager.WriteBundle(bundle, official.ID(), []string{official.ID(), nostalgic.ID()}); err != nil {
		t.Fatal(err)
	}
	return bundle
}

func TestBundledFrontendsRetainedAndListed(t *testing.T) {
	bundle := testBundleVersions(t, "1.0.0", "1.0.0")
	if site, err := BuiltinSite(bundle); err != nil || site != filepath.Join(bundle, "releases", "web@1.0.0", "site") {
		t.Fatalf("default site = %q, %v", site, err)
	}
	m, err := New(t.TempDir(), bundle, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	// Retention is idempotent across restarts.
	for range 2 {
		if err := m.RetainBuiltin(); err != nil {
			t.Fatal(err)
		}
	}
	status, err := m.Status()
	if err != nil || status.Active != "" || status.Builtin == nil || status.Builtin.Name != "web" {
		t.Fatalf("default frontend: %+v %v", status, err)
	}
	sources := map[string]string{}
	for _, release := range status.Installed {
		sources[release.ID()] = release.Repository
	}
	if len(sources) != 2 || sources["web@1.0.0"] != officialRepository || sources["nostalgic@1.0.0"] != nostalgicRepository {
		t.Fatalf("retained releases: %v", sources)
	}

	for _, version := range []string{"1.1.0", "1.3.0", "1.2.0", "2.0.0"} {
		if _, err := m.Install(bytes.NewReader(testArchive(t, version, "1.0.0", version, nil)), InstallOptions{Repository: "owner/community"}); err != nil {
			t.Fatal(err)
		}
	}
	// Incompatible newer release is skipped instead of offered.
	future := Manifest{FormatVersion: 1, Name: "test-web", Version: "2.0.0", APIMin: "1.5.0", APIMax: "2.0.0"}
	if err := writeJSONFile(filepath.Join(m.root, "releases", future.ID(), "site", "frontend.json"), future); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(bytes.NewReader(testNamedArchive(t, "local", "0.1.0", "1.0.0", "local", nil)), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	want := []Frontend{
		{ID: "nostalgic@1.0.0", Name: "nostalgic", Version: "1.0.0", Repository: nostalgicRepository, Builtin: true},
		{ID: "", Name: "web", Version: "1.0.0", Repository: officialRepository, Builtin: true, Active: true},
		{ID: "local@0.1.0", Name: "local", Version: "0.1.0"},
		{ID: "test-web@1.3.0", Name: "test-web", Version: "1.3.0", Repository: "owner/community"},
	}
	if frontends, err := m.Frontends(); err != nil || !reflect.DeepEqual(frontends, want) {
		t.Fatalf("frontends:\n got %+v\nwant %+v (%v)", frontends, want, err)
	}
	if err := m.Activate("test-web@1.1.0"); err != nil {
		t.Fatal(err)
	}
	want[1].Active = false
	want[3].ID, want[3].Version, want[3].Active = "test-web@1.1.0", "1.1.0", true
	if frontends, err := m.Frontends(); err != nil || !reflect.DeepEqual(frontends, want) {
		t.Fatalf("pinned frontends:\n got %+v\nwant %+v (%v)", frontends, want, err)
	}

	// Bundled assets outlive the application bundle directory.
	if err := os.RemoveAll(bundle); err != nil {
		t.Fatal(err)
	}
	dir, err := m.AssetDirectory("nostalgic", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "assets/app.js")); string(data) != "nostalgic-1.0.0" {
		t.Fatal("bundled asset missing after upgrade")
	}

	// Default site without manifest is still listed as builtin active.
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "index.html"), []byte("custom"), 0644); err != nil {
		t.Fatal(err)
	}
	plain, err := New(t.TempDir(), site, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if frontends, err := plain.Frontends(); err != nil || !reflect.DeepEqual(frontends, []Frontend{{Builtin: true, Active: true}}) {
		t.Fatalf("manifestless frontends: %+v %v", frontends, err)
	}
}

func TestInvalidAndCorruptedBundleRejected(t *testing.T) {
	corrupt := testBundleVersions(t, "1.0.0", "1.0.0")
	if err := os.WriteFile(filepath.Join(corrupt, "releases", "nostalgic@1.0.0", "site", "assets", "app.js"), []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	m, err := New(t.TempDir(), corrupt, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RetainBuiltin(); err == nil {
		t.Fatal("modified bundled frontend was retained")
	}
	status, _ := m.Status()
	for _, release := range status.Installed {
		if release.Name == "nostalgic" {
			t.Fatal("modified bundled frontend became installable")
		}
	}

	badIndex := testBundleVersions(t, "1.0.0", "1.0.0")
	if err := os.WriteFile(filepath.Join(badIndex, BundleFile), []byte(`{"formatVersion":1,"default":"../web"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.TempDir(), badIndex, "1.0.0"); err == nil {
		t.Fatal("invalid default accepted")
	}
	if _, err := BuiltinSite(badIndex); err == nil {
		t.Fatal("invalid default resolved")
	}
}

func TestRetainBuiltinAdvancesActiveBundledFrontend(t *testing.T) {
	dataDir := t.TempDir()
	retain := func(webVer, nosVer string) *Manager {
		t.Helper()
		m, err := New(dataDir, testBundleVersions(t, webVer, nosVer), "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if err := m.RetainBuiltin(); err != nil {
			t.Fatal(err)
		}
		return m
	}

	m1 := retain("1.0.0", "1.0.0")
	if err := m1.Activate("nostalgic@1.0.0"); err != nil {
		t.Fatal(err)
	}

	// Bundle upgrade advances active non-default builtin and records previous for rollback.
	m2 := retain("1.1.0", "1.1.0")
	if status, err := m2.Status(); err != nil || status.Active != "nostalgic@1.1.0" || status.Previous == nil || *status.Previous != "nostalgic@1.0.0" {
		t.Fatalf("after bundle upgrade: %+v %v", status, err)
	}

	// Explicit rollback survives restart on the same bundle.
	if err := m2.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := m2.RetainBuiltin(); err != nil {
		t.Fatal(err)
	}
	if status, err := m2.Status(); err != nil || status.Active != "nostalgic@1.0.0" {
		t.Fatalf("rollback was overwritten on restart: %+v %v", status, err)
	}

	// Newer manually installed version is never downgraded by a lower bundle.
	newer, err := m2.Install(bytes.NewReader(testNamedArchive(t, "nostalgic", "1.3.0", "1.0.0", "manual-1.3.0", nil)), InstallOptions{Repository: nostalgicRepository})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Activate(newer.ID()); err != nil {
		t.Fatal(err)
	}
	m3 := retain("1.2.0", "1.2.0")
	if status, err := m3.Status(); err != nil || status.Active != "nostalgic@1.3.0" {
		t.Fatalf("newer active version was downgraded: %+v %v", status, err)
	}

	// Third-party frontend stays untouched when bundled frontends upgrade.
	community, err := m3.Install(bytes.NewReader(testNamedArchive(t, "community", "1.0.0", "1.0.0", "community", nil)), InstallOptions{Repository: "owner/community"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m3.Activate(community.ID()); err != nil {
		t.Fatal(err)
	}
	m4 := retain("1.4.0", "1.4.0")
	if status, err := m4.Status(); err != nil || status.Active != community.ID() {
		t.Fatalf("third-party frontend changed on upgrade: %+v %v", status, err)
	}
}
