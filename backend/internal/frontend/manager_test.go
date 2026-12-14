package frontend

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testArchive(t *testing.T, version, apiMin, script string, extra *tar.Header) []byte {
	t.Helper()
	return testNamedArchive(t, "test-web", version, apiMin, script, extra)
}

func testNamedArchive(t *testing.T, name, version, apiMin, script string, extra *tar.Header) []byte {
	t.Helper()
	manifest := Manifest{FormatVersion: 1, Name: name, Version: version, APIMin: apiMin, APIMax: "2.0.0"}
	metadata, _ := json.Marshal(manifest)
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	for _, file := range []struct{ name, body string }{
		{"frontend.json", string(metadata)},
		{"index.html", `<script src="` + manifest.BaseURL() + `assets/app.js"></script>`},
		{"assets/app.js", script},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Mode: 0644, Size: int64(len(file.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if extra != nil {
		if err := tw.WriteHeader(extra); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func testManager(t *testing.T) *Manager {
	t.Helper()
	builtin := t.TempDir()
	if err := unpack(bytes.NewReader(testArchive(t, "1.0.0", "1.0.0", "builtin", nil)), builtin); err != nil {
		t.Fatal(err)
	}
	m, err := New(t.TempDir(), builtin, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RetainBuiltin(); err != nil {
		t.Fatal(err)
	}
	return m
}

func newMockReleaseSource(t *testing.T, path, tag string, draft, prerelease bool, archive []byte) (*ReleaseSource, func()) {
	t.Helper()
	digest := sha256.Sum256(archive)
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.EqualFold(r.URL.Path, path):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": tag, "draft": draft, "prerelease": prerelease,
				"assets": []releaseAsset{{Name: ArchiveName, URL: base + "/archive"}, {Name: ArchiveName + ".sha256", URL: base + "/checksum"}},
			})
		case r.URL.Path == "/archive":
			if archive == nil {
				t.Errorf("unexpected archive download: %s", r.URL)
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(archive)
		case r.URL.Path == "/checksum":
			_, _ = fmt.Fprintf(w, "%x  %s\n", digest, ArchiveName)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	base = server.URL
	return &ReleaseSource{Client: server.Client(), apiURL: server.URL}, server.Close
}

func TestInstallActivateRollbackAndRetainedAssets(t *testing.T) {
	m := testManager(t)
	first, err := m.Install(bytes.NewReader(testArchive(t, "1.1.0", "1.0.0", "first", nil)), InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if directory, _ := m.ActiveDirectory(); directory != m.builtin {
		t.Fatal("installation changed the active site")
	}
	if err := m.Activate(first.ID()); err != nil {
		t.Fatal(err)
	}
	second, err := m.Install(bytes.NewReader(testArchive(t, "1.2.0", "1.0.0", "second", nil)), InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(second.ID()); err != nil {
		t.Fatal(err)
	}
	old, err := m.AssetDirectory(first.Name, first.Version)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(old, "assets/app.js")); string(data) != "first" {
		t.Fatal("old chunks disappeared")
	}
	if err := m.Rollback(); err != nil {
		t.Fatal(err)
	}
	if status, _ := m.Status(); status.Active != first.ID() {
		t.Fatalf("rollback selected %s", status.Active)
	}
	if err := m.Activate(""); err != nil {
		t.Fatal(err)
	}
	if directory, _ := m.ActiveDirectory(); directory != m.builtin {
		t.Fatal("reset did not select builtin")
	}
	// CLI and server instances observe the same durable selection without restart.
	other, err := New(filepath.Dir(m.root), m.builtin, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Activate(second.ID()); err != nil {
		t.Fatal(err)
	}
	if status, _ := m.Status(); status.Active != second.ID() {
		t.Fatal("selection did not propagate")
	}
	// Retained builtin assets survive removal of the application builtin directory.
	if err := os.RemoveAll(m.builtin); err != nil {
		t.Fatal(err)
	}
	dir, err := m.AssetDirectory("test-web", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "assets/app.js")); err != nil || string(data) != "builtin" {
		t.Fatalf("old bundled asset missing: %v", err)
	}
}

func TestRejectedPackagesLeaveCurrentVersionUntouched(t *testing.T) {
	m := testManager(t)
	valid := testArchive(t, "1.1.0", "1.0.0", "original", nil)
	installed, err := m.Install(bytes.NewReader(valid), InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(installed.ID()); err != nil {
		t.Fatal(err)
	}
	before, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	candidate := testArchive(t, "1.3.0", "1.0.0", "candidate", nil)
	for _, tc := range []struct {
		name string
		data []byte
		opts InstallOptions
	}{
		{"checksum", valid, InstallOptions{SHA256: strings.Repeat("0", 64)}},
		{"incompatible", testArchive(t, "1.2.0", "1.5.0", "incompatible", nil), InstallOptions{}},
		{"replace-version", testArchive(t, "1.1.0", "1.0.0", "changed", nil), InstallOptions{}},
		{"traversal", testArchive(t, "1.2.0", "1.0.0", "", &tar.Header{Name: "../escape", Mode: 0644, Typeflag: tar.TypeReg}), InstallOptions{}},
		{"symlink", testArchive(t, "1.2.0", "1.0.0", "", &tar.Header{Name: "escape", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}), InstallOptions{}},
		{"duplicate", testArchive(t, "1.2.0", "1.0.0", "", &tar.Header{Name: "index.html", Mode: 0644, Typeflag: tar.TypeReg}), InstallOptions{}},
		{"truncated", valid[:len(valid)-5], InstallOptions{}},
		{"wrong-name", candidate, InstallOptions{Name: "other-web"}},
		{"wrong-version", candidate, InstallOptions{Version: "1.2.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Install(bytes.NewReader(tc.data), tc.opts); err == nil {
				t.Fatal("invalid package accepted")
			}
			after, err := m.Status()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("rejected archive changed status: %+v %v", after, err)
			}
		})
	}
	if err := m.Activate("test-web@1.3.0"); err == nil {
		t.Fatal("rejected archive can be activated")
	}
	if _, err := m.AssetDirectory("test-web", "1.3.0"); err == nil {
		t.Fatal("rejected archive exposes assets")
	}
	if _, err := m.Install(bytes.NewReader(candidate), InstallOptions{Name: "test-web", Version: "1.3.0"}); err != nil {
		t.Fatalf("matching identity install failed: %v", err)
	}
}

func TestReleaseSourceInstallVerificationAndOfflineReuse(t *testing.T) {
	t.Run("fixed tag digest and invalid versions", func(t *testing.T) {
		m := testManager(t)
		source, closeServer := newMockReleaseSource(t, "/repos/owner/web/releases/tags/v1.3.0", "v1.3.0", false, false, testArchive(t, "1.3.0", "1.0.0", "remote", nil))
		defer closeServer()
		release, err := source.Install(context.Background(), m, ReleaseRequest{Repository: "owner/web", Version: "v1.3.0"})
		if err != nil || release.Repository != "owner/web" || release.Version != "1.3.0" {
			t.Fatalf("unexpected release: %+v %v", release, err)
		}
		for _, version := range []string{"latest", "main", "1.3.0", "v../evil"} {
			if _, err := source.Install(context.Background(), m, ReleaseRequest{Repository: "owner/web", Version: version}); err == nil {
				t.Fatalf("accepted invalid version %s", version)
			}
		}
	})

	t.Run("fixed tag manifest mismatch leaves no release", func(t *testing.T) {
		m := testManager(t)
		before, _ := m.Status()
		source, closeServer := newMockReleaseSource(t, "/repos/owner/web/releases/tags/v1.3.0", "v1.3.0", false, false, testArchive(t, "1.4.0", "1.0.0", "wrong-tag", nil))
		defer closeServer()
		if _, err := source.Install(context.Background(), m, ReleaseRequest{Repository: "owner/web", Version: "v1.3.0"}); err == nil {
			t.Fatal("accepted mismatched release tag")
		}
		if after, err := m.Status(); err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("rejected release changed status: %+v %v", after, err)
		}
		if err := m.Activate("test-web@1.4.0"); err == nil {
			t.Fatal("rejected release can be activated")
		}
	})

	for _, sc := range []struct {
		name, tag                  string
		draft, prerelease, success bool
	}{
		{"latest", "v1.3.0", false, false, true},
		{"manifest mismatch", "v1.4.0", false, false, false},
		{"invalid tag", "main", false, false, false},
		{"draft", "v1.3.0", true, false, false},
		{"prerelease", "v1.3.0", false, true, false},
	} {
		t.Run("latest/"+sc.name, func(t *testing.T) {
			m := testManager(t)
			before, _ := m.Status()
			source, closeServer := newMockReleaseSource(t, "/repos/owner/web/releases/latest", sc.tag, sc.draft, sc.prerelease, testArchive(t, "1.3.0", "1.0.0", "latest", nil))
			defer closeServer()
			release, err := source.Install(context.Background(), m, ReleaseRequest{Repository: "https://github.com/owner/web.git"})
			if sc.success {
				if err != nil || release.Version != "1.3.0" {
					t.Fatalf("latest: %+v %v", release, err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted invalid latest release")
			}
			if after, err := m.Status(); err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("failed install published release: %+v %v", after, err)
			}
		})
	}

	t.Run("reuses installed release offline", func(t *testing.T) {
		m := testManager(t)
		for _, version := range []string{"1.1.0", "1.3.0"} {
			if _, err := m.Install(bytes.NewReader(testArchive(t, version, "1.0.0", version, nil)), InstallOptions{Repository: "owner/web"}); err != nil {
				t.Fatal(err)
			}
		}
		for _, tag := range []string{"v1.3.0", "v1.2.0"} {
			source, closeServer := newMockReleaseSource(t, "/repos/owner/web/releases/latest", tag, false, false, nil)
			release, err := source.Install(context.Background(), m, ReleaseRequest{Repository: "https://github.com/Owner/Web.git"})
			closeServer()
			if err != nil || release.Version != "1.3.0" {
				t.Fatalf("latest %s installed %+v %v", tag, release, err)
			}
		}
	})
}

func TestUpdatesReadOnlyMetadataAndCompareNewestInstalled(t *testing.T) {
	m := testManager(t)
	for _, version := range []string{"1.2.0", "1.10.0"} {
		if _, err := m.Install(bytes.NewReader(testNamedArchive(t, "web", version, "1.0.0", version, nil)), InstallOptions{Repository: "https://github.com/owner/web"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Activate("web@1.2.0"); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ name, repo string }{{"other", "owner/other"}, {"failing", "owner/failing"}} {
		if _, err := m.Install(bytes.NewReader(testNamedArchive(t, item.name, "1.0.0", "1.0.0", item.name, nil)), InstallOptions{Repository: item.repo}); err != nil {
			t.Fatal(err)
		}
	}
	tags := map[string]string{"/repos/owner/web/releases/latest": "v1.10.0", "/repos/owner/other/releases/latest": "v1.1.0"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag, ok := tags[r.URL.Path]
		if !ok {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"assets":   []releaseAsset{{Name: ArchiveName, URL: "https://github.com/archive"}, {Name: ArchiveName + ".sha256", URL: "https://github.com/checksum"}},
		})
	}))
	defer server.Close()
	before, _ := m.Status()
	updates, err := (&ReleaseSource{Client: server.Client(), apiURL: server.URL}).Updates(context.Background(), m)
	if err != nil || !reflect.DeepEqual(updates, []Update{{Name: "other", Version: "1.1.0"}}) {
		t.Fatalf("updates: %+v %v", updates, err)
	}
	if after, _ := m.Status(); !reflect.DeepEqual(before, after) {
		t.Fatalf("update check changed state: %+v %+v", before, after)
	}
}
