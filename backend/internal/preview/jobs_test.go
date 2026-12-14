package preview

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/tasklimit"
)

func seedPreviewTestVideo(t *testing.T, id string) (*catalog.Catalog, *catalog.Video) {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	now := time.Now()
	v := &catalog.Video{ID: id, DriveID: "drive-id", FileID: "file-id", Title: "Clip", Size: 1000, PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now}
	if err := cat.UpsertVideo(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	stored, err := cat.GetVideo(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return cat, stored
}

func testMediaSignature() *mediasig.Signature {
	return &mediasig.Signature{Duration: 90 * time.Second, Frames: []mediasig.Frame{{At: 13 * time.Second, Hash: 7, Informative: true}}}
}

type fakeThumbGenerator struct {
	probeCalls, generateCalls int
	probeDuration             float64
	probeErr, generateErr     error
	generateErrs              []error
	thumbnailURLs             []string
}

func (g *fakeThumbGenerator) Probe(context.Context, *drives.StreamLink) (float64, error) {
	g.probeCalls++
	return g.probeDuration, g.probeErr
}
func (g *fakeThumbGenerator) GenerateThumbnail(_ context.Context, link *drives.StreamLink, videoID string, _ float64) (string, error) {
	g.generateCalls++
	if link != nil {
		g.thumbnailURLs = append(g.thumbnailURLs, link.URL)
	}
	if len(g.generateErrs) > 0 {
		err := g.generateErrs[0]
		g.generateErrs = g.generateErrs[1:]
		if err != nil {
			return "", err
		}
	}
	if g.generateErr != nil {
		return "", g.generateErr
	}
	return "/tmp/" + videoID + ".jpg", nil
}

type fakeTeaserGenerator struct {
	localPath        string
	generateErr      error
	generateErrs     []error
	generateCalls    int
	generatedURLs    []string
	signature        *mediasig.Signature
	partialSignature bool
	thumbnailPath    string
	requests         []MediaRequest
}

func (g *fakeTeaserGenerator) Probe(context.Context, *drives.StreamLink) (float64, error) {
	return 0, nil
}
func (g *fakeTeaserGenerator) Generate(_ context.Context, link *drives.StreamLink, _ float64, req MediaRequest) (Media, error) {
	g.generateCalls++
	g.requests = append(g.requests, req)
	if link != nil {
		g.generatedURLs = append(g.generatedURLs, link.URL)
	}
	if len(g.generateErrs) > 0 {
		err := g.generateErrs[0]
		g.generateErrs = g.generateErrs[1:]
		if err != nil {
			return Media{}, err
		}
	}
	if g.generateErr != nil {
		return Media{}, g.generateErr
	}
	m := Media{Signature: g.signature, SignatureComplete: g.signature != nil && !g.partialSignature}
	if req.Teaser {
		m.TeaserPath = "/tmp/source-teaser.mp4"
	}
	if req.Thumbnail && g.thumbnailPath != "" {
		m.ThumbnailPath = g.thumbnailPath
	}
	return m, nil
}
func (g *fakeTeaserGenerator) GenerateWithLinkRefresh(ctx context.Context, first *drives.StreamLink, dur float64, req MediaRequest, _ func(context.Context) (*drives.StreamLink, error)) (Media, error) {
	return g.Generate(ctx, first, dur, req)
}
func (g *fakeTeaserGenerator) MoveThumbnailToLocal(path, _ string) (string, error) { return path, nil }
func (g *fakeTeaserGenerator) MoveToLocal(_, videoID string) (string, error) {
	if g.localPath != "" {
		return g.localPath, nil
	}
	return "/tmp/" + videoID + ".mp4", nil
}

type previewFakeDrive struct {
	kind                        string
	streamCalls                 int
	streamErr                   error
	ensureDirCalls, uploadCalls int
}

func (d *previewFakeDrive) Kind() string {
	if d.kind != "" {
		return d.kind
	}
	return "fake"
}
func (d *previewFakeDrive) ID() string                                           { return "drive-id" }
func (d *previewFakeDrive) Init(context.Context) error                           { return nil }
func (d *previewFakeDrive) List(context.Context, string) ([]drives.Entry, error) { return nil, nil }
func (d *previewFakeDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *previewFakeDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	d.uploadCalls++
	return "", drives.ErrNotSupported
}
func (d *previewFakeDrive) EnsureDir(context.Context, string) (string, error) {
	d.ensureDirCalls++
	return "", drives.ErrNotSupported
}
func (d *previewFakeDrive) RootID() string { return "root" }
func (d *previewFakeDrive) StreamURL(_ context.Context, _ string) (*drives.StreamLink, error) {
	d.streamCalls++
	if d.streamErr != nil {
		return nil, d.streamErr
	}
	return &drives.StreamLink{URL: "https://video.example/clip.mp4"}, nil
}

type generationPreviewDrive struct {
	*previewFakeDrive
	generationErrs      []error
	generationRefreshes []bool
	preferOriginal      bool
}

func (d *generationPreviewDrive) PreferOriginalForGeneration() bool { return d.preferOriginal }
func (d *generationPreviewDrive) GenerationSource(_ context.Context, _ string, refresh bool) (*drives.GenerationSource, error) {
	d.generationRefreshes = append(d.generationRefreshes, refresh)
	if len(d.generationErrs) > 0 {
		err := d.generationErrs[0]
		d.generationErrs = d.generationErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	name := "initial"
	if refresh {
		name = "refreshed"
	}
	return &drives.GenerationSource{Protocol: "file", Link: &drives.StreamLink{URL: "https://hls.example/" + name + ".m3u8"}, RefreshStatuses: []int{403}}, nil
}

func TestThumbnailJobAndDurationBackfillLifecycle(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-1")
	gen := &fakeThumbGenerator{probeDuration: 42}
	worker := NewThumbnailJob(gen, cat, &previewFakeDrive{})
	if worker.Run(ctx, video) != generation.StepSettled {
		t.Fatal("thumbnail run did not settle")
	}
	got, _ := cat.GetVideo(ctx, video.ID)
	if got.ThumbnailURL == "" || got.DurationSeconds != 42 || got.PreviewStatus != "pending" {
		t.Fatalf("after thumb = %+v", got)
	}

	// Duration backfill failure leaves existing cover intact; subsecond duration rounds up to 1; failed thumbnail is not retried.
	cat2, v2 := seedPreviewTestVideo(t, "dur-1")
	v2.ThumbnailURL = "/p/thumb/dur-1"
	_ = cat2.UpsertVideo(ctx, v2)
	gen2 := &fakeThumbGenerator{probeErr: context.DeadlineExceeded}
	w2 := NewThumbnailJob(gen2, cat2, &previewFakeDrive{})
	if w2.ProbeDuration(ctx, v2) != generation.StepUnsettled || gen2.generateCalls != 0 {
		t.Fatal("failed duration probe should be unsettled without regenerating cover")
	}
	gen2.probeErr, gen2.probeDuration = nil, 0.7
	w2.ProbeDuration(ctx, v2)
	if cur, _ := cat2.GetVideo(ctx, v2.ID); cur.DurationSeconds != 1 || gen2.generateCalls != 0 {
		t.Fatalf("subsecond backfill = %+v genCalls=%d", cur, gen2.generateCalls)
	}

	// Rate limit pauses drive without altering ready cover or consuming thumbnail retries.
	v2.DurationSeconds = 0
	gen2.probeErr = &drives.RateLimitError{RetryAfter: time.Hour, Err: errors.New("429")}
	if w2.ProbeDuration(ctx, v2) != generation.StepPaused {
		t.Fatal("rate limit did not pause duration backfill")
	}
	if _, err := storeProbedDuration(ctx, cat2, v2, 10); err != nil {
		t.Fatal(err)
	}
	_ = cat2.Close()
	if dur, err := storeProbedDuration(ctx, cat2, v2, 42); err == nil || dur != 0 {
		t.Fatalf("closed db saved duration: %v %v", dur, err)
	}
}

func TestMediaJobGateRenewalPartialSignatureAndCleanup(t *testing.T) {
	ctx := context.Background()
	var gate Gate
	if !gate.Enabled() || !gate.Set(false) || gate.Enabled() || gate.Set(false) {
		t.Fatal("gate state transition mismatch")
	}

	// Disabled preview gate still samples signature and leaves teaser pending; enabling later builds teaser.
	cat, video := seedPreviewTestVideo(t, "media-1")
	gen := &fakeTeaserGenerator{signature: testMediaSignature()}
	drv := &previewFakeDrive{}
	w := NewMediaJob(gen, cat, drv)
	w.Gate = &gate
	if w.Run(ctx, video) != generation.StepSettled {
		t.Fatal("disabled-gate media run did not settle")
	}
	got, _ := cat.GetVideo(ctx, video.ID)
	if got.PreviewStatus != "pending" || got.MediaStatus != "ready" || drv.uploadCalls != 0 {
		t.Fatalf("disabled gate result: %+v uploads=%d", got, drv.uploadCalls)
	}
	gate.Set(true)
	if w.Run(ctx, got) != generation.StepSettled {
		t.Fatal("enabled-gate media run did not settle")
	}
	got, _ = cat.GetVideo(ctx, video.ID)
	if got.PreviewStatus != "ready" || len(gen.requests) != 2 || !gen.requests[1].Teaser {
		t.Fatalf("post-enable = %+v reqs=%+v", got, gen.requests)
	}
	// Settled video is a no-op; failed renewal preserves existing ready teaser.
	w.Run(ctx, got)
	if gen.generateCalls != 2 {
		t.Fatalf("settled video re-ran: calls=%d", gen.generateCalls)
	}
	_ = cat.RequestMediaRenewal(ctx, []string{video.ID})
	gen.generateErr = errors.New("invalid data")
	renewing, _ := cat.GetVideo(ctx, video.ID)
	w.Run(ctx, renewing)
	if after, _ := cat.GetVideo(ctx, video.ID); after.PreviewStatus != "ready" || after.MediaStatus != "failed" {
		t.Fatalf("failed renewal broke existing teaser: %+v", after)
	}

	// Partial signature marks stale until a complete pass lands.
	catP, vP := seedPreviewTestVideo(t, "partial-sig")
	genP := &fakeTeaserGenerator{signature: testMediaSignature(), partialSignature: true}
	wP := NewMediaJob(genP, catP, &previewFakeDrive{})
	wP.Run(ctx, vP)
	if cur, _ := catP.GetVideo(ctx, vP.ID); cur.MediaStatus != "stale" {
		t.Fatalf("partial sig status = %q, want stale", cur.MediaStatus)
	}
	promoted, _ := catP.PromoteStaleMedia(ctx, 1)
	genP.partialSignature = false
	wP.Run(ctx, promoted[0])
	if cur, _ := catP.GetVideo(ctx, vP.ID); cur.MediaStatus != "ready" {
		t.Fatalf("completed sig status = %q, want ready", cur.MediaStatus)
	}

	// Old teaser file removed on replacement; stale source write cleans up unreferenced teaser but keeps referenced one.
	catC, vC := seedPreviewTestVideo(t, "cleanup-1")
	dir := t.TempDir()
	oldFile, newFile := filepath.Join(dir, "old.mp4"), filepath.Join(dir, "new.mp4")
	_ = os.WriteFile(oldFile, []byte("old"), 0o600)
	_ = os.WriteFile(newFile, []byte("new"), 0o600)
	_ = catC.UpdatePreviewForSource(ctx, vC, oldFile, "ready")
	vC, _ = catC.GetVideo(ctx, vC.ID)
	wC := NewMediaJob(&fakeTeaserGenerator{localPath: newFile}, catC, &previewFakeDrive{})
	wC.Run(ctx, vC)
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("old teaser not removed: %v", err)
	}
	staleOut := filepath.Join(dir, "stale.mp4")
	_ = os.WriteFile(staleOut, []byte("stale"), 0o600)
	staleSnap := *vC
	staleSnap.Size = 9999 // mismatches DB size
	_ = catC.RequestMediaRenewal(ctx, []string{vC.ID})
	NewMediaJob(&fakeTeaserGenerator{localPath: staleOut}, catC, &previewFakeDrive{}).Run(ctx, &staleSnap)
	if _, err := os.Stat(staleOut); !os.IsNotExist(err) {
		t.Fatalf("unreferenced stale teaser leaked: %v", err)
	}
}

func TestJobsCooldownAndProviderErrorClassification(t *testing.T) {
	ctx := context.Background()
	// Provider transient errors trigger cooldown; permanent/media errors do not.
	for _, tc := range []struct {
		name     string
		kind     string
		err      error
		cooldown bool
	}{
		{"p115_waf", "p115", errors.New("405 Method Not Allowed"), true},
		{"p115_msg_only", "p115", errors.New("115 download: some permanent error"), false},
		{"p123_429", "p123", &drives.RateLimitError{RetryAfter: time.Minute, Err: errors.New("429")}, true},
		{"wopan_403", "wopan", ffmpegCommandError("ffmpeg", errors.New("exit 1"), []byte("Server returned 403 Forbidden")), true},
		{"guangyapan_503", "guangyapan", ffmpegCommandError("ffmpeg", errors.New("exit 1"), []byte("Server returned 503 Service Unavailable")), true},
		{"pikpak_moov", "pikpak", errors.New("moov atom not found"), false},
		{"googledrive_quota", "googledrive", &drives.RateLimitError{RetryAfter: time.Minute, Err: errors.New("quota")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat, v := seedPreviewTestVideo(t, "err-"+tc.name)
			cd := &tasklimit.Cooldown{}
			w := NewThumbnailJob(&fakeThumbGenerator{generateErr: tc.err}, cat, &previewFakeDrive{kind: tc.kind})
			w.Cooldown = cd
			w.Run(ctx, v)
			_, cooled := cd.Until(time.Now())
			if cooled != tc.cooldown {
				t.Fatalf("%s cooled=%v, want %v", tc.name, cooled, tc.cooldown)
			}
		})
	}

	// Media job rate limit leaves current pending and skips subsequent video during cooldown.
	cat, v1 := seedPreviewTestVideo(t, "rl-1")
	now := time.Now()
	v2 := &catalog.Video{ID: "rl-2", DriveID: v1.DriveID, FileID: "f2", Title: "2", Size: 1000, PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now}
	_ = cat.UpsertVideo(ctx, v2)
	gen := &fakeTeaserGenerator{generateErr: &drives.RateLimitError{RetryAfter: time.Hour, Err: errors.New("429")}}
	w := NewMediaJob(gen, cat, &previewFakeDrive{kind: "p115"})
	if w.Run(ctx, v1) != generation.StepPaused || w.Run(ctx, v2) != generation.StepPaused || gen.generateCalls != 1 {
		t.Fatalf("cooldown skip failed: calls=%d", gen.generateCalls)
	}
	if cur, _ := cat.GetVideo(ctx, v1.ID); cur.PreviewStatus != "pending" {
		t.Fatalf("rate-limited video marked %q", cur.PreviewStatus)
	}
}

func TestJobsPreferGenerationStreamAndFallbackToOriginal(t *testing.T) {
	ctx := context.Background()
	// Prefers HLS generation stream, refreshes once on 403, then falls back to original if still rejected.
	cat, v := seedPreviewTestVideo(t, "gen-stream")
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "quark"}}
	gen := &fakeThumbGenerator{probeDuration: 60, generateErrs: []error{errors.New("HTTP status=403"), errors.New("HTTP status=403")}}
	if NewThumbnailJob(gen, cat, drv).Run(ctx, v) != generation.StepSettled {
		t.Fatal("fallback to original did not settle")
	}
	if len(drv.generationRefreshes) != 2 || drv.streamCalls != 1 || len(gen.thumbnailURLs) != 3 {
		t.Fatalf("refreshes=%v streamCalls=%d urls=%v", drv.generationRefreshes, drv.streamCalls, gen.thumbnailURLs)
	}

	// Original-first media job uses original on success and falls back to HLS on decode failure.
	cat2, v2 := seedPreviewTestVideo(t, "orig-first")
	drv2 := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true}
	gen2 := &fakeTeaserGenerator{generateErrs: []error{errors.New("decode failed")}}
	if NewMediaJob(gen2, cat2, drv2).Run(ctx, v2) != generation.StepSettled {
		t.Fatal("original-first fallback did not settle")
	}
	if drv2.streamCalls != 1 || len(drv2.generationRefreshes) != 1 || len(gen2.generatedURLs) != 2 {
		t.Fatalf("orig-first: stream=%d refreshes=%v urls=%v", drv2.streamCalls, drv2.generationRefreshes, gen2.generatedURLs)
	}
}
