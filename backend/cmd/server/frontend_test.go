package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/frontend"
	"github.com/nianzhibai/91/backend/internal/httpapi"
)

func frontendFixtureForAPI(t *testing.T, name, version, apiMin, apiMax string) []byte {
	t.Helper()
	manifest := frontend.Manifest{FormatVersion: 1, Name: name, Version: version, APIMin: apiMin, APIMax: apiMax}
	metadata, _ := json.Marshal(manifest)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{
		{"frontend.json", string(metadata)},
		{"index.html", `<script src="` + manifest.BaseURL() + `assets/app.js"></script>`},
		{"assets/app.js", version},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func frontendFixture(t *testing.T, version string) []byte {
	t.Helper()
	return frontendFixtureForAPI(t, "fixture", version, "2.0.0", "3.0.0")
}

func TestFrontendCommandsAndHTTPObserveTheSameSelection(t *testing.T) {
	data, builtin := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(builtin, "index.html"), "bundled frontend")
	t.Setenv("VIDEO_FRONTEND_DIR", builtin)
	t.Setenv("VIDEO_FRONTEND_MODE", "auto")

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	configBody := fmt.Sprintf("storage:\n  data_dir: %q\n", data)
	writeTestFile(t, configPath, configBody)

	manager, err := frontend.New(data, builtin, httpapi.Version)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	if err := mountFrontend(router, manager); err != nil {
		t.Fatal(err)
	}
	runCmd := func(args ...string) frontend.Status {
		t.Helper()
		var out bytes.Buffer
		if err := runFrontendCommand(append(args, "--config", configPath), &out, &out); err != nil {
			t.Fatal(err)
		}
		var status frontend.Status
		if err := json.Unmarshal(out.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	get := func(path string, want int) string {
		t.Helper()
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != want {
			t.Fatalf("%s: status=%d want %d body=%s", path, rr.Code, want, rr.Body.String())
		}
		return rr.Body.String()
	}

	pkgPath := filepath.Join(t.TempDir(), "frontend.tar.gz")
	if err := os.WriteFile(pkgPath, frontendFixture(t, "1.0.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if status := runCmd("install", "--package", pkgPath); status.Active != "fixture@1.0.0" {
		t.Fatalf("status = %+v", status)
	}
	get("/", http.StatusOK)
	if got := get("/_frontend/fixture/1.0.0/assets/app.js", http.StatusOK); got != "1.0.0" {
		t.Fatal(got)
	}
	get("/_frontend/fixture/1.0.0/missing", http.StatusNotFound)
	get("/api/missing", http.StatusNotFound)

	runCmd("reset")
	if got := get("/", http.StatusOK); got != "bundled frontend" {
		t.Fatal(got)
	}
	get("/_frontend/fixture/1.0.0/assets/app.js", http.StatusOK)
	runCmd("rollback")
	if status := runCmd("status"); status.Active != "fixture@1.0.0" {
		t.Fatalf("status = %+v", status)
	}
	if actual, err := os.ReadFile(configPath); err != nil || string(actual) != configBody {
		t.Fatal("frontend command modified configuration")
	}
}

func TestFrontendRevalidatesUnversionedAndSwitchedPages(t *testing.T) {
	t.Run("unversioned assets use content ETag", func(t *testing.T) {
		dir := t.TempDir()
		files := map[string]string{
			"index.html":           "<html>app</html>",
			"manifest.webmanifest": `{"display":"standalone"}`,
			"icon.png":             "icon content",
		}
		for name, body := range files {
			writeTestFile(t, filepath.Join(dir, name), body)
		}
		h := frontendHandler(dir)
		for target, wantBody := range map[string]string{
			"/": files["index.html"], "/admin": files["index.html"],
			"/manifest.webmanifest": files["manifest.webmanifest"], "/icon.png": files["icon.png"],
		} {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, target, nil))
			if rr.Code != http.StatusOK || rr.Body.String() != wantBody ||
				rr.Header().Get("Cache-Control") != frontendUnversionedAssetCacheControl ||
				rr.Header().Get("ETag") == "" || rr.Header().Get("Last-Modified") != "" {
				t.Fatalf("%s: status=%d headers=%v", target, rr.Code, rr.Header())
			}
			condReq := httptest.NewRequest(http.MethodGet, target, nil)
			condReq.Header.Set("If-None-Match", rr.Header().Get("ETag"))
			condRR := httptest.NewRecorder()
			h.ServeHTTP(condRR, condReq)
			if condRR.Code != http.StatusNotModified || condRR.Header().Get("Cache-Control") != frontendUnversionedAssetCacheControl {
				t.Fatalf("%s 304: code=%d cc=%q", target, condRR.Code, condRR.Header().Get("Cache-Control"))
			}
		}
	})

	t.Run("switching active frontend invalidates cached pages", func(t *testing.T) {
		builtin := t.TempDir()
		writeTestFile(t, filepath.Join(builtin, "index.html"), "bundled")
		t.Setenv("VIDEO_FRONTEND_DIR", builtin)
		t.Setenv("VIDEO_FRONTEND_MODE", "auto")

		manager, err := frontend.New(t.TempDir(), builtin, httpapi.Version)
		if err != nil {
			t.Fatal(err)
		}
		for i, version := range []string{"1.0.0", "1.1.0"} {
			rel, err := manager.Install(bytes.NewReader(frontendFixture(t, version)), frontend.InstallOptions{})
			if err != nil || manager.Activate(rel.ID()) != nil {
				t.Fatalf("install/activate %s: %v", version, err)
			}
			dir, err := manager.ActiveDirectory()
			if err != nil {
				t.Fatal(err)
			}
			modified := time.Date(2026, 1, i+1, 12, 0, 0, 0, time.UTC)
			if err := os.Chtimes(filepath.Join(dir, "index.html"), modified, modified); err != nil {
				t.Fatal(err)
			}
		}
		router := chi.NewRouter()
		if err := mountFrontend(router, manager); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"/", "/admin/settings", "/index.html"} {
			if err := manager.Activate("fixture@1.1.0"); err != nil {
				t.Fatal(err)
			}
			newer := httptest.NewRecorder()
			router.ServeHTTP(newer, httptest.NewRequest(http.MethodGet, target, nil))
			if newer.Code != http.StatusOK || newer.Header().Get("ETag") == "" {
				t.Fatalf("newer %s: %d %v", target, newer.Code, newer.Header())
			}
			if err := manager.Activate("fixture@1.0.0"); err != nil {
				t.Fatal(err)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, useETag := range []bool{false, true} {
					req := httptest.NewRequest(method, target, nil)
					req.Header.Set("If-Modified-Since", "Fri, 02 Jan 2026 12:00:00 GMT")
					if useETag {
						req.Header.Set("If-None-Match", newer.Header().Get("ETag"))
					}
					rr := httptest.NewRecorder()
					router.ServeHTTP(rr, req)
					if rr.Code != http.StatusOK || rr.Header().Get("ETag") == newer.Header().Get("ETag") {
						t.Fatalf("%s %s (etag=%v): code=%d", method, target, useETag, rr.Code)
					}
					if method == http.MethodGet && !bytes.Contains(rr.Body.Bytes(), []byte("/fixture/1.0.0/")) {
						t.Fatalf("served wrong version: %s", rr.Body.String())
					}
				}
			}
			if err := manager.Rollback(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("If-None-Match", newer.Header().Get("ETag"))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != http.StatusNotModified {
				t.Fatalf("rollback %s: code=%d want 304", target, rr.Code)
			}
		}
	})
}

func TestFrontendHandlerSecurityRoutingAndPrecompressedAssets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "index.html"), "<html>app</html>")
	writeTestFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	original := strings.Repeat("const optimized = true;\n", 128)
	assetPath := filepath.Join(dir, "assets", "app.js")
	writeTestFile(t, assetPath, original)

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = io.WriteString(gzw, original)
	_ = gzw.Close()
	if err := os.WriteFile(assetPath+".gz", gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	h := frontendHandler(dir)
	for _, blocked := range []string{
		"/.git/HEAD", "/.git/config", "/.aws/credentials", "/.ssh/id_rsa", "/.env", "/admin/.env",
		"/....//proc/self/environ", "/@fs/..%252fproc/self/environ", "/.well-known/security.txt",
		"/api/missing", "/admin/api/missing", "/p/missing", "/peer/backups/missing",
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, blocked, nil))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s: status=%d want 404", blocked, rr.Code)
		}
	}
	for _, allowed := range []string{"/", "/admin/drives", "/video/p115-115-123"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, allowed, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status=%d want 200", allowed, rr.Code)
		}
	}

	// Plain and precompressed hashed assets preserve immutable caching and content type.
	plain := httptest.NewRecorder()
	h.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if plain.Code != http.StatusOK || plain.Body.String() != original || plain.Header().Get("Cache-Control") != frontendHashedAssetCacheControl {
		t.Fatalf("plain asset: code=%d cc=%q", plain.Code, plain.Header().Get("Cache-Control"))
	}
	req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	pre := httptest.NewRecorder()
	h.ServeHTTP(pre, req)
	if pre.Code != http.StatusOK || pre.Header().Get("Content-Encoding") != "gzip" ||
		pre.Header().Get("Cache-Control") != frontendHashedAssetCacheControl ||
		!headerContainsToken(pre.Header(), "Vary", "Accept-Encoding") ||
		(!strings.HasPrefix(pre.Header().Get("Content-Type"), "text/javascript") && !strings.HasPrefix(pre.Header().Get("Content-Type"), "application/javascript")) {
		t.Fatalf("precompressed asset: code=%d headers=%v", pre.Code, pre.Header())
	}
	gzr, err := gzip.NewReader(pre.Body)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := io.ReadAll(gzr); err != nil || string(decoded) != original {
		t.Fatalf("decoded mismatch: err=%v", err)
	}
}

func TestFrontendModesAndManagedStartup(t *testing.T) {
	t.Run("invalid configuration fails explicitly", func(t *testing.T) {
		t.Setenv("VIDEO_FRONTEND_MODE", "auto")
		t.Setenv("VIDEO_FRONTEND_DIR", t.TempDir())
		if err := mountFrontend(chi.NewRouter(), nil); err == nil {
			t.Fatal("missing custom index.html accepted")
		}
		t.Setenv("VIDEO_FRONTEND_MODE", "typo")
		if err := mountFrontend(chi.NewRouter(), nil); err == nil {
			t.Fatal("invalid mode accepted")
		}
	})

	t.Run("absent builtin never serves cwd and honors auto vs disabled", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("VIDEO_FRONTEND_DIR", "")
		writeTestFile(t, "index.html", "not a frontend")
		for _, mode := range []string{"auto", "disabled"} {
			t.Setenv("VIDEO_FRONTEND_MODE", mode)
			manager, err := frontend.New(t.TempDir(), "", httpapi.Version)
			if err != nil {
				t.Fatal(err)
			}
			router := chi.NewRouter()
			router.Get("/api/server", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("backend")) })
			if err := mountFrontend(router, manager); err != nil {
				t.Fatal(err)
			}
			initRR := httptest.NewRecorder()
			router.ServeHTTP(initRR, httptest.NewRequest(http.MethodGet, "/", nil))
			if initRR.Code != http.StatusNotFound {
				t.Fatalf("mode=%s served cwd file: %d", mode, initRR.Code)
			}
			rel, err := manager.Install(bytes.NewReader(frontendFixture(t, "1.0.0")), frontend.InstallOptions{})
			if err != nil || manager.Activate(rel.ID()) != nil {
				t.Fatalf("install/activate: %v", err)
			}
			for _, target := range []string{"/", "/admin", "/_frontend/fixture/1.0.0/assets/app.js", "/api/server", "/api/missing"} {
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, target, nil))
				want := http.StatusNotFound
				if target == "/api/server" || (mode == "auto" && target != "/api/missing") {
					want = http.StatusOK
				}
				if rr.Code != want {
					t.Errorf("mode=%s %s: got %d want %d", mode, target, rr.Code, want)
				}
			}
		}
	})

	t.Run("resolves parent dist fallback", func(t *testing.T) {
		workspace := t.TempDir()
		backendDir := filepath.Join(workspace, "backend")
		if err := os.MkdirAll(backendDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(workspace, "dist", "index.html"), "<html>app</html>")
		t.Chdir(backendDir)
		t.Setenv("VIDEO_FRONTEND_DIR", "")
		if got, ok := resolveFrontendDir(); !ok || got != "../dist" {
			t.Fatalf("resolveFrontendDir() = (%q, %v), want (../dist, true)", got, ok)
		}
	})
}

func TestFrontendBundleServingAndAPIUpgradeFallback(t *testing.T) {
	packager, err := frontend.New(t.TempDir(), "", httpapi.Version)
	if err != nil {
		t.Fatal(err)
	}
	newDefault, err := packager.Install(bytes.NewReader(frontendFixtureForAPI(t, "nostalgic", "2.0.0", "2.0.0", "3.0.0")), frontend.InstallOptions{Repository: "https://github.com/owner/nostalgic"})
	if err != nil {
		t.Fatal(err)
	}
	newAlt, err := packager.Install(bytes.NewReader(frontendFixtureForAPI(t, "alt", "2.0.0", "2.0.0", "3.0.0")), frontend.InstallOptions{Repository: "https://github.com/owner/alt"})
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "dist")
	if err := packager.WriteBundle(bundle, newDefault.ID(), []string{newDefault.ID(), newAlt.ID()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIDEO_FRONTEND_DIR", bundle)
	t.Setenv("VIDEO_FRONTEND_MODE", "auto")
	if dir, ok := resolveFrontendDir(); !ok || dir != bundle {
		t.Fatalf("bundle not resolved: %q %v", dir, ok)
	}

	// Unmanaged router serves bundled default page directly.
	unmanaged := chi.NewRouter()
	if err := mountFrontend(unmanaged, nil); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	unmanaged.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(newDefault.BaseURL())) {
		t.Fatalf("unmanaged bundle page: %d %s", rr.Code, rr.Body.String())
	}

	// Incompatible v1 active frontend: third-party falls back to default, bundled alt upgrades in place.
	for _, tc := range []struct {
		name, legacyName, wantBase string
	}{
		{"third-party falls back", "custom", newDefault.BaseURL()},
		{"bundled alt upgrades", "alt", newAlt.BaseURL()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			v1, err := frontend.New(dataDir, "", "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			legacy, err := v1.Install(bytes.NewReader(frontendFixtureForAPI(t, tc.legacyName, "1.0.1", "1.0.0", "2.0.0")), frontend.InstallOptions{Repository: "https://github.com/owner/" + tc.legacyName})
			if err != nil || v1.Activate(legacy.ID()) != nil {
				t.Fatalf("v1 setup: %v", err)
			}
			v2, err := frontend.New(dataDir, bundle, httpapi.Version)
			if err != nil || v2.RetainBuiltin() != nil {
				t.Fatalf("v2 setup: %v", err)
			}
			router := chi.NewRouter()
			if err := mountFrontend(router, v2); err != nil {
				t.Fatal(err)
			}
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/", nil))
			if resp.Code != http.StatusOK || !bytes.Contains(resp.Body.Bytes(), []byte(tc.wantBase)) {
				t.Fatalf("upgraded page = %d %s, want %s", resp.Code, resp.Body.String(), tc.wantBase)
			}
		})
	}
}
