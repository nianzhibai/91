package localstorage

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/scanner"
)

func TestInitListStreamAndRootPath(t *testing.T) {
	ctx := context.Background()
	if err := New(Config{ID: "local", RootPath: filepath.Join(t.TempDir(), "missing")}).Init(ctx); err == nil || !strings.Contains(err.Error(), "stat root") {
		t.Fatalf("missing root init = %v", err)
	}
	root := t.TempDir()
	sub := filepath.Join(root, "clips")
	_ = os.MkdirAll(sub, 0o755)
	videoPath := filepath.Join(sub, "sample.mp4")
	_ = os.WriteFile(videoPath, []byte("video"), 0o644)

	drv := New(Config{ID: "local", RootPath: root})
	if err := drv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	dirs, err := drv.List(ctx, drv.RootID())
	if err != nil || len(dirs) != 1 || !dirs[0].IsDir || strings.Contains(dirs[0].ID, "/") {
		t.Fatalf("dirs = %#v, %v", dirs, err)
	}
	files, err := drv.List(ctx, dirs[0].ID)
	if err != nil || len(files) != 1 || files[0].Name != "sample.mp4" || strings.Contains(files[0].ID, "/") {
		t.Fatalf("files = %#v, %v", files, err)
	}
	if link, err := drv.StreamURL(ctx, files[0].ID); err != nil || link.URL != videoPath {
		t.Fatalf("StreamURL = %+v, %v", link, err)
	}
	if p, rel, err := New(Config{RootPath: string(os.PathSeparator)}).pathForID(encodeRel("tmp")); err != nil || rel != "tmp" || p != filepath.Join(string(os.PathSeparator), "tmp") {
		t.Fatalf("pathForID('/') = (%q, %q, %v)", p, rel, err)
	}
}

func TestStreamURLRejectsTraversalAndSymlinkEscape(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.mp4")
	_ = os.WriteFile(secret, []byte("secret"), 0o644)
	_ = os.Symlink(secret, filepath.Join(root, "link.mp4"))
	drv := New(Config{ID: "local", RootPath: root})
	if _, err := drv.StreamURL(context.Background(), encodeRel("link.mp4")); err == nil || !strings.Contains(err.Error(), "path escapes root") {
		t.Fatalf("symlink escape = %v", err)
	}
	escaped := base64.RawURLEncoding.EncodeToString([]byte("../secret.mp4"))
	if _, err := drv.StreamURL(context.Background(), escaped); err == nil || !strings.Contains(err.Error(), "invalid relative path") {
		t.Fatalf("traversal = %v", err)
	}
}

func TestScannerPersistsLocalStorageVideo(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "collection"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "collection", "clip.mp4"), []byte("video"), 0o644)
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	drv := New(Config{ID: "local", RootPath: root})
	if stats, err := scanner.New(cat, drv, []string{".mp4"}, nil, nil).Run(ctx, drv.RootID()); err != nil || stats.Added != 1 {
		t.Fatalf("scan = %+v, %v", stats, err)
	}
	fileID := encodeRel("collection/clip.mp4")
	if got, err := cat.GetVideo(ctx, Kind+"-local-"+fileID); err != nil || got.DriveID != "local" || got.ParentID != encodeRel("collection") {
		t.Fatalf("video = %#v, %v", got, err)
	}
}
