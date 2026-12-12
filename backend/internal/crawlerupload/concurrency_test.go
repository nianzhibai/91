package crawlerupload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/pikpak"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
)

func TestStartDriveAndRunDriveAllowConcurrentDistinctTargets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cat := setupCatalog(t)
	c1 := setupScriptCrawler(t, "crawler-a")
	c2 := setupScriptCrawler(t, "crawler-b")
	c3 := setupScriptCrawler(t, "crawler-c")

	t1 := &blockingFakeUploadDrive{
		fakeUploadDrive: newFakeUploadDrive("target-1", "pikpak", "root-1"),
		started:         make(chan struct{}, 1),
		release:         make(chan struct{}),
	}
	t2 := &blockingFakeUploadDrive{
		fakeUploadDrive: newFakeUploadDrive("target-2", "quark", "root-2"),
		started:         make(chan struct{}, 1),
		release:         make(chan struct{}),
	}
	reg := newFakeRegistry()
	reg.Add(c1)
	reg.Add(c2)
	reg.Add(c3)
	reg.Add(t1)
	reg.Add(t2)

	seed := func(src *scriptcrawler.Driver, targetID string) {
		if err := cat.UpsertDrive(ctx, &catalog.Drive{
			ID: src.ID(), Kind: scriptcrawler.Kind, Name: src.ID(), RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": targetID},
		}); err != nil {
			t.Fatal(err)
		}
		writeCrawlerVideo(t, cat, src, src.ID()+"-src", ".mp4", []byte("body-"+src.ID()), true)
	}
	seed(c1, t1.ID())
	seed(c2, t2.ID())
	seed(c3, t1.ID())

	m := New(Config{Catalog: cat, Registry: reg})

	// Start crawler-a -> target-1.
	done1, ok1 := m.StartDrive(ctx, c1.ID())
	if !ok1 {
		t.Fatal("crawler-a should be accepted")
	}
	<-t1.started

	// Start crawler-b -> target-2 concurrently while crawler-a is still blocked on target-1!
	done2, ok2 := m.StartDrive(ctx, c2.ID())
	if !ok2 {
		t.Fatal("crawler-b targeting distinct destination target-2 should be accepted concurrently")
	}
	select {
	case <-t2.started:
	case <-time.After(2 * time.Second):
		t.Fatal("crawler-b did not start concurrently on target-2")
	}

	// Start crawler-c -> target-1 must still be rejected as busy because target-1 is occupied.
	if done3, ok3 := m.StartDrive(ctx, c3.ID()); ok3 || done3 != nil {
		t.Fatalf("crawler-c targeting busy target-1 accepted=%v, want false", ok3)
	}

	close(t1.release)
	close(t2.release)
	if err := <-done1; err != nil {
		t.Fatalf("crawler-a upload failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("crawler-b upload failed: %v", err)
	}

	// Now RunDrive on crawler-c should succeed cleanly.
	if err := m.RunDrive(ctx, c3.ID()); err != nil {
		t.Fatalf("crawler-c RunDrive failed: %v", err)
	}
	if t1.uploadCalls != 2 || t2.uploadCalls != 1 {
		t.Fatalf("uploadCalls t1=%d t2=%d, want 2 and 1", t1.uploadCalls, t2.uploadCalls)
	}
}

func TestCleanupOldLocalVideosBatchedAndRemovesGifThumb(t *testing.T) {
	ctx := context.Background()
	cat := setupCatalog(t)
	src := setupScriptCrawler(t, "crawler-gif")
	now := time.Now()

	// Seed a migrated video (owned by another drive) with a .gif thumbnail, plus a local video.
	migratedID := scriptcrawler.BuildVideoID(src.ID(), "migrated")
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: migratedID, DriveID: "cloud-target", FileID: "remote-1", Title: "Migrated",
		Size: 4, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	localID := scriptcrawler.BuildVideoID(src.ID(), "local")
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: localID, DriveID: src.ID(), FileID: "local.mp4", Title: "Local",
		Size: 4, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	migratedVideoPath := filepath.Join(src.VideosDir(), "migrated.mp4")
	migratedGifThumb := filepath.Join(src.ThumbsDir(), "migrated.gif")
	localVideoPath := filepath.Join(src.VideosDir(), "local.mp4")
	if err := os.WriteFile(migratedVideoPath, []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(migratedGifThumb, []byte("GIF89a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localVideoPath, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := New(Config{Catalog: cat})
	deleted, err := m.cleanupOldLocalVideos(ctx, migrationPlan{source: src})
	if err != nil || deleted != 1 {
		t.Fatalf("cleanupOldLocalVideos deleted=%d err=%v, want 1", deleted, err)
	}
	if _, err := os.Stat(migratedVideoPath); !os.IsNotExist(err) {
		t.Fatalf("migrated video should be deleted: %v", err)
	}
	if _, err := os.Stat(migratedGifThumb); !os.IsNotExist(err) {
		t.Fatalf("migrated .gif thumb should be deleted: %v", err)
	}
	if _, err := os.Stat(localVideoPath); err != nil {
		t.Fatalf("local video should be retained: %v", err)
	}
}

func TestDrivesIsCaptchaErrorDetectsPikPakErrorWithoutDirectImport(t *testing.T) {
	err := &pikpak.APIError{ErrorCode: 4002, ErrorMsg: "captcha_invalid"}
	if !drives.IsCaptchaError(err) {
		t.Fatal("drives.IsCaptchaError should detect pikpak captcha error")
	}
	nonCaptcha := &pikpak.APIError{ErrorCode: 500, ErrorMsg: "other"}
	if drives.IsCaptchaError(nonCaptcha) {
		t.Fatal("drives.IsCaptchaError false positive on non-captcha error")
	}
}

func TestUploadDestinationCollisionPreservesDistinctLocalVideo(t *testing.T) {
	ctx := context.Background()
	cat := setupCatalog(t)
	src := setupScriptCrawler(t, "crawler-collide")
	target := &reconcilingCollisionDrive{fakeUploadDrive: newFakeUploadDrive("target-col", "quark", "root")}

	reg := newFakeRegistry()
	reg.Add(src)
	reg.Add(target)
	if err := cat.UpsertDrive(ctx, &catalog.Drive{
		ID: src.ID(), Kind: scriptcrawler.Kind, Name: src.ID(), RootID: "/",
		Credentials: map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": target.ID()},
	}); err != nil {
		t.Fatal(err)
	}

	// Source IDs "77071" and "108943" produce the exact same 8-char SHA-256 suffix ("0cf87dad")
	// in their v3~<sha256> stems, yielding the identical upload filename "Clip-0cf87dad.mp4".
	v3Stem := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return "v3~" + hex.EncodeToString(sum[:])
	}
	stem1, stem2 := v3Stem("77071"), v3Stem("108943")
	if desiredUploadName("Clip", stem1, "mp4") != desiredUploadName("Clip", stem2, "mp4") {
		t.Fatalf("expected colliding upload names for %s and %s", stem1, stem2)
	}
	// Order by ID: sha256("108943") starts with 22ac... < sha256("77071") bf2b...,
	// so first ("108943") uploads first and second ("77071") collides on Clip-0cf87dad.mp4.
	v1 := writeCrawlerVideoWithTitle(t, cat, src, stem2, "Clip", ".mp4", []byte("aaaaaaaaaaaa"))
	v2 := writeCrawlerVideoWithTitle(t, cat, src, stem1, "Clip", ".mp4", []byte("bbbbbbbbbbbb"))
	v2Path, err := src.VideoPath(v2.FileID)
	if err != nil {
		t.Fatal(err)
	}

	m := New(Config{Catalog: cat, Registry: reg})
	// Same-run collision: v1 uploads, v2 must report conflict and preserve its local file.
	if err := m.RunDrive(ctx, src.ID()); err == nil {
		t.Fatal("expected collision conflict error for second video")
	}
	got1, err := cat.GetVideo(ctx, v1.ID)
	if err != nil || got1.DriveID != target.ID() {
		t.Fatalf("first video should migrate cleanly: %+v err=%v", got1, err)
	}
	got2, err := cat.GetVideo(ctx, v2.ID)
	if err != nil || got2.DriveID != src.ID() {
		t.Fatalf("second distinct video must stay local on collision, got drive=%q err=%v", got2.DriveID, err)
	}
	if data, err := os.ReadFile(v2Path); err != nil || string(data) != "bbbbbbbbbbbb" {
		t.Fatalf("second video local copy was lost/corrupted: data=%q err=%v", string(data), err)
	}

	// Cross-run collision: a second sweep listing the target directory must STILL not alias v2 onto v1's remote file.
	target.invalidateExisting(target.RootID() + "/Script Crawlers/" + src.ID())
	if err := m.RunDrive(ctx, src.ID()); err == nil {
		t.Fatal("expected cross-run collision conflict error for second video")
	}
	if data, err := os.ReadFile(v2Path); err != nil || string(data) != "bbbbbbbbbbbb" {
		t.Fatalf("second video local copy lost on cross-run reconcile: data=%q err=%v", string(data), err)
	}
}

func TestTransientGetDriveErrorCannotBypassSameTargetSerialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cat := setupCatalog(t)
	c1 := setupScriptCrawler(t, "crawler-ser-a")
	c2 := setupScriptCrawler(t, "crawler-ser-b")
	target := &blockingFakeUploadDrive{
		fakeUploadDrive: newFakeUploadDrive("target-shared", "pikpak", "root"),
		started:         make(chan struct{}, 1),
		release:         make(chan struct{}),
	}
	reg := newFakeRegistry()
	reg.Add(c1)
	reg.Add(c2)
	reg.Add(target)

	for _, src := range []*scriptcrawler.Driver{c1, c2} {
		if err := cat.UpsertDrive(ctx, &catalog.Drive{
			ID: src.ID(), Kind: scriptcrawler.Kind, Name: src.ID(), RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/a.py", "upload_drive_id": target.ID()},
		}); err != nil {
			t.Fatal(err)
		}
		writeCrawlerVideo(t, cat, src, src.ID()+"-src", ".mp4", []byte("body-"+src.ID()), true)
	}

	var failNextLookup atomic.Bool
	m := New(Config{
		Catalog:  cat,
		Registry: reg,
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

	// Transient GetDrive error during StartDrive(c2) must reject instead of admitting concurrently.
	failNextLookup.Store(true)
	if done2, ok2 := m.StartDrive(ctx, c2.ID()); ok2 || done2 != nil {
		t.Fatalf("StartDrive admitted c2 despite transient GetDrive error")
	}
	// Transient GetDrive error during RunDrive(c2) must return error instead of bypassing target lock.
	failNextLookup.Store(true)
	if err := m.RunDrive(ctx, c2.ID()); err == nil {
		t.Fatal("RunDrive succeeded despite transient GetDrive error")
	}

	close(target.release)
	if err := <-done1; err != nil {
		t.Fatalf("crawler-ser-a failed: %v", err)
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

func writeCrawlerVideoWithTitle(t *testing.T, cat *catalog.Catalog, src *scriptcrawler.Driver, sourceID, title, ext string, body []byte) *catalog.Video {
	t.Helper()
	ctx := context.Background()
	fileID := sourceID + ext
	videoPath, err := src.VideoPath(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(videoPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	sum := sha256.Sum256(body)
	v := &catalog.Video{
		ID:                scriptcrawler.BuildVideoID(src.ID(), sourceID),
		DriveID:           src.ID(),
		FileID:            fileID,
		FileName:          fileID,
		Title:             title,
		Size:              int64(len(body)),
		Ext:               "mp4",
		SampledSHA256:     "s2:" + hex.EncodeToString(sum[:]),
		FingerprintStatus: "ready",
		PreviewStatus:     "ready",
		PublishedAt:       now,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := cat.UpsertVideo(ctx, v); err != nil {
		t.Fatal(err)
	}
	return v
}
