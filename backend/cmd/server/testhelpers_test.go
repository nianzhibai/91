package main

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
	"github.com/nianzhibai/91/backend/internal/preview"
	"github.com/nianzhibai/91/backend/internal/tasklimit"
)

func openTestCatalog(t *testing.T) (*catalog.Catalog, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat, dbPath
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertPathExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Stat(path)
	if want && err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
	if !want && !os.IsNotExist(err) {
		t.Fatalf("expected %s not to exist: %v", path, err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func writeSolidJPEG(t *testing.T, path string, c color.RGBA) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
}

func seedGenerationDrive(t *testing.T, cat *catalog.Catalog, driveID string) {
	t.Helper()
	if err := cat.UpsertDrive(context.Background(), &catalog.Drive{
		ID: driveID, Kind: "fake", Name: driveID, RootID: "0",
	}); err != nil {
		t.Fatalf("seed drive: %v", err)
	}
}

func markMediaDone(t *testing.T, cat *catalog.Catalog, ids ...string) {
	t.Helper()
	for _, id := range ids {
		video, err := cat.GetVideo(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := cat.CompleteMediaForSource(context.Background(), video, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func assertBudgetAvailable(t *testing.T, limiter *tasklimit.Limiter, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for i := 0; i < count; i++ {
		release, err := limiter.Acquire(ctx, "test")
		if err != nil {
			t.Fatalf("acquire %d/%d: %v", i+1, count, err)
		}
		defer release()
	}
	blocked, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if release, err := limiter.Acquire(blocked, "test"); err == nil {
		release()
		t.Fatal("drive budget exceeded")
	}
}

func startTestGeneration(t *testing.T, ctx context.Context, app *App, drv drives.Drive, media preview.MediaGenerator, thumbnails preview.ThumbnailGenerator) *generation.Runner {
	t.Helper()
	runner := app.newDriveGenerationRunner(drv, media, thumbnails, false)
	app.registerDriveGeneration(ctx, drv.ID(), runner)
	return runner
}

func startPausedTestGeneration(t *testing.T, ctx context.Context, app *App, drv drives.Drive, media preview.MediaGenerator, thumbnails preview.ThumbnailGenerator) *generation.Runner {
	t.Helper()
	runner := app.newDriveGenerationRunner(drv, media, thumbnails, true)
	app.registerDriveGeneration(ctx, drv.ID(), runner)
	return runner
}

func waitGenerationIdle(t *testing.T, app *App, driveID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.waitDriveGenerationIdle(ctx, driveID); err != nil {
		status := generation.Status{}
		if runner := app.generationRunner(driveID); runner != nil {
			status = runner.Status()
		}
		t.Fatalf("drive %s generation did not become idle: %v (status %+v)", driveID, err, status)
	}
}

func startLoginRestartServer(t *testing.T, configPath string) func() {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	command := exec.Command(os.Args[0], "-test.run=^TestServerRestartClearsLoginProtection$")
	command.Dir = filepath.Dir(configPath)
	command.Env = append(os.Environ(), "VIDEO_TEST_LOGIN_RESTART=1", "VIDEO_CONFIG="+configPath)
	command.Stdout = logFile
	command.Stderr = logFile
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = command.Wait()
		close(done)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = command.Process.Signal(os.Interrupt)
			select {
			case <-done:
				if waitErr != nil {
					logs, _ := os.ReadFile(logPath)
					t.Errorf("server exit: %v\n%s", waitErr, logs)
				}
			case <-time.After(15 * time.Second):
				_ = command.Process.Kill()
				<-done
				t.Error("server did not stop after interrupt")
			}
		})
	}
	t.Cleanup(stop)
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		logs, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(logs), "91 backend listening on") {
			return stop
		}
		select {
		case <-done:
			t.Fatalf("server exited before listening: %v\n%s", waitErr, logs)
		case <-deadline.C:
			t.Fatalf("server did not start\n%s", logs)
		case <-ticker.C:
		}
	}
}

type serverFakeTeaserGenerator struct {
	mu     sync.Mutex
	events []string
}

func (g *serverFakeTeaserGenerator) record(event string) {
	g.mu.Lock()
	g.events = append(g.events, event)
	g.mu.Unlock()
}

func (g *serverFakeTeaserGenerator) Events() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.events...)
}

func (g *serverFakeTeaserGenerator) Probe(context.Context, *drives.StreamLink) (float64, error) {
	return 30, nil
}

func (g *serverFakeTeaserGenerator) Generate(_ context.Context, _ *drives.StreamLink, _ float64, request preview.MediaRequest) (preview.Media, error) {
	if !request.Teaser {
		g.record("media")
		return preview.Media{}, nil
	}
	g.record("preview")
	return preview.Media{TeaserPath: "/tmp/source-teaser.mp4"}, nil
}

func (g *serverFakeTeaserGenerator) MoveThumbnailToLocal(path string, _ string) (string, error) {
	return path, nil
}

func (g *serverFakeTeaserGenerator) MoveToLocal(_ string, videoID string) (string, error) {
	g.mu.Lock()
	if len(g.events) > 0 && g.events[len(g.events)-1] == "preview" {
		g.events[len(g.events)-1] = "preview:" + videoID
	}
	g.mu.Unlock()
	return "/tmp/" + videoID + ".mp4", nil
}

func (g *serverFakeTeaserGenerator) GenerateThumbnail(_ context.Context, _ *drives.StreamLink, videoID string, _ float64) (string, error) {
	g.record("thumb:" + videoID)
	return "/tmp/" + videoID + ".jpg", nil
}

type serverBlockingProbeGenerator struct {
	started chan string
	release chan struct{}
}

func (g *serverBlockingProbeGenerator) Probe(ctx context.Context, link *drives.StreamLink) (float64, error) {
	g.started <- link.URL
	select {
	case <-g.release:
		return 0, errors.New("probe failed")
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (g *serverBlockingProbeGenerator) GenerateThumbnail(context.Context, *drives.StreamLink, string, float64) (string, error) {
	return "", errors.New("unexpected thumbnail generation")
}

type serverObservingMediaGenerator struct {
	serverFakeTeaserGenerator
	onGenerate func()
}

func (g *serverObservingMediaGenerator) Generate(ctx context.Context, link *drives.StreamLink, duration float64, request preview.MediaRequest) (preview.Media, error) {
	if g.onGenerate != nil {
		g.onGenerate()
	}
	return g.serverFakeTeaserGenerator.Generate(ctx, link, duration, request)
}

type gatedStreamDrive struct {
	drives.Drive
	open <-chan struct{}
}

func (d gatedStreamDrive) StreamURL(ctx context.Context, fileID string) (*drives.StreamLink, error) {
	select {
	case <-d.open:
		return d.Drive.StreamURL(ctx, fileID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type serverFakeDrive struct{}

func (d *serverFakeDrive) Kind() string                                         { return "fake" }
func (d *serverFakeDrive) ID() string                                           { return "drive-id" }
func (d *serverFakeDrive) Init(context.Context) error                           { return nil }
func (d *serverFakeDrive) List(context.Context, string) ([]drives.Entry, error) { return nil, nil }
func (d *serverFakeDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *serverFakeDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *serverFakeDrive) EnsureDir(context.Context, string) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *serverFakeDrive) RootID() string { return "root" }
func (d *serverFakeDrive) StreamURL(context.Context, string) (*drives.StreamLink, error) {
	return &drives.StreamLink{URL: "https://video.example/clip.mp4"}, nil
}

type serverFakeKindDrive struct {
	serverFakeDrive
	id   string
	kind string
}

func (d *serverFakeKindDrive) Kind() string { return d.kind }
func (d *serverFakeKindDrive) ID() string   { return d.id }

type serverListResultDrive struct {
	serverFakeDrive
	entries []drives.Entry
	err     error
}

func (d *serverListResultDrive) List(context.Context, string) ([]drives.Entry, error) {
	return d.entries, d.err
}

type serverTreeScanDrive struct {
	serverFakeDrive
	id         string
	entries    map[string][]drives.Entry
	listErrors map[string]error
	listCalls  map[string]int
	listOrder  []string
}

func (d *serverTreeScanDrive) ID() string { return d.id }
func (d *serverTreeScanDrive) List(_ context.Context, dirID string) ([]drives.Entry, error) {
	d.listOrder = append(d.listOrder, dirID)
	if d.listCalls != nil {
		d.listCalls[dirID]++
	}
	if err := d.listErrors[dirID]; err != nil {
		return nil, err
	}
	return d.entries[dirID], nil
}

type serverRemovableFakeDrive struct {
	serverFakeDrive
	id            string
	removedFileID string
}

func (d *serverRemovableFakeDrive) Kind() string { return "fake-removable" }
func (d *serverRemovableFakeDrive) ID() string   { return d.id }
func (d *serverRemovableFakeDrive) Remove(ctx context.Context, fileID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.removedFileID = fileID
	return nil
}

type serverSourceRemovableFakeDrive struct {
	serverFakeDrive
	id                   string
	removedSource        drives.SourceFile
	fallbackRemoveCalled bool
}

func (d *serverSourceRemovableFakeDrive) Kind() string { return "fake-source-removable" }
func (d *serverSourceRemovableFakeDrive) ID() string   { return d.id }
func (d *serverSourceRemovableFakeDrive) RemoveSource(ctx context.Context, source drives.SourceFile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.removedSource = source
	return nil
}
func (d *serverSourceRemovableFakeDrive) Remove(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.fallbackRemoveCalled = true
	return nil
}

type serverFakeCrawlerUploadRunner struct {
	called      atomic.Int32
	rejectStart atomic.Bool
	mu          sync.Mutex
	driveIDs    []string
}

func (r *serverFakeCrawlerUploadRunner) RunOnce(context.Context) error { r.called.Add(1); return nil }
func (r *serverFakeCrawlerUploadRunner) RunDrive(ctx context.Context, driveID string) error {
	return r.RunDrives(ctx, []string{driveID})
}
func (r *serverFakeCrawlerUploadRunner) RunDrives(_ context.Context, driveIDs []string) error {
	r.called.Add(1)
	r.mu.Lock()
	r.driveIDs = append(r.driveIDs, driveIDs...)
	r.mu.Unlock()
	return nil
}
func (r *serverFakeCrawlerUploadRunner) StartDrive(_ context.Context, driveID string) (<-chan error, bool) {
	if r.rejectStart.Load() {
		return nil, false
	}
	r.called.Add(1)
	r.mu.Lock()
	r.driveIDs = append(r.driveIDs, driveID)
	r.mu.Unlock()
	done := make(chan error, 1)
	done <- nil
	close(done)
	return done, true
}
func (r *serverFakeCrawlerUploadRunner) lastDriveID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.driveIDs) == 0 {
		return ""
	}
	return r.driveIDs[len(r.driveIDs)-1]
}

type serverBlockingListDrive struct {
	serverFakeDrive
	id      string
	started chan string
	release chan struct{}
}

func (d *serverBlockingListDrive) ID() string { return d.id }
func (d *serverBlockingListDrive) List(ctx context.Context, _ string) ([]drives.Entry, error) {
	if d.started != nil {
		select {
		case d.started <- d.id:
		default:
		}
	}
	select {
	case <-d.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type serverFingerprintFakeDrive struct {
	serverFakeDrive
	path string
}

func (d *serverFingerprintFakeDrive) StreamURL(context.Context, string) (*drives.StreamLink, error) {
	return &drives.StreamLink{URL: d.path}, nil
}

type serverScanFingerprintFakeDrive struct {
	serverFingerprintFakeDrive
	entries []drives.Entry
}

func (d *serverScanFingerprintFakeDrive) List(context.Context, string) ([]drives.Entry, error) {
	return d.entries, nil
}

type serverLocalUploadFakeDrive struct{ serverFakeDrive }

func (d *serverLocalUploadFakeDrive) ID() string { return "local-upload" }

type serverRestorableLocalUploadDrive struct {
	serverFakeDrive
	mu            sync.Mutex
	entry         *drives.Entry
	statCalls     int
	removeCalls   int
	removeStarted chan struct{}
	allowRemove   <-chan struct{}
}

func (d *serverRestorableLocalUploadDrive) ID() string { return "local-upload" }
func (d *serverRestorableLocalUploadDrive) Stat(context.Context, string) (*drives.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statCalls++
	if d.entry == nil {
		return nil, os.ErrNotExist
	}
	copied := *d.entry
	return &copied, nil
}
func (d *serverRestorableLocalUploadDrive) Remove(ctx context.Context, _ string) error {
	d.mu.Lock()
	d.removeCalls++
	removeStarted := d.removeStarted
	allowRemove := d.allowRemove
	d.mu.Unlock()
	if removeStarted != nil {
		select {
		case removeStarted <- struct{}{}:
		default:
		}
	}
	if allowRemove != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-allowRemove:
		}
	}
	d.mu.Lock()
	d.entry = nil
	d.mu.Unlock()
	return nil
}
