package crawlerupload

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/drives/yun139"
	"github.com/nianzhibai/91/backend/internal/scopedproxy"
)

const crawlerUploadWebPBase64 = "UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA=="

type fakeRegistry struct {
	byID     map[string]drives.Drive
	allCalls int
}

func newFakeRegistry() *fakeRegistry       { return &fakeRegistry{byID: make(map[string]drives.Drive)} }
func (r *fakeRegistry) Add(d drives.Drive) { r.byID[d.ID()] = d }
func (r *fakeRegistry) Get(id string) (drives.Drive, bool) {
	d, ok := r.byID[id]
	return d, ok
}
func (r *fakeRegistry) All() []drives.Drive {
	r.allCalls++
	out := make([]drives.Drive, 0, len(r.byID))
	for _, d := range r.byID {
		out = append(out, d)
	}
	return out
}

type fakeUploadDrive struct {
	id, kind, rootID string
	mu               sync.Mutex
	uploadCalls      int
	gotBodies        map[string][]byte
	gotParents       map[string]string
	ensureCalls      []string
	ensureProxy      bool
	uploadProxy      bool
	listCalls        int
	listEntries      []drives.Entry
}

func newFakeUploadDrive(id, kind, rootID string) *fakeUploadDrive {
	return &fakeUploadDrive{
		id: id, kind: kind, rootID: rootID,
		gotBodies: make(map[string][]byte), gotParents: make(map[string]string),
	}
}

func (d *fakeUploadDrive) Kind() string               { return d.kind }
func (d *fakeUploadDrive) ID() string                 { return d.id }
func (d *fakeUploadDrive) RootID() string             { return d.rootID }
func (d *fakeUploadDrive) Init(context.Context) error { return nil }
func (d *fakeUploadDrive) List(context.Context, string) ([]drives.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.listCalls++
	return append([]drives.Entry(nil), d.listEntries...), nil
}
func (d *fakeUploadDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *fakeUploadDrive) StreamURL(context.Context, string) (*drives.StreamLink, error) {
	return nil, drives.ErrNotSupported
}
func (d *fakeUploadDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *fakeUploadDrive) EnsureDir(ctx context.Context, pathFromRoot string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ensureCalls = append(d.ensureCalls, pathFromRoot)
	d.ensureProxy = scopedproxy.Configured(ctx)
	return d.rootID + "/" + pathFromRoot, nil
}
func (d *fakeUploadDrive) Rename(context.Context, string, string) error { return nil }
func (d *fakeUploadDrive) UploadAndReportHash(ctx context.Context, parentID, name string, r io.Reader, _ int64) (UploadResult, error) {
	body, _ := io.ReadAll(r)
	d.mu.Lock()
	d.uploadCalls++
	d.gotBodies[name] = body
	d.gotParents[name] = parentID
	d.uploadProxy = scopedproxy.Configured(ctx)
	d.mu.Unlock()
	return UploadResult{FileID: "remote-" + name, Hash: strings.Repeat("a", 40), Size: int64(len(body))}, nil
}

type fakeReconcileDrive struct {
	*fakeUploadDrive
	existing  *UploadResult
	findCalls int
}

func (d *fakeReconcileDrive) FindExisting(context.Context, string, string, int64) (*UploadResult, error) {
	d.findCalls++
	return d.existing, nil
}

type blockingFakeUploadDrive struct {
	*fakeUploadDrive
	started chan struct{}
	release chan struct{}
}

func (d *blockingFakeUploadDrive) UploadAndReportHash(ctx context.Context, parentID, name string, r io.Reader, size int64) (UploadResult, error) {
	select {
	case d.started <- struct{}{}:
	default:
	}
	select {
	case <-d.release:
		return d.fakeUploadDrive.UploadAndReportHash(ctx, parentID, name, r, size)
	case <-ctx.Done():
		return UploadResult{}, ctx.Err()
	}
}

type reconcilingCollisionDrive struct {
	*fakeUploadDrive
	existingUploadCache
}

func (d *reconcilingCollisionDrive) UploadAndReportHash(ctx context.Context, parent, name string, r io.Reader, size int64) (UploadResult, error) {
	res, err := d.fakeUploadDrive.UploadAndReportHash(ctx, parent, name, r, size)
	if err == nil {
		d.fakeUploadDrive.mu.Lock()
		d.listEntries = append(d.listEntries, drives.Entry{ID: res.FileID, Name: name, Size: res.Size, Hash: res.Hash})
		d.fakeUploadDrive.mu.Unlock()
	}
	return res, err
}

func (d *reconcilingCollisionDrive) FindExisting(ctx context.Context, parent, name string, size int64) (*UploadResult, error) {
	return findExistingDriveUpload(ctx, d, &d.existingUploadCache, parent, name, size)
}

func setupCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "91.db"))
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func setupScriptCrawler(t *testing.T, id string) *scriptcrawler.Driver {
	t.Helper()
	d := scriptcrawler.New(scriptcrawler.Config{ID: id, RootDir: t.TempDir()})
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("scriptcrawler init: %v", err)
	}
	return d
}

func registerCrawler(t *testing.T, cat *catalog.Catalog, reg *fakeRegistry, src *scriptcrawler.Driver, creds map[string]string) {
	t.Helper()
	reg.Add(src)
	if err := cat.UpsertDrive(context.Background(), &catalog.Drive{
		ID: src.ID(), Kind: scriptcrawler.Kind, Name: src.ID(), RootID: "/", Credentials: creds,
	}); err != nil {
		t.Fatalf("upsert crawler %s: %v", src.ID(), err)
	}
}

func writeCrawlerVideo(t *testing.T, cat *catalog.Catalog, d *scriptcrawler.Driver, sourceID, ext string, content []byte, readyAssets bool) string {
	t.Helper()
	return writeCrawlerVideoTitled(t, cat, d, sourceID, "Sample "+sourceID, ext, content, readyAssets)
}

func writeCrawlerVideoTitled(t *testing.T, cat *catalog.Catalog, d *scriptcrawler.Driver, sourceID, title, ext string, content []byte, readyAssets bool) string {
	t.Helper()
	fileID := sourceID + ext
	videoPath, err := d.VideoPath(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(videoPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	thumbPath, err := d.ThumbPath(sourceID + ".jpg")
	if err != nil {
		t.Fatal(err)
	}
	thumb, err := os.Create(thumbPath)
	if err != nil {
		t.Fatal(err)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			frame.SetRGBA(x, y, color.RGBA{R: 80, G: 120, B: 160, A: 255})
		}
	}
	if err := jpeg.Encode(thumb, frame, &jpeg.Options{Quality: 90}); err != nil {
		_ = thumb.Close()
		t.Fatal(err)
	}
	if err := thumb.Close(); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	videoID := scriptcrawler.BuildVideoID(d.ID(), sourceID)
	previewStatus, fingerprintStatus, sampled := "pending", "pending", ""
	if readyAssets {
		sum := sha256.Sum256(content)
		previewStatus, fingerprintStatus, sampled = "ready", "ready", "s2:"+hex.EncodeToString(sum[:])
	}
	if err := cat.UpsertVideo(context.Background(), &catalog.Video{
		ID: videoID, DriveID: d.ID(), FileID: fileID, FileName: fileID, Title: title,
		Author: "tester", Ext: strings.TrimPrefix(ext, "."), Size: int64(len(content)),
		PreviewStatus: previewStatus, FingerprintStatus: fingerprintStatus, SampledSHA256: sampled,
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return videoID
}

func TestRunOnceUploadsScriptCrawlerLocalVideo(t *testing.T) {
	ctx := context.Background()
	cat := setupCatalog(t)
	src := setupScriptCrawler(t, "crawler-one")
	target := newFakeUploadDrive("target-drive", "pikpak", "target-root")
	reg := newFakeRegistry()
	reg.Add(target)
	registerCrawler(t, cat, reg, src, map[string]string{
		"script_path":     "/tmp/example.py",
		"upload_drive_id": target.ID(),
		"upload_proxy":    "http://upload-proxy.example:7890",
	})

	videoID := writeCrawlerVideo(t, cat, src, "source-001", ".mp4", []byte("video payload"), true)
	webP, err := base64.StdEncoding.DecodeString(crawlerUploadWebPBase64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src.ThumbsDir(), "source-001.jpg"), webP, 0o644); err != nil {
		t.Fatal(err)
	}
	commonThumbDir := filepath.Join(t.TempDir(), "thumbs")
	m := New(Config{Catalog: cat, Registry: reg, CommonThumbDir: commonThumbDir})

	if err := m.RunOnce(ctx); err != nil {
		t.Fatalf("run once: %v", err)
	}

	wantName := desiredUploadName("Sample source-001", "source-001", "mp4")
	if target.uploadCalls != 1 || string(target.gotBodies[wantName]) != "video payload" ||
		target.gotParents[wantName] != "target-root/Script Crawlers/crawler-one" ||
		len(target.ensureCalls) != 1 || target.ensureCalls[0] != "Script Crawlers/crawler-one" {
		t.Fatalf("unexpected upload state: calls=%d ensure=%v", target.uploadCalls, target.ensureCalls)
	}
	if !target.ensureProxy || !target.uploadProxy || scopedproxy.Configured(ctx) {
		t.Fatalf("scoped proxy mismatch: ensure=%v upload=%v caller=%v", target.ensureProxy, target.uploadProxy, scopedproxy.Configured(ctx))
	}

	got, err := cat.GetVideo(ctx, videoID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DriveID != target.ID() || !strings.HasPrefix(got.FileID, "remote-") ||
		got.ParentID != "target-root/Script Crawlers/crawler-one" || got.DirName != "crawler-one" ||
		got.FileName != wantName || got.Title != strings.TrimSuffix(wantName, ".mp4") {
		t.Fatalf("unexpected migrated video: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(src.VideosDir(), "source-001.mp4")); !os.IsNotExist(err) {
		t.Fatalf("local video survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src.ThumbsDir(), "source-001.jpg")); !os.IsNotExist(err) {
		t.Fatalf("local thumb survived: %v", err)
	}
	commonThumb, err := os.Open(filepath.Join(commonThumbDir, videoID+".jpg"))
	if err != nil {
		t.Fatalf("common thumbnail missing: %v", err)
	}
	defer commonThumb.Close()
	if _, err := jpeg.Decode(commonThumb); err != nil {
		t.Fatalf("common thumbnail not normalized to JPEG: %v", err)
	}
}

func TestStartDriveUploadsOnlySelectedCrawlerWhileRunOnceRemainsGlobal(t *testing.T) {
	ctx := context.Background()
	cat := setupCatalog(t)
	first, second := setupScriptCrawler(t, "crawler-first"), setupScriptCrawler(t, "crawler-second")
	target := newFakeUploadDrive("target-drive", "pikpak", "target-root")
	reg := newFakeRegistry()
	reg.Add(target)
	for _, src := range []*scriptcrawler.Driver{first, second} {
		registerCrawler(t, cat, reg, src, map[string]string{
			"script_path":     "/tmp/example.py",
			"proxy":           "http://crawl-only-proxy.example:7890",
			"upload_drive_id": target.ID(),
		})
	}
	firstID := writeCrawlerVideo(t, cat, first, "first-source", ".mp4", []byte("first payload"), true)
	secondID := writeCrawlerVideo(t, cat, second, "second-source", ".mp4", []byte("second payload"), true)
	m := New(Config{Catalog: cat, Registry: reg})

	done, accepted := m.StartDrive(ctx, first.ID())
	if !accepted {
		t.Fatal("selected crawler not accepted")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	v1, _ := cat.GetVideo(ctx, firstID)
	v2, _ := cat.GetVideo(ctx, secondID)
	if v1.DriveID != target.ID() || v2.DriveID != second.ID() || target.uploadCalls != 1 || reg.allCalls != 0 {
		t.Fatalf("selected migration leaked scope: v1=%s v2=%s uploads=%d allCalls=%d", v1.DriveID, v2.DriveID, target.uploadCalls, reg.allCalls)
	}
	if err := m.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	v2, _ = cat.GetVideo(ctx, secondID)
	if v2.DriveID != target.ID() || target.uploadCalls != 2 || reg.allCalls != 1 || target.ensureProxy || target.uploadProxy {
		t.Fatalf("global migration failed or leaked crawl proxy: v2=%s uploads=%d allCalls=%d proxy=%v/%v",
			v2.DriveID, target.uploadCalls, reg.allCalls, target.ensureProxy, target.uploadProxy)
	}
}

func TestRunOnceSkipsIneligibleCrawlersAndPendingRestores(t *testing.T) {
	for _, tc := range []struct {
		name           string
		creds          map[string]string
		pendingRestore bool
	}{
		{"missing upload target", map[string]string{"script_path": "/tmp/example.py"}, false},
		{"unconfigured script path", map[string]string{"upload_drive_id": "target-drive"}, false},
		{"pending directory restore", map[string]string{"script_path": "/tmp/example.py", "upload_drive_id": "target-drive"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cat := setupCatalog(t)
			src := setupScriptCrawler(t, "crawler-skip")
			target := newFakeUploadDrive("target-drive", "pikpak", "target-root")
			reg := newFakeRegistry()
			reg.Add(target)
			registerCrawler(t, cat, reg, src, tc.creds)

			videoID := writeCrawlerVideo(t, cat, src, "source-skip", ".mp4", []byte("retained"), true)
			if tc.pendingRestore {
				if err := cat.DeleteVideoWithTombstoneOptions(ctx, videoID, catalog.DeleteVideoTombstoneOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := cat.RemoveDeletedVideo(ctx, videoID); err != nil {
					t.Fatal(err)
				}
			}

			if err := New(Config{Catalog: cat, Registry: reg}).RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if target.uploadCalls != 0 {
				t.Fatalf("upload calls = %d, want 0", target.uploadCalls)
			}
			if _, err := os.Stat(filepath.Join(src.VideosDir(), "source-skip.mp4")); err != nil {
				t.Fatalf("local source removed: %v", err)
			}
			if tc.pendingRestore {
				if requests, err := cat.ListCrawlerRestoreRequests(ctx, src.ID()); err != nil || len(requests) != 1 {
					t.Fatalf("restore requests = %#v err=%v", requests, err)
				}
			} else if got, err := cat.GetVideo(ctx, videoID); err != nil || got.DriveID != src.ID() {
				t.Fatalf("video migrated unexpectedly: %+v %v", got, err)
			}
		})
	}
}

func TestCrawlerUploadFollowsLiveGlobalPreviewSwitch(t *testing.T) {
	ctx := context.Background()
	cat, src, target, m := uploadTestSetup(t)
	videoID := writeCrawlerVideo(t, cat, src, "pending-preview", ".mp4", []byte("payload"), true)
	pending, err := cat.GetVideo(ctx, videoID)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.UpdatePreviewForSource(ctx, pending, "", "pending"); err != nil {
		t.Fatal(err)
	}
	enabled := true
	m.cfg.PreviewEnabled = func() bool { return enabled }
	if err := m.RunOnce(ctx); err != nil || target.uploadCalls != 0 {
		t.Fatalf("enabled preview switch did not block upload: calls=%d err=%v", target.uploadCalls, err)
	}
	enabled = false
	if err := m.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if video, err := cat.GetVideo(ctx, videoID); err != nil || video.DriveID != target.ID() || target.uploadCalls != 1 {
		t.Fatalf("disabled switch did not unblock upload: %+v err=%v calls=%d", video, err, target.uploadCalls)
	}
}

func TestStartDriveAndRunDriveAllowConcurrentDistinctTargets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cat := setupCatalog(t)
	c1, c2, c3 := setupScriptCrawler(t, "crawler-a"), setupScriptCrawler(t, "crawler-b"), setupScriptCrawler(t, "crawler-c")
	t1 := &blockingFakeUploadDrive{fakeUploadDrive: newFakeUploadDrive("target-1", "pikpak", "root-1"), started: make(chan struct{}, 1), release: make(chan struct{})}
	t2 := &blockingFakeUploadDrive{fakeUploadDrive: newFakeUploadDrive("target-2", "quark", "root-2"), started: make(chan struct{}, 1), release: make(chan struct{})}
	reg := newFakeRegistry()
	reg.Add(t1)
	reg.Add(t2)
	for _, pair := range []struct {
		src    *scriptcrawler.Driver
		target string
	}{{c1, t1.ID()}, {c2, t2.ID()}, {c3, t1.ID()}} {
		registerCrawler(t, cat, reg, pair.src, map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": pair.target})
		writeCrawlerVideo(t, cat, pair.src, pair.src.ID()+"-src", ".mp4", []byte("body-"+pair.src.ID()), true)
	}

	m := New(Config{Catalog: cat, Registry: reg})
	done1, ok1 := m.StartDrive(ctx, c1.ID())
	if !ok1 {
		t.Fatal("crawler-a should be accepted")
	}
	<-t1.started

	done2, ok2 := m.StartDrive(ctx, c2.ID())
	if !ok2 {
		t.Fatal("distinct target crawler-b should be accepted concurrently")
	}
	select {
	case <-t2.started:
	case <-time.After(2 * time.Second):
		t.Fatal("crawler-b did not start concurrently")
	}
	if done3, ok3 := m.StartDrive(ctx, c3.ID()); ok3 || done3 != nil {
		t.Fatalf("same-target crawler-c should be rejected while busy")
	}

	close(t1.release)
	close(t2.release)
	if err := <-done1; err != nil {
		t.Fatal(err)
	}
	if err := <-done2; err != nil {
		t.Fatal(err)
	}
	if err := m.RunDrive(ctx, c3.ID()); err != nil {
		t.Fatal(err)
	}
	if t1.uploadCalls != 2 || t2.uploadCalls != 1 {
		t.Fatalf("uploadCalls t1=%d t2=%d, want 2 and 1", t1.uploadCalls, t2.uploadCalls)
	}
}

func TestTransientGetDriveErrorCannotBypassSameTargetSerialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cat := setupCatalog(t)
	c1, c2 := setupScriptCrawler(t, "crawler-ser-a"), setupScriptCrawler(t, "crawler-ser-b")
	target := &blockingFakeUploadDrive{fakeUploadDrive: newFakeUploadDrive("target-shared", "pikpak", "root"), started: make(chan struct{}, 1), release: make(chan struct{})}
	reg := newFakeRegistry()
	reg.Add(target)
	for _, src := range []*scriptcrawler.Driver{c1, c2} {
		registerCrawler(t, cat, reg, src, map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": target.ID()})
		writeCrawlerVideo(t, cat, src, src.ID()+"-src", ".mp4", []byte("body-"+src.ID()), true)
	}

	var failNextLookup atomic.Bool
	m := New(Config{
		Catalog: cat, Registry: reg,
		GetDrive: func(ctx context.Context, id string) (*catalog.Drive, error) {
			if id == c2.ID() && failNextLookup.Swap(false) {
				return nil, errors.New("transient catalog lookup failure")
			}
			return cat.GetDrive(ctx, id)
		},
	})
	done1, ok := m.StartDrive(ctx, c1.ID())
	if !ok {
		t.Fatal("crawler-ser-a should start")
	}
	<-target.started

	failNextLookup.Store(true)
	if done2, ok2 := m.StartDrive(ctx, c2.ID()); ok2 || done2 != nil {
		t.Fatal("StartDrive admitted c2 despite transient GetDrive error")
	}
	failNextLookup.Store(true)
	if err := m.RunDrive(ctx, c2.ID()); err == nil {
		t.Fatal("RunDrive succeeded despite transient GetDrive error")
	}
	close(target.release)
	if err := <-done1; err != nil {
		t.Fatal(err)
	}
}

func TestUploadDestinationCollisionAndCleanup(t *testing.T) {
	t.Run("collision preserves distinct local video", func(t *testing.T) {
		ctx := context.Background()
		cat := setupCatalog(t)
		src := setupScriptCrawler(t, "crawler-collide")
		target := &reconcilingCollisionDrive{fakeUploadDrive: newFakeUploadDrive("target-col", "quark", "root")}
		reg := newFakeRegistry()
		reg.Add(target)
		registerCrawler(t, cat, reg, src, map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": target.ID()})

		v3Stem := func(raw string) string {
			sum := sha256.Sum256([]byte(raw))
			return "v3~" + hex.EncodeToString(sum[:])
		}
		stem1, stem2 := v3Stem("77071"), v3Stem("108943")
		if desiredUploadName("Clip", stem1, "mp4") != desiredUploadName("Clip", stem2, "mp4") {
			t.Fatalf("expected colliding names for %s and %s", stem1, stem2)
		}
		v1ID := writeCrawlerVideoTitled(t, cat, src, stem2, "Clip", ".mp4", []byte("aaaaaaaaaaaa"), true)
		v2ID := writeCrawlerVideoTitled(t, cat, src, stem1, "Clip", ".mp4", []byte("bbbbbbbbbbbb"), true)
		v2, _ := cat.GetVideo(ctx, v2ID)
		v2Path, _ := src.VideoPath(v2.FileID)

		m := New(Config{Catalog: cat, Registry: reg})
		if err := m.RunDrive(ctx, src.ID()); err == nil {
			t.Fatal("expected same-run collision error")
		}
		if got1, _ := cat.GetVideo(ctx, v1ID); got1.DriveID != target.ID() {
			t.Fatalf("first video did not migrate: %+v", got1)
		}
		if got2, _ := cat.GetVideo(ctx, v2ID); got2.DriveID != src.ID() {
			t.Fatalf("second video must stay local on collision: %+v", got2)
		}
		if data, err := os.ReadFile(v2Path); err != nil || string(data) != "bbbbbbbbbbbb" {
			t.Fatalf("second local file lost: %q %v", data, err)
		}
		target.invalidateExisting(target.RootID() + "/Script Crawlers/" + src.ID())
		if err := m.RunDrive(ctx, src.ID()); err == nil {
			t.Fatal("expected cross-run collision error")
		}
		if data, err := os.ReadFile(v2Path); err != nil || string(data) != "bbbbbbbbbbbb" {
			t.Fatalf("second local file lost on cross-run reconcile: %q %v", data, err)
		}
	})

	t.Run("cleanup removes migrated video and gif thumb", func(t *testing.T) {
		ctx := context.Background()
		cat := setupCatalog(t)
		src := setupScriptCrawler(t, "crawler-gif")
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: scriptcrawler.BuildVideoID(src.ID(), "migrated"), DriveID: "cloud-target", FileID: "remote-1", Title: "Migrated", Size: 4, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
			{ID: scriptcrawler.BuildVideoID(src.ID(), "local"), DriveID: src.ID(), FileID: "local.mp4", Title: "Local", Size: 4, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		} {
			if err := cat.UpsertVideo(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		migratedVideo := filepath.Join(src.VideosDir(), "migrated.mp4")
		migratedGif := filepath.Join(src.ThumbsDir(), "migrated.gif")
		localVideo := filepath.Join(src.VideosDir(), "local.mp4")
		for p, b := range map[string]string{migratedVideo: "done", migratedGif: "GIF89a", localVideo: "keep"} {
			if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		deleted, err := New(Config{Catalog: cat}).cleanupOldLocalVideos(ctx, migrationPlan{source: src})
		if err != nil || deleted != 1 {
			t.Fatalf("deleted=%d err=%v, want 1", deleted, err)
		}
		if _, err := os.Stat(migratedVideo); !os.IsNotExist(err) {
			t.Fatal("migrated video should be deleted")
		}
		if _, err := os.Stat(migratedGif); !os.IsNotExist(err) {
			t.Fatal("migrated gif thumb should be deleted")
		}
		if _, err := os.Stat(localVideo); err != nil {
			t.Fatal("local video should be retained")
		}
	})
}

func TestDesiredUploadNameAndAdapters(t *testing.T) {
	for _, tc := range []struct{ title, sourceID, ext, want string }{
		{"超白大奶律师约炮第一季 (1080p)【高清】", "476fa8bf4b47e672d2fa", "mp4", "超白大奶律师约炮第一季 (1080p)【高清】-e672d2fa.mp4"},
		{"...a/b\\c:d*e?f\"g<h>i|j\x01\x7f...", "short12", ".mp4", "a b c d e f g h i j-short12.mp4"},
		{"  /  ", "123456789", "", "video-23456789.mp4"},
		{"title", "", "webm", "title.webm"},
	} {
		if got := desiredUploadName(tc.title, tc.sourceID, tc.ext); got != tc.want {
			t.Errorf("desiredUploadName(%q,%q,%q) = %q, want %q", tc.title, tc.sourceID, tc.ext, got, tc.want)
		}
	}
	if runes := []rune(sanitizeTitle(strings.Repeat("超", 100))); len(runes) != maxTitleRunes {
		t.Fatalf("truncated rune count = %d, want %d", len(runes), maxTitleRunes)
	}
	if got := extractSourceID("scriptcrawler-some-drive-with-dashes-vk001"); got != "vk001" {
		t.Fatalf("extractSourceID = %q, want vk001", got)
	}

	target, err := adaptUploadTarget(yun139.New(yun139.Config{ID: "mobile", RootID: "target-folder"}))
	if err != nil || target.ID() != "mobile" || target.Kind() != yun139.Kind || target.RootID() != "target-folder" {
		t.Fatalf("yun139 target = %+v, err=%v", target, err)
	}
	if _, ok := target.(existingUploadFinder); !ok {
		t.Fatal("yun139 target missing existingUploadFinder")
	}
	if _, err := adaptUploadTarget(scriptcrawler.New(scriptcrawler.Config{ID: "crawler", RootDir: t.TempDir()})); err == nil {
		t.Fatal("unsupported target accepted")
	}
}
