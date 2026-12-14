package localupload

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStreamURLResolvesStoredFileAndRejectsTraversal(t *testing.T) {
	uploadDir := filepath.Join(t.TempDir(), "uploads")
	drv := New(uploadDir)
	if err := drv.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	path := filepath.Join(uploadDir, "upload-1.mp4")
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	link, err := drv.StreamURL(context.Background(), "upload-1.mp4")
	if err != nil || link.URL != path {
		t.Fatalf("StreamURL = %+v, %v; want %q", link, err, path)
	}
	if _, err := drv.StreamURL(context.Background(), "../secret.mp4"); err == nil || !strings.Contains(err.Error(), "invalid upload file id") {
		t.Fatalf("traversal error = %v", err)
	}
}
