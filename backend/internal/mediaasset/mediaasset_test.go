package mediaasset

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testWebPBase64 = "UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA=="

func writeTestWebP(t *testing.T, path string) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(testWebPBase64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTestJPEG(t *testing.T, path string, fill color.RGBA) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 480, 270))
	for y := range 270 {
		for x := range 480 {
			c := fill
			if c.A == 0 {
				c = color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: uint8((x + y) % 256), A: 255}
			}
			frame.SetRGBA(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, frame, &jpeg.Options{Quality: 80}); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveGeneratedVideoAssets(t *testing.T) {
	if err := RemoveGeneratedVideoAssets("", "video-a", ""); !errors.Is(err, ErrGeneratedAssetRootRequired) {
		t.Fatalf("error = %v, want ErrGeneratedAssetRootRequired", err)
	}

	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.mp4")
	owned := []string{PreviewPath(root, "video-a"), ThumbnailPath(root, "video-a"), ShortsBackgroundPath(root, "video-a")}
	for _, p := range append(append([]string(nil), owned...), outside) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("asset"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveGeneratedVideoAssets(root, "video-a", outside); err != nil {
		t.Fatal(err)
	}
	for _, p := range owned {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("owned asset %s remains: %v", p, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file changed: %v", err)
	}

	relative := filepath.Join(root, "nested", "custom-preview.mp4")
	if err := os.MkdirAll(filepath.Dir(relative), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relative, []byte("preview"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveGeneratedVideoAssets(root, "video", "nested/custom-preview.mp4"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(relative); !os.IsNotExist(err) {
		t.Fatalf("relative preview not removed: %v", err)
	}
}

func TestNormalizeThumbnailJPEG(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy.jpg")
	writeTestWebP(t, legacy)
	if err := NormalizeThumbnailJPEG(legacy, legacy); err != nil {
		t.Fatalf("NormalizeThumbnailJPEG: %v", err)
	}
	data, err := os.ReadFile(legacy)
	if err != nil || len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		t.Fatalf("expected JPEG SOI: len=%d err=%v", len(data), err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode normalized JPEG: %v", err)
	}

	invalid, existing := filepath.Join(dir, "invalid.jpg"), filepath.Join(dir, "existing.jpg")
	_ = os.WriteFile(invalid, []byte("not an image"), 0o644)
	_ = os.WriteFile(existing, []byte("keep"), 0o644)
	if err := NormalizeThumbnailJPEG(invalid, existing); err == nil {
		t.Fatal("invalid source succeeded")
	}
	if got, _ := os.ReadFile(existing); string(got) != "keep" {
		t.Fatalf("existing overwritten: %q", got)
	}

	batchDir := t.TempDir()
	batchLegacy, batchInvalid := filepath.Join(batchDir, "legacy.jpg"), filepath.Join(batchDir, "invalid.jpg")
	writeTestWebP(t, batchLegacy)
	_ = os.WriteFile(batchInvalid, []byte("invalid"), 0o644)
	writeTestWebP(t, filepath.Join(batchDir, "ignored.webp"))
	stats, err := NormalizeThumbnailDirectoryJPEG(batchDir)
	if err == nil || stats.Scanned != 2 || stats.Normalized != 1 || stats.Failed != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	if format, err := imageFormat(batchLegacy); err != nil || format != "jpeg" {
		t.Fatalf("legacy format=%q err=%v", format, err)
	}
}

func TestAssetFilenamesAndCandidates(t *testing.T) {
	if ThumbnailFilename("video-1") != "video-1.jpg" || PreviewFilename("video-1") != "video-1.mp4" {
		t.Fatal("short safe IDs changed")
	}
	longID := "localstorage-" + strings.Repeat("x", 240)
	if got := ThumbnailFilename(longID); !strings.HasPrefix(got, "v-") || !strings.HasSuffix(got, ".jpg") || len(got) >= len(longID+".jpg") {
		t.Fatalf("long filename = %q", got)
	}
	if unsafe := ThumbnailFilename("dir/video"); unsafe == "dir/video.jpg" || strings.ContainsAny(unsafe, `/\`) {
		t.Fatalf("unsafe filename = %q", unsafe)
	}

	localDir := t.TempDir()
	mediumID := "localstorage-" + strings.Repeat("x", 190)
	got := ThumbnailPathCandidates(localDir, mediumID)
	if len(got) != 2 || got[0] != ThumbnailPath(localDir, mediumID) || filepath.Base(got[1]) != mediumID+".jpg" {
		t.Fatalf("medium candidates = %#v", got)
	}
	if got := ThumbnailPathCandidates(localDir, longID); len(got) != 1 {
		t.Fatalf("overlong candidates = %#v, want 1", got)
	}
}

func TestEnsureShortsBackground(t *testing.T) {
	localDir := t.TempDir()
	src, dst := ThumbnailPath(localDir, "video-1"), ShortsBackgroundPath(localDir, "video-1")
	writeTestJPEG(t, src, color.RGBA{})
	if err := EnsureShortsBackground(src, dst); err != nil {
		t.Fatalf("EnsureShortsBackground: %v", err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := jpeg.Decode(f)
	_ = f.Close()
	if err != nil || max(decoded.Bounds().Dx(), decoded.Bounds().Dy()) > shortsBackgroundMaxDimension {
		t.Fatalf("decoded=%v err=%v", decoded, err)
	}
	firstBytes, _ := os.ReadFile(dst)

	writeTestJPEG(t, src, color.RGBA{R: 240, G: 20, B: 40, A: 255})
	future := time.Now().Add(time.Second)
	if err := os.Chtimes(src, future, future); err != nil {
		t.Fatal(err)
	}
	if err := EnsureShortsBackground(src, dst); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if refreshed, _ := os.ReadFile(dst); bytes.Equal(firstBytes, refreshed) {
		t.Fatal("background cache did not refresh")
	}
	if info, err := os.Stat(dst); err != nil || info.ModTime().Before(future) {
		t.Fatalf("refreshed modtime = %v err=%v", info, err)
	}

	webpSrc, webpDst := ThumbnailPath(localDir, "webp-video"), ShortsBackgroundPath(localDir, "webp-video")
	writeTestWebP(t, webpSrc)
	if err := EnsureShortsBackground(webpSrc, webpDst); err != nil {
		t.Fatalf("webp shorts background: %v", err)
	}
	data, _ := os.ReadFile(webpDst)
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode webp-derived background: %v", err)
	}
}
