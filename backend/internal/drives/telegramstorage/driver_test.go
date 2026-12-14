package telegramstorage

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func openTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func TestPlaybackRelocationAndAlbumDeletion(t *testing.T) {
	ctx := context.Background()
	cat := openTestCatalog(t)
	storeRoot := t.TempDir()
	for _, id := range []string{"first.media", "second.media"} {
		f, err := cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: id, JobID: id, Directory: "海边旅行-1234", GroupKey: "album"})
		if err != nil {
			t.Fatal(err)
		}
		p, err := Prepare(storeRoot, f)
		if err != nil || os.WriteFile(p, []byte("0123456789"), 0o640) != nil || os.WriteFile(p+".part", []byte("p"), 0o600) != nil {
			t.Fatalf("prepare %s: %v", id, err)
		}
	}
	drv := New(cat, func() string { return storeRoot })
	reg := proxy.NewRegistry()
	reg.Set(drv.ID(), drv)
	p := proxy.New(reg)

	serveRange := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/stream", nil)
		req.Header.Set("Range", "bytes=2-5")
		rr := httptest.NewRecorder()
		p.ServeStream(rr, req, drv.ID(), id)
		return rr
	}
	if rr := serveRange("first.media"); rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" {
		t.Fatalf("range = %d %q", rr.Code, rr.Body.String())
	}
	for _, bad := range []string{"../secret", "panel-status.json"} {
		if _, err := drv.StreamURL(ctx, bad); err == nil {
			t.Fatalf("accepted unregistered %q", bad)
		}
	}

	relocated := filepath.Join(t.TempDir(), "relocated")
	if err := os.Rename(storeRoot, relocated); err != nil {
		t.Fatal(err)
	}
	storeRoot = relocated
	if rr := serveRange("first.media"); rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" {
		t.Fatalf("relocated range = %d %q", rr.Code, rr.Body.String())
	}
	if err := drv.Remove(ctx, "first.media"); err != nil || drv.Remove(ctx, "first.media") != nil {
		t.Fatalf("Remove first failed: %v", err)
	}
	if _, err := cat.TelegramLocalFile(ctx, "first.media"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("catalog record remained")
	}
	second := filepath.Join(storeRoot, "library", "海边旅行-1234", "second.media")
	if data, err := os.ReadFile(second); err != nil || string(data) != "0123456789" {
		t.Fatalf("sibling damaged: %q, %v", data, err)
	}
	if err := drv.Remove(ctx, "second.media"); err != nil {
		t.Fatal(err)
	}
	_, dirErr := os.Stat(filepath.Dir(second))
	_, rootErr := os.Stat(filepath.Join(storeRoot, "library"))
	if !errors.Is(dirErr, os.ErrNotExist) || rootErr != nil {
		t.Fatalf("dir prune dirErr=%v rootErr=%v", dirErr, rootErr)
	}
}

func TestRejectsTraversalAndSymlinks(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"..", "../outside", "nested/album", "bad\nname", t.TempDir()} {
		if _, err := Prepare(root, catalog.TelegramLocalFile{FileID: "v.media", Directory: dir}); err == nil {
			t.Fatalf("accepted dir %q", dir)
		}
	}
	lib, outside := filepath.Join(root, "library"), t.TempDir()
	_ = os.Mkdir(lib, 0o750)
	secret := filepath.Join(outside, "PRIVATE_TOKEN")
	_ = os.WriteFile(secret, []byte("secret"), 0o600)
	if err := os.Symlink(outside, filepath.Join(lib, "linked")); err != nil {
		t.Skip(err)
	}
	_ = os.Symlink(secret, filepath.Join(lib, "linked.media"))
	if _, err := Prepare(root, catalog.TelegramLocalFile{FileID: "v.media", Directory: "linked"}); err == nil {
		t.Fatal("album symlink accepted")
	}
	for _, id := range []string{"../PRIVATE_TOKEN", secret, "linked.media", ".."} {
		if _, err := Path(root, catalog.TelegramLocalFile{FileID: id}); err == nil || strings.Contains(err.Error(), "PRIVATE_TOKEN") {
			t.Fatalf("Path(%q) = %v", id, err)
		}
	}
	linkedRoot := t.TempDir()
	_ = os.Symlink(outside, filepath.Join(linkedRoot, "library"))
	if _, err := Prepare(linkedRoot, catalog.TelegramLocalFile{FileID: "v.media", Directory: "new"}); err == nil {
		t.Fatal("library symlink accepted")
	}
}

func TestLocalPathErrorClassification(t *testing.T) {
	ctx := context.Background()
	cat := openTestCatalog(t)
	_, _ = cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: "v.media", JobID: "j"})
	drv := New(cat, func() string { return filepath.Join(t.TempDir(), "unavailable") })
	if _, err := drv.LocalPath(ctx, "unregistered.media"); !errors.Is(err, sql.ErrNoRows) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unregistered = %v", err)
	}
	if _, err := drv.LocalPath(ctx, "v.media"); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unavailable = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := drv.LocalPath(cctx, "v.media"); !errors.Is(err, context.Canceled) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled = %v", err)
	}
	_ = cat.Close()
	if _, err := drv.LocalPath(ctx, "v.media"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed db = %v", err)
	}
}
