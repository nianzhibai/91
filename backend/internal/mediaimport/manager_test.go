package mediaimport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestDiskClaimAccounting(t *testing.T) {
	dir := t.TempDir()
	first, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	second, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()

	const avail, reserve = 100, 10
	if !first.Admit(avail, 30, reserve) || !first.Admit(avail, 60, reserve) {
		t.Fatal("initial or refined admit failed")
	}
	if first.Admit(avail, 91, reserve) {
		t.Fatal("oversized re-admit must fail")
	}
	if second.Admit(avail, 40, reserve) || !second.Admit(avail, 30, reserve) {
		t.Fatal("second claim did not respect first claim's replaced 60 pending")
	}
	if !first.Fits(avail, 60, reserve) || first.Fits(avail, 61, reserve) {
		t.Fatal("Fits must subtract only other claims' pending bytes")
	}
	first.SetPending(20)
	if !second.Fits(avail-40, 30, reserve) {
		t.Fatal("SetPending double-counted written bytes")
	}
	first.SetPending(-10)
	if !second.Fits(avail-60, 30, reserve) {
		t.Fatal("negative SetPending must clamp to zero")
	}
	first.Admit(avail, 60, reserve)
	first.Wrote(60)
	if !second.Fits(avail-60, 30, reserve) {
		t.Fatal("Wrote double-counted bytes")
	}
	second.Release()
	if !first.Fits(avail, 90, reserve) {
		t.Fatal("released claim still counted")
	}

	// Separate filesystem devices do not interfere.
	devA, devB := &DiskClaim{device: "a"}, &DiskClaim{device: "b"}
	disk.mu.Lock()
	disk.claims[devA] = struct{}{}
	disk.claims[devB] = struct{}{}
	disk.mu.Unlock()
	defer devA.Release()
	defer devB.Release()
	if !devA.Admit(100, 90, 10) || !devB.Admit(100, 90, 10) {
		t.Fatal("claims on separate devices interfered")
	}

	// Nil claim checks plain reserve safely.
	var nilClaim *DiskClaim
	if !nilClaim.Admit(100, 90, 10) || nilClaim.Fits(100, 91, 10) || nilClaim.Fits(5, 0, 10) {
		t.Fatal("nil claim reserve check failed")
	}
	nilClaim.SetPending(10)
	nilClaim.Wrote(1)
	nilClaim.Release()
}

func TestFormatAndTitleResolution(t *testing.T) {
	for _, tc := range []struct{ format, ct, finalURL, want string }{
		{"avi", "", "https://cdn.example/a.bin", ".avi"},
		{"matroska,webm", "", "https://cdn.example/a.mkv", ".mkv"},
		{"matroska,webm", "video/webm", "", ".webm"},
		{"mov,mp4,m4a,3gp,3g2,mj2", "", "https://cdn.example/a.mov", ".mov"},
		{"mov,mp4,m4a,3gp,3g2,mj2", "video/mp4", "", ".mp4"},
	} {
		got, err := supportedExtension(mediaInfo{FormatName: tc.format, VideoCodecs: []string{"h264"}}, downloadMetadata{ContentType: tc.ct, FinalURL: mustURL(t, tc.finalURL)})
		if err != nil || got != tc.want {
			t.Fatalf("supportedExtension(%s) = %q, %v; want %q", tc.format, got, err, tc.want)
		}
	}
	if _, err := supportedExtension(mediaInfo{FormatName: "mpegts", VideoCodecs: []string{"h264"}}, downloadMetadata{}); err == nil {
		t.Fatal("unsupported format accepted")
	}

	meta := downloadMetadata{
		ContentDisposition: `attachment; filename="disposition-name.mp4"`,
		FinalURL:           mustURL(t, "https://cdn.example/final-name.mp4?token=secret"),
		OriginalURL:        mustURL(t, "https://origin.example/original-name.mp4?token=secret"),
	}
	if title, err := resolveTitle(&catalog.RemoteUploadJob{RequestedTitle: "explicit-name"}, meta, ".mp4"); err != nil || title != "explicit-name" {
		t.Fatalf("explicit title = %q err=%v", title, err)
	}
	if title, err := resolveTitle(&catalog.RemoteUploadJob{}, meta, ".mp4"); err != nil || title != "disposition-name" {
		t.Fatalf("disposition title = %q err=%v", title, err)
	}
	meta.ContentDisposition = ""
	if title, err := resolveTitle(&catalog.RemoteUploadJob{}, meta, ".mp4"); err != nil || title != "final-name" {
		t.Fatalf("final URL title = %q err=%v", title, err)
	}
}

func TestManagerDownloadsValidatesAndFinalizesVideo(t *testing.T) {
	uploaded := make(chan *catalog.Video, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Disposition", `attachment; filename="remote-clip.mp4"`)
		_, _ = w.Write([]byte("downloaded-video-bytes"))
	}))
	defer server.Close()

	manager, cat, uploadDir := newTestManager(t, Config{OnVideoUploaded: func(v *catalog.Video) { uploaded <- v }})
	if _, err := cat.CreateTagAndClassify(context.Background(), "tag1", "user"); err != nil {
		t.Fatal(err)
	}
	manager.client = server.Client()
	startTestManager(t, manager)

	job, err := manager.Create(context.Background(), CreateInput{URL: server.URL + "/asset?signature=private-token", Tags: []string{"tag1"}})
	if err != nil {
		t.Fatal(err)
	}
	completed := waitForRemoteJob(t, cat, job.ID, catalog.RemoteUploadCompleted)
	if completed.SourceURL != "" || completed.ResolvedTitle != "remote-clip" ||
		completed.BytesDownloaded != int64(len("downloaded-video-bytes")) || completed.TotalBytes != completed.BytesDownloaded {
		t.Fatalf("completed job = %#v", completed)
	}
	video, err := cat.GetVideo(context.Background(), completed.CompletedVideoID)
	if err != nil || video.Title != "remote-clip" || video.Ext != "mp4" || len(video.Tags) != 1 || video.Tags[0] != "tag1" {
		t.Fatalf("video = %#v err=%v", video, err)
	}
	if body, err := os.ReadFile(filepath.Join(uploadDir, video.FileID)); err != nil || string(body) != "downloaded-video-bytes" {
		t.Fatalf("final body = %q err=%v", body, err)
	}
	select {
	case cb := <-uploaded:
		if cb.ID != video.ID {
			t.Fatalf("callback video = %#v", cb)
		}
	case <-time.After(time.Second):
		t.Fatal("OnVideoUploaded not called")
	}
	assertNoRemoteParts(t, uploadDir)
}

func TestManagerRunsOneFIFORequestAtATime(t *testing.T) {
	var active, maximum atomic.Int32
	firstStarted, releaseFirst := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for prev := maximum.Load(); cur > prev && !maximum.CompareAndSwap(prev, cur); prev = maximum.Load() {
		}
		defer active.Add(-1)
		if strings.Contains(r.URL.Path, "first") {
			firstStarted <- struct{}{}
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("video"))
	}))
	defer server.Close()

	manager, cat, _ := newTestManager(t, Config{})
	manager.client = server.Client()
	startTestManager(t, manager)
	first, err := manager.Create(context.Background(), CreateInput{URL: server.URL + "/first.mp4", Title: "first"})
	if err != nil {
		t.Fatal(err)
	}
	<-firstStarted
	second, err := manager.Create(context.Background(), CreateInput{URL: server.URL + "/second.mp4", Title: "second"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	close(releaseFirst)
	waitForRemoteJob(t, cat, first.ID, catalog.RemoteUploadCompleted)
	waitForRemoteJob(t, cat, second.ID, catalog.RemoteUploadCompleted)
	if maximum.Load() != 1 {
		t.Fatalf("max concurrent downloads = %d, want 1", maximum.Load())
	}
}

func TestManagerCancellationAndSafetyFailures(t *testing.T) {
	t.Run("cancel_aborts_and_cleans_part", func(t *testing.T) {
		srv, started := newBlockingVideoServer(t)
		manager, cat, uploadDir := newTestManager(t, Config{IdleTimeout: 5 * time.Second})
		manager.client = srv.Client()
		startTestManager(t, manager)
		job, err := manager.Create(context.Background(), CreateInput{URL: srv.URL + "/slow.mp4?token=secret", Title: "slow"})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		if _, err := manager.Cancel(context.Background(), job.ID); err != nil {
			t.Fatal(err)
		}
		canceled := waitForRemoteJob(t, cat, job.ID, catalog.RemoteUploadCanceled)
		if canceled.SourceURL != "" || canceled.CanCancel() {
			t.Fatalf("canceled job = %#v", canceled)
		}
		assertNoRemoteParts(t, uploadDir)
	})

	t.Run("disk_reserve_failure_cleans_part", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("video-data"))
		}))
		defer srv.Close()
		manager, cat, uploadDir := newTestManager(t, Config{})
		manager.client = srv.Client()
		manager.availableBytes = func(string) (int64, error) { return manager.diskReserve, nil }
		startTestManager(t, manager)
		job, err := manager.Create(context.Background(), CreateInput{URL: srv.URL + "/video.mp4", Title: "disk-full"})
		if err != nil {
			t.Fatal(err)
		}
		failed := waitForRemoteJob(t, cat, job.ID, catalog.RemoteUploadFailed)
		if failed.ErrorMessage == "" || failed.SourceURL != "" {
			t.Fatalf("failed job = %#v", failed)
		}
		assertNoRemoteParts(t, uploadDir)
	})

	t.Run("idle_timeout_redacts_url", func(t *testing.T) {
		srv, _ := newBlockingVideoServer(t)
		manager, cat, _ := newTestManager(t, Config{IdleTimeout: 40 * time.Millisecond})
		manager.client = srv.Client()
		startTestManager(t, manager)
		job, err := manager.Create(context.Background(), CreateInput{URL: srv.URL + "/idle.mp4?token=should-never-appear", Title: "idle"})
		if err != nil {
			t.Fatal(err)
		}
		failed := waitForRemoteJob(t, cat, job.ID, catalog.RemoteUploadFailed)
		if failed.ErrorMessage == "" || strings.Contains(failed.ErrorMessage, "should-never-appear") || failed.SourceURL != "" {
			t.Fatalf("idle failure = %#v", failed)
		}
	})
}

func TestManagerRestartAndShutdownRecovery(t *testing.T) {
	t.Run("startup_removes_stale_part_and_restarts_interrupted_job", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("fresh-download"))
		}))
		defer srv.Close()
		manager, cat, uploadDir := newTestManager(t, Config{})
		manager.client = srv.Client()
		ctx := context.Background()
		job, err := cat.CreateRemoteUploadJob(ctx, "remote-recovery", srv.URL+"/recovery.mp4", "public.example/recovery.mp4", "recovered", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cat.ClaimNextRemoteUploadJob(ctx); err != nil {
			t.Fatal(err)
		}
		oldPart := ".remote-recovery-old.part"
		_ = os.WriteFile(filepath.Join(uploadDir, oldPart), []byte("stale"), 0o644)
		_ = cat.SetRemoteUploadTempFile(ctx, job.ID, oldPart)

		startTestManager(t, manager)
		completed := waitForRemoteJob(t, cat, job.ID, catalog.RemoteUploadCompleted)
		if _, err := os.Stat(filepath.Join(uploadDir, oldPart)); !os.IsNotExist(err) {
			t.Fatalf("old part remains: %v", err)
		}
		video, _ := cat.GetVideo(ctx, completed.CompletedVideoID)
		if body, _ := os.ReadFile(filepath.Join(uploadDir, video.FileID)); string(body) != "fresh-download" {
			t.Fatalf("recovered body = %q", body)
		}
	})

	t.Run("shutdown_requeues_running_job_from_byte_zero", func(t *testing.T) {
		srv, started := newBlockingVideoServer(t)
		manager, cat, uploadDir := newTestManager(t, Config{IdleTimeout: 5 * time.Second})
		manager.client = srv.Client()
		if err := manager.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		job, err := manager.Create(context.Background(), CreateInput{URL: srv.URL + "/restart.mp4?token=db-only", Title: "restart"})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		shutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := manager.Shutdown(shutCtx); err != nil {
			t.Fatal(err)
		}
		requeued, err := cat.GetRemoteUploadJob(context.Background(), job.ID)
		if err != nil || requeued.State != catalog.RemoteUploadQueued || requeued.BytesDownloaded != 0 || requeued.SourceURL == "" || !requeued.StartedAt.IsZero() {
			t.Fatalf("requeued = %#v err=%v", requeued, err)
		}
		assertNoRemoteParts(t, uploadDir)
	})
}

func newBlockingVideoServer(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, started
}

func newTestManager(t *testing.T, cfg Config) (*Manager, *catalog.Catalog, string) {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	uploadDir := t.TempDir()
	cfg.Catalog = cat
	cfg.UploadDir = uploadDir
	manager, err := New(cfg)
	if err != nil {
		cat.Close()
		t.Fatal(err)
	}
	manager.validateURL = func(_ context.Context, raw string) (*url.URL, error) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, validationError("invalid test URL")
		}
		if err := validateURLShape(u); err != nil {
			return nil, err
		}
		u.Fragment = ""
		return u, nil
	}
	manager.availableBytes = func(string) (int64, error) { return 1 << 40, nil }
	manager.probeFile = func(context.Context, string, string) (mediaInfo, error) {
		return mediaInfo{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", VideoCodecs: []string{"h264"}}, nil
	}
	t.Cleanup(func() { _ = cat.Close() })
	return manager, cat, uploadDir
}

func startTestManager(t *testing.T, manager *Manager) {
	t.Helper()
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = manager.Shutdown(ctx)
	})
}

func waitForRemoteJob(t *testing.T, cat *catalog.Catalog, id, state string) *catalog.RemoteUploadJob {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if job, err := cat.GetRemoteUploadJob(context.Background(), id); err == nil && job.State == state {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	job, err := cat.GetRemoteUploadJob(context.Background(), id)
	t.Fatalf("job %s did not reach %s: job=%#v err=%v", id, state, job, err)
	return nil
}

func assertNoRemoteParts(t *testing.T, uploadDir string) {
	t.Helper()
	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".remote-") && strings.HasSuffix(entry.Name(), ".part") {
			t.Fatalf("stale part file: %s", entry.Name())
		}
	}
}
