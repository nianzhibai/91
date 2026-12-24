package preview

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
	"github.com/nianzhibai/91/backend/internal/localpath"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/persistence"
	"github.com/nianzhibai/91/backend/internal/streamhttp"
	"github.com/nianzhibai/91/backend/internal/tasklimit"
)

type Config struct {
	Hardware        *Hardware
	FFmpegPath      string
	FFprobePath     string
	FFmpegThreads   int
	DurationSeconds int // 兼容旧配置；当前预览视频每段固定 3 秒
	Width           int
	Segments        int    // 兼容旧配置；当前 30 秒及以上视频固定使用 4 段
	LocalDir        string // 本地预览视频和封面目录
}

func generationDriveID(drv drives.Drive) string {
	if drv == nil {
		return ""
	}
	return drv.ID()
}

type Generator struct {
	cfg Config
	// Captured once per asset so configuration changes never mix encoders
	// between the segments of an in-flight preview.
	hardware *hardwareBackend

	segmentBudget time.Duration
	finishTimeout time.Duration
}

const (
	defaultTeaserSegmentBudget = 4 * time.Minute
	teaserSegmentTimeout       = 90 * time.Second
	defaultTeaserFinishTimeout = 30 * time.Second
)

type ThumbnailGenerator interface {
	Probe(ctx context.Context, link *drives.StreamLink) (float64, error)
	GenerateThumbnail(ctx context.Context, link *drives.StreamLink, videoID string, duration float64) (string, error)
}

// stagedThumbnailGenerator allows ThumbnailJob to produce a cover into a temp
// file before taking persistence.RLock() for the final move and catalog save.
type stagedThumbnailGenerator interface {
	GenerateThumbnailTemp(ctx context.Context, link *drives.StreamLink, duration float64) (string, error)
	MoveThumbnailToLocal(tmpPath, videoID string) (string, error)
}

// MediaRequest selects what a media job produces. By default the perceptual
// signature is sampled alongside the teaser segments unless SkipSignature is
// set (for example when a complete signature was already persisted at ingress).
type MediaRequest struct {
	Teaser bool
	// Thumbnail selects a cover from the segments read.
	Thumbnail bool
	// SkipSignature omits perceptual signature sampling when the caller already
	// has a current signature persisted.
	SkipSignature bool
}

// Media is the result of one pass over a video's teaser segments. Paths are
// temporary files the caller moves into place; each is empty when it was not
// requested or could not be produced.
type Media struct {
	TeaserPath    string
	ThumbnailPath string
	// Signature is nil when the windows could not be sampled or the source is
	// too short to compare.
	Signature *mediasig.Signature
	// SignatureComplete reports whether every planned window contributed to
	// the signature. A planned segment that fell back to another start
	// leaves its window out.
	SignatureComplete bool
}

// MediaGenerator produces a video's teaser, thumbnail and signature from one
// set of segment reads.
type MediaGenerator interface {
	Probe(ctx context.Context, link *drives.StreamLink) (float64, error)
	Generate(ctx context.Context, link *drives.StreamLink, duration float64, request MediaRequest) (Media, error)
	MoveToLocal(tmpPath, videoID string) (string, error)
	MoveThumbnailToLocal(tmpPath, videoID string) (string, error)
}

type refreshingMediaGenerator interface {
	GenerateWithLinkRefresh(ctx context.Context, first *drives.StreamLink, duration float64, request MediaRequest, refreshAfterFailure func(context.Context) (*drives.StreamLink, error)) (Media, error)
}

func New(cfg Config) *Generator {
	if cfg.FFmpegThreads < 1 {
		cfg.FFmpegThreads = 1
	}
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = "ffmpeg"
	}
	if cfg.FFprobePath == "" {
		cfg.FFprobePath = "ffprobe"
	}
	if cfg.DurationSeconds != 3 {
		cfg.DurationSeconds = 3
	}
	if cfg.Width == 0 {
		cfg.Width = 480
	}
	if cfg.Segments <= 0 {
		cfg.Segments = 3
	}
	return &Generator{
		cfg:           cfg,
		segmentBudget: defaultTeaserSegmentBudget,
		finishTimeout: defaultTeaserFinishTimeout,
	}
}

// --- 选段策略 ---

type teaserPlan struct {
	starts  []float64
	eachSec float64
}

func buildTeaserPlan(cfg Config, duration float64) teaserPlan {
	if cfg.DurationSeconds != 3 {
		cfg.DurationSeconds = 3
	}
	if cfg.Segments <= 0 {
		cfg.Segments = 3
	}

	segs := 1
	if duration > 0 && duration < 30 {
		segs = 3
	} else if duration >= 30 {
		segs = 4
	}

	eachSec := 3.0
	if duration > 0 && duration < eachSec {
		eachSec = duration
	}

	return teaserPlan{
		starts:  pickSegmentStarts(duration, segs, eachSec),
		eachSec: eachSec,
	}
}

// longVideoSegmentFractions place the four segments of a video at least 30
// seconds long. The positions are fixed fractions of the duration, so videos
// of nearly equal duration are sampled at nearly the same moments: the
// perceptual signatures of re-encoded copies depend on it. Changing them
// requires renewing every stored signature (bump mediasig.SignatureFormat).
var longVideoSegmentFractions = []float64{0.15, 0.38, 0.62, 0.85}

// pickSegmentStarts 根据视频总时长选出 N 段起点秒数（按时间升序）
//
// 规则：
//   - duration < 30s → 最多 3 段，从 10% 起；不足 3 秒时用完整短视频作为单段
//   - duration ≥ 30s → 固定 4 段，起点在时长的 15% / 38% / 62% / 85%
func pickSegmentStarts(duration float64, n int, eachSec float64) []float64 {
	if n <= 0 {
		n = 1
	}
	if duration <= 0 {
		// 未知时长，用保守默认
		return []float64{10}
	}
	if duration < 30 {
		completeSegments := int(math.Floor(duration / eachSec))
		if completeSegments > n {
			completeSegments = n
		}
		if completeSegments <= 0 {
			return nil
		}
		usable := duration - eachSec
		first := math.Min(duration*0.1, usable)
		if completeSegments == 1 {
			return []float64{math.Max(0, first)}
		}
		starts := make([]float64, 0, completeSegments)
		step := (usable - first) / float64(completeSegments-1)
		for i := 0; i < completeSegments; i++ {
			starts = append(starts, first+step*float64(i))
		}
		return starts
	}

	// 余量：保证最后一段结束前留 1 秒，避免切到文件末尾
	usable := math.Max(0, duration-eachSec-1)
	starts := make([]float64, 0, len(longVideoSegmentFractions))
	for _, fraction := range longVideoSegmentFractions {
		starts = append(starts, math.Min(duration*fraction, usable))
	}
	return starts
}

// teaserCandidateStarts lists the starts a media job reads, in order: every
// planned start as planned, then fallback starts for segments that cannot be
// read. The planned starts are where signatures are sampled, so they are
// never dropped; only fallbacks keep their distance from the starts before
// them, which short videos plan closer together.
func teaserCandidateStarts(duration float64, primary []float64, eachSec float64) []float64 {
	out := make([]float64, 0, len(primary)+8)
	out = append(out, primary...)

	if duration <= 0 {
		for _, s := range []float64{0, 3, 30, 60} {
			out = appendUniqueStart(out, s, eachSec)
		}
		return out
	}

	usable := duration - eachSec - 1
	if usable < 0 {
		usable = 0
	}
	for _, pct := range []float64{0.03, 0.08, 0.12, 0.25, 0.40, 0.55, 0.70, 0.90} {
		s := duration * pct
		if s > usable {
			s = usable
		}
		out = appendUniqueStart(out, s, eachSec)
	}
	return out
}

func appendUniqueStart(starts []float64, start, eachSec float64) []float64 {
	if start < 0 {
		start = 0
	}
	minGap := math.Max(1, eachSec*1.5)
	for _, existing := range starts {
		if math.Abs(existing-start) < minGap {
			return starts
		}
	}
	return append(starts, start)
}

// thumbnailOffsets returns where the thumbnail job samples cover spans, in
// order: the middle of the video, then 30% and 70% for a middle without a
// usable frame, then early offsets that partially readable files still serve.
func thumbnailOffsets(duration float64) []float64 {
	if duration <= 0 {
		return []float64{5, 1, 0}
	}
	latest := math.Max(0, duration-coverSpan)
	var out []float64
	for _, offset := range []float64{duration * 0.5, duration * 0.3, duration * 0.7, 5, 1, 0} {
		if offset = math.Min(offset, latest); !containsOffset(out, offset) {
			out = append(out, offset)
		}
	}
	return out
}

func containsOffset(offsets []float64, target float64) bool {
	for _, offset := range offsets {
		if math.Abs(offset-target) < 0.01 {
			return true
		}
	}
	return false
}

// --- 封面 ---

// GenerateThumbnail selects a cover from spans around thumbnailOffsets: the
// first usable frame, or the frame with the most contrast when none is. An
// unreadable span falls back to the next offset.
func (g *Generator) GenerateThumbnail(ctx context.Context, link *drives.StreamLink, videoID string, duration float64) (string, error) {
	chosen, err := g.GenerateThumbnailTemp(ctx, link, duration)
	if err != nil {
		return "", err
	}
	dst, err := g.MoveThumbnailToLocal(chosen, videoID)
	if err != nil {
		_ = os.Remove(chosen)
		return "", err
	}
	return dst, nil
}

// GenerateThumbnailTemp selects and keeps a temporary cover file in LocalDir
// so callers can run FFmpeg without holding persistence.RLock(), then commit
// the file with MoveThumbnailToLocal.
func (g *Generator) GenerateThumbnailTemp(ctx context.Context, link *drives.StreamLink, duration float64) (string, error) {
	task := g.forTask()
	path, err := task.generateThumbnailTemp(ctx, link, duration)
	if task.fallbackToCPU(ctx, err) {
		path, err = task.generateThumbnailTemp(ctx, link, duration)
	}
	if err = mediaInputError(ctx, err); err != nil {
		if path != "" {
			_ = os.Remove(path)
		}
		return "", err
	}
	return path, nil
}

func (g *Generator) generateThumbnailTemp(ctx context.Context, link *drives.StreamLink, duration float64) (string, error) {
	dir := filepath.Join(g.cfg.LocalDir, "thumbs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var candidates []coverCandidate
	measured := make(map[string]coverQuality, 4)
	chosen := ""
	defer func() {
		for _, candidate := range candidates {
			if candidate.path != chosen {
				_ = os.Remove(candidate.path)
			}
		}
	}()

	var lastErr error
	var colorRepair sourceColorRepair
	for _, offset := range thumbnailOffsets(duration) {
		path, err := reserveTemp(dir, ".thumbnail-*.part.jpg")
		if err != nil {
			return "", err
		}
		if err := g.generateThumbnailAtOffset(ctx, link, path, offset, &colorRepair); err != nil {
			_ = os.Remove(path)
			lastErr = err
			if g.hardware != nil && hardwareFailure(err) {
				return "", err
			}
			if !thumbnailOffsetFallbackAllowed(err) {
				return "", err
			}
			continue
		}
		candidates = append(candidates, coverCandidate{path: path, at: offset})
		if quality, err := measureCover(path); err == nil {
			measured[path] = quality
			if quality.usable() {
				break
			}
		}
	}
	chosen = pickCoverWithCache(candidates, duration/2, measured)
	if chosen == "" {
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("thumbnail generation produced no readable cover")
	}
	return chosen, nil
}

func (g *Generator) generateThumbnailAtOffset(ctx context.Context, link *drives.StreamLink, dst string, offset float64, colorRepair *sourceColorRepair) error {
	ctx2, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ffmpegLink, cleanup, err := prepareFFmpegLink(ctx2, link)
	if err != nil {
		return err
	}
	defer cleanup()

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-filter_threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-filter_complex_threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-ss", fmt.Sprintf("%.2f", offset),
		"-t", fmt.Sprintf("%.2f", coverSpan),
	}
	args = append(args, g.hardware.inputOptions()...)
	outputArgs := []string{
		"-threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-frames:v", "1",
		"-vf", g.thumbnailFilter(coverSpan),
		"-q:v", "3",
		"-y", dst,
	}
	out, err := g.runMediaCommand(ctx2, link, ffmpegLink, args, outputArgs, colorRepair)
	if err != nil {
		os.Remove(dst)
		return g.processingError(ffmpegCommandError("ffmpeg thumb", err, out))
	}
	if info, statErr := os.Stat(dst); statErr != nil || info.Size() == 0 {
		os.Remove(dst)
		return g.processingError(fmt.Errorf("ffmpeg thumb produced empty file, stderr: %s", string(out)))
	}
	return nil
}

func thumbnailVideoFilter(width int) string {
	// FFmpeg 7 rejects non-full-range YUV for MJPEG/JPEG output. Force the
	// scaled frame into a JPEG-friendly full-range pixel format before encode.
	return fmt.Sprintf("scale=%d:-2:out_range=pc,format=yuvj420p", width)
}

func teaserSegmentVideoFilter(width int, fade bool, eachSec float64) string {
	parts := []string{
		fmt.Sprintf("scale=%d:-2", width),
		"setsar=1",
		// Input seeking against remote/VFR media can leave the decoded segment with
		// the source file's original PTS. The sequential generator later concat-copies
		// individually encoded segments, so every segment file must start at zero;
		// otherwise players fill the timestamp gap with black frames.
		"setpts=PTS-STARTPTS",
	}
	if fade {
		fadeOutStart := eachSec - 0.2
		if fadeOutStart < 0 {
			fadeOutStart = 0
		}
		parts = append(parts,
			"fade=t=in:st=0:d=0.20",
			fmt.Sprintf("fade=t=out:st=%.2f:d=0.2", fadeOutStart),
		)
	}
	return strings.Join(parts, ",")
}

func thumbnailOffsetFallbackAllowed(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := drives.RateLimitRetryAfter(err); ok {
		return false
	}
	text := strings.ToLower(err.Error())
	if transientRemoteMediaReadText(text) || strings.Contains(text, "moov atom not found") {
		return true
	}
	if deterministicMediaInputError(text) {
		return false
	}
	return invalidColorMetadataText(text) ||
		strings.Contains(text, "produced empty file") ||
		strings.Contains(text, "context deadline exceeded")
}

// --- 时长 ---

// plausibleMediaDuration delegates to mediaasset.PlausibleMediaDuration.
func plausibleMediaDuration(size int64, duration float64) bool {
	return mediaasset.PlausibleMediaDuration(size, duration)
}

func normalizedStoredDuration(ctx context.Context, cat *catalog.Catalog, v *catalog.Video) (float64, error) {
	if v == nil || v.DurationSeconds <= 0 {
		return 0, nil
	}
	duration := float64(v.DurationSeconds)
	if plausibleMediaDuration(v.Size, duration) {
		return duration, nil
	}
	applog.Warn(ctx, "Discard implausible stored duration", nil, "component", applog.ComponentMedia, "asset", "preview", "videoId", v.ID, "size", v.Size, "duration", v.DurationSeconds)
	if cat != nil {
		if err := cat.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{
			ExpectedSource:     v,
			DurationSeconds:    0,
			DurationSecondsSet: true,
		}); err != nil {
			return 0, fmt.Errorf("clear invalid duration: %w", err)
		}
	}
	v.DurationSeconds = 0
	return 0, nil
}

func storeProbedDuration(ctx context.Context, cat *catalog.Catalog, v *catalog.Video, duration float64) (float64, error) {
	seconds, ok := mediaasset.StoredDurationSeconds(0, duration)
	if v != nil {
		seconds, ok = mediaasset.StoredDurationSeconds(v.Size, duration)
	}
	if v == nil || !ok {
		if v != nil && duration > 0 {
			applog.Warn(ctx, "Ignore implausible probed duration", nil, "component", applog.ComponentMedia, "asset", "preview", "videoId", v.ID, "size", v.Size, "duration", duration)
		}
		return 0, errDurationUnavailable
	}
	if cat != nil {
		if err := cat.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{ExpectedSource: v, DurationSeconds: seconds}); err != nil {
			return 0, fmt.Errorf("save duration: %w", err)
		}
	}
	v.DurationSeconds = seconds
	return duration, nil
}

// Probe 用 ffprobe 拿视频时长（秒，浮点）
func (g *Generator) Probe(ctx context.Context, link *drives.StreamLink) (float64, error) {
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ffmpegLink, cleanup, err := prepareFFmpegLink(ctx2, link)
	if err != nil {
		return 0, err
	}
	defer cleanup()

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-show_entries", "stream=codec_type,duration:format=duration",
		"-of", "json",
	}
	args = append(args, mediaInputOptions(ctx2, g.cfg.FFprobePath, ffmpegLink)...)
	args = append(args, ffmpegLink.URL)

	cmd := mediaInputCommand(ctx2, g.cfg.FFprobePath, ffmpegLink, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	err = mediaInputError(ctx2, err)
	if err != nil {
		errOut := stderr.Bytes()
		if len(errOut) == 0 {
			errOut = out
		}
		return 0, ffmpegCommandError("ffprobe", err, errOut)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return 0, nil
	}
	var probe localMediaProbe
	if err := json.Unmarshal(out, &probe); err != nil {
		return 0, fmt.Errorf("ffprobe duration output: %w", err)
	}
	return preferredSourceDuration(probe), nil
}

// preferredSourceDuration avoids trusting a container timeline that was
// stretched by a late auxiliary stream. Stream duration measures the coded
// span itself, so the longest usable video stream is the best lightweight
// representation of the source video. Containers without a usable video
// duration retain the format-level fallback used previously.
func preferredSourceDuration(probe localMediaProbe) float64 {
	return mediaasset.PreferredSourceDuration(probe)
}

// --- 预览视频 ---

// Generate reads the teaser segments of a video once and produces the
// requested teaser and thumbnail together with the perceptual signature.
func (g *Generator) Generate(ctx context.Context, link *drives.StreamLink, duration float64, request MediaRequest) (Media, error) {
	return g.GenerateWithLinkRefresh(ctx, link, duration, request, nil)
}

func (g *Generator) GenerateWithLinkRefresh(ctx context.Context, first *drives.StreamLink, duration float64, request MediaRequest, refreshAfterFailure func(context.Context) (*drives.StreamLink, error)) (Media, error) {
	task := g.forTask()
	media, err := task.generateSerialWithRefresh(ctx, duration, request, first, refreshAfterFailure)
	if task.fallbackToCPU(ctx, err) {
		media, err = task.generateSerialWithRefresh(ctx, duration, request, first, refreshAfterFailure)
	}
	return media, mediaInputError(ctx, err)
}

type teaserSegmentCandidate struct {
	index int
	start float64
}

type teaserSegmentResult struct {
	teaserSegmentCandidate
	path      string
	thumbnail string
	signature string
	err       error
}

// generateSerialWithRefresh generates at most one teaser segment at a time.
// A healthy source link is reused for the whole task. When a concrete remote
// read failure occurs, the current segment gets one attempt with a refreshed
// link; a successful replacement then becomes the source for later segments.
func (g *Generator) generateSerialWithRefresh(
	ctx context.Context,
	duration float64,
	request MediaRequest,
	initialLink *drives.StreamLink,
	refreshAfterFailure func(context.Context) (*drives.StreamLink, error),
) (Media, error) {
	if err := os.MkdirAll(g.cfg.LocalDir, 0o755); err != nil {
		return Media{}, err
	}

	plan := buildTeaserPlan(g.cfg, duration)
	starts := plan.starts
	eachSec := plan.eachSec
	if len(starts) == 0 {
		return Media{}, fmt.Errorf("video too short for %.0fs teaser segment", eachSec)
	}

	segmentCtx, cancelSegments := context.WithTimeout(ctx, g.segmentBudget)
	defer cancelSegments()

	// Segment files never outlive the job; the teaser and thumbnail returned
	// to the caller are removed from this list once they are handed over.
	generatedPaths := make([]string, 0, len(starts)+1)
	defer func() {
		for _, p := range generatedPaths {
			_ = os.Remove(p)
		}
	}()
	keep := func(path string) {
		for i, p := range generatedPaths {
			if p == path {
				generatedPaths = append(generatedPaths[:i], generatedPaths[i+1:]...)
				return
			}
		}
	}
	candidates := teaserCandidateStarts(duration, starts, eachSec)
	targetSegments := len(starts)
	fadeSegments := targetSegments > 1
	requiredSegments := requiredTeaserSegments(duration, targetSegments, false)
	segmentResults := make([]teaserSegmentResult, 0, targetSegments)
	currentLink := initialLink
	var colorRepair sourceColorRepair
	// Only segments read at the planned starts are comparable with other
	// videos; fallback segments fill the teaser alone.
	sampleSignature := !request.SkipSignature && secondsDuration(duration) >= mediasig.MinDuration
	faststartSegment := !fadeSegments || (duration > 0 && duration < 30)
	segmentRead := func(ctx context.Context, candidate teaserSegmentCandidate, link *drives.StreamLink) (segmentFiles, error) {
		return g.generateSingleSegment(ctx, candidate.index, candidate.start, eachSec, fadeSegments, faststartSegment, segmentOutputs{
			thumbnail: request.Thumbnail,
			signature: sampleSignature && slices.Contains(starts, candidate.start),
		}, link, &colorRepair)
	}
	nextCandidate := 0
	var lastErr error
segmentLoop:
	for nextCandidate < len(candidates) && len(segmentResults) < targetSegments {
		if err := ctx.Err(); err != nil {
			return Media{}, err
		}
		if segmentCtx.Err() != nil {
			break
		}
		candidate := teaserSegmentCandidate{
			index: nextCandidate,
			start: candidates[nextCandidate],
		}
		nextCandidate++

		result := teaserSegmentResult{teaserSegmentCandidate: candidate}
		files, err := segmentRead(segmentCtx, candidate, currentLink)
		result.path, result.thumbnail, result.signature, result.err = files.segment, files.thumbnail, files.signature, err
		if err := ctx.Err(); err != nil && result.err != nil {
			return Media{}, err
		}
		if g.hardware != nil && hardwareFailure(result.err) {
			return Media{}, result.err
		}
		if segmentCtx.Err() == nil && refreshAfterFailure != nil && directMediaLinkRefreshAllowed(result.err) {
			refreshed, refreshErr := refreshAfterFailure(segmentCtx)
			if refreshErr == nil && (refreshed == nil || strings.TrimSpace(refreshed.URL) == "") {
				refreshErr = fmt.Errorf("%w: empty refreshed direct link", drives.ErrGenerationStreamUnavailable)
			}
			switch {
			case refreshErr == nil:
				currentLink = refreshed
				files, err := segmentRead(segmentCtx, candidate, currentLink)
				result.path, result.thumbnail, result.signature, result.err = files.segment, files.thumbnail, files.signature, err
			case !errors.Is(refreshErr, drives.ErrGenerationStreamUnavailable):
				if segmentCtx.Err() != nil && errors.Is(refreshErr, segmentCtx.Err()) {
					lastErr = refreshErr
					break segmentLoop
				}
				return Media{}, refreshErr
			}
		}

		if result.err != nil {
			if g.hardware != nil && hardwareFailure(result.err) {
				return Media{}, result.err
			}
			if !teaserSegmentFallbackAllowed(result.err) {
				return Media{}, result.err
			}
			lastErr = result.err
			continue
		}
		generatedPaths = append(generatedPaths, result.path)
		for _, extra := range []string{result.thumbnail, result.signature} {
			if extra != "" {
				generatedPaths = append(generatedPaths, extra)
			}
		}
		segmentResults = append(segmentResults, result)
	}
	if err := ctx.Err(); err != nil {
		return Media{}, err
	}
	if err := segmentCtx.Err(); err != nil && len(segmentResults) < targetSegments {
		lastErr = fmt.Errorf("teaser segment budget exhausted: %w", err)
		applog.Warn(ctx, fmt.Sprintf("teaser segment budget exhausted segments=%d/%d duration=%.1fs",
			len(segmentResults), targetSegments, duration), lastErr, "component", applog.ComponentMedia, "asset", "preview", "stage", "segments")
	}
	cancelSegments()
	if len(segmentResults) < requiredSegments {
		degradedRequired := requiredTeaserSegments(duration, targetSegments, true)
		if lastErr == nil || len(segmentResults) < degradedRequired {
			if lastErr != nil {
				return Media{}, fmt.Errorf("only generated %d/%d teaser segments: %w", len(segmentResults), targetSegments, lastErr)
			}
			return Media{}, fmt.Errorf("only generated %d/%d teaser segments", len(segmentResults), targetSegments)
		}
		applog.Warn(ctx, fmt.Sprintf("degraded teaser accepted segments=%d/%d duration=%.1fs",
			len(segmentResults), targetSegments, duration), lastErr, "component", applog.ComponentMedia, "asset", "preview", "stage", "segments")
	}

	// Fallback candidates are attempted after the primary plan and are not
	// necessarily later on the source timeline. Restore timeline order before
	// writing the concat list.
	sort.SliceStable(segmentResults, func(i, j int) bool {
		if segmentResults[i].start == segmentResults[j].start {
			return segmentResults[i].index < segmentResults[j].index
		}
		return segmentResults[i].start < segmentResults[j].start
	})
	segmentPaths := make([]string, len(segmentResults))
	for i, result := range segmentResults {
		segmentPaths[i] = result.path
	}
	media := Media{}
	if sampleSignature {
		media.Signature, media.SignatureComplete = plannedSignature(duration, starts, segmentResults, eachSec)
	}
	covers := make([]coverCandidate, 0, len(segmentResults))
	for _, result := range segmentResults {
		if result.thumbnail != "" {
			covers = append(covers, coverCandidate{path: result.thumbnail, at: result.start + eachSec/2})
		}
	}
	media.ThumbnailPath = pickCover(covers, duration/2)
	if !request.Teaser {
		if media.ThumbnailPath != "" {
			keep(media.ThumbnailPath)
		}
		return media, nil
	}

	if len(segmentPaths) == 1 {
		media.TeaserPath = segmentPaths[0]
		keep(media.TeaserPath)
		if media.ThumbnailPath != "" {
			keep(media.ThumbnailPath)
		}
		return media, nil
	}

	// Finishing uses only local files and gets its own budget. Derive it from
	// the task context so exhausted remote reads do not cancel usable segments,
	// while stopping the task still cancels both stages.
	finishCtx, cancelFinish := context.WithTimeout(ctx, g.finishTimeout)
	defer cancelFinish()

	tmp, err := os.CreateTemp(g.cfg.LocalDir, "teaser-*.mp4")
	if err != nil {
		return Media{}, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	_ = os.Remove(tmpPath)

	list, err := os.CreateTemp(g.cfg.LocalDir, "teaser-concat-*.txt")
	if err != nil {
		return Media{}, err
	}
	listPath := list.Name()
	for _, p := range segmentPaths {
		if _, err := fmt.Fprintf(list, "file '%s'\n", escapeConcatPath(p)); err != nil {
			list.Close()
			_ = os.Remove(listPath)
			return Media{}, err
		}
	}
	if err := list.Close(); err != nil {
		_ = os.Remove(listPath)
		return Media{}, err
	}
	defer os.Remove(listPath)

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-f", "concat",
		"-safe", "0",
		"-i", listPath,
		"-c", "copy",
		"-movflags", "+faststart",
		"-y", tmpPath,
	}
	out, err := exec.CommandContext(finishCtx, g.cfg.FFmpegPath, args...).CombinedOutput()
	if err != nil {
		_ = os.Remove(tmpPath)
		if finishCtx.Err() != nil {
			err = finishCtx.Err()
		}
		return Media{}, ffmpegCommandError("ffmpeg concat", err, out)
	}
	if info, statErr := os.Stat(tmpPath); statErr != nil || info.Size() == 0 {
		_ = os.Remove(tmpPath)
		return Media{}, fmt.Errorf("ffmpeg concat produced empty file, stderr: %s", string(out))
	}
	if err := g.validateGeneratedTeaser(finishCtx, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return Media{}, err
	}

	media.TeaserPath = tmpPath
	if media.ThumbnailPath != "" {
		keep(media.ThumbnailPath)
	}
	return media, nil
}

// plannedSignature builds the signature from the frames the segments read at
// the planned starts sampled from the decoded source picture. complete
// reports whether every planned window contributed frames.
func plannedSignature(duration float64, planned []float64, segments []teaserSegmentResult, eachSec float64) (*mediasig.Signature, bool) {
	if secondsDuration(duration) < mediasig.MinDuration {
		return nil, false
	}
	signature := &mediasig.Signature{Duration: secondsDuration(duration)}
	for _, segment := range segments {
		index := slices.Index(planned, segment.start)
		if segment.signature == "" || index < 0 {
			continue
		}
		raw, err := os.ReadFile(segment.signature)
		if err != nil {
			continue
		}
		window := mediasig.Window{Start: secondsDuration(segment.start), Duration: secondsDuration(eachSec)}
		signature.Frames = append(signature.Frames, mediasig.FramesFromGray(raw, window, index)...)
	}
	if len(signature.Frames) == 0 {
		return nil, false
	}
	return signature, signature.SampledWindows() == len(planned)
}

func secondsDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

func requiredTeaserSegments(duration float64, targetSegments int, degraded bool) int {
	if targetSegments <= 0 {
		return 0
	}
	if duration > 0 && duration < 30 {
		return 1
	}
	// The normal path must produce the complete plan. Only after eligible
	// per-timestamp retries have failed may a damaged or sparsely encoded
	// source be accepted as an explicitly logged degraded teaser.
	if degraded && targetSegments > 2 {
		return 2
	}
	return targetSegments
}

// segmentOutputs selects what a segment read writes besides the segment.
type segmentOutputs struct {
	// thumbnail writes the segment's cover candidate.
	thumbnail bool
	// signature writes the frames sampled for the perceptual signature.
	signature bool
}

// segmentFiles are the temporary files of one segment read; optional files
// are empty when they were not requested or came out empty.
type segmentFiles struct {
	segment   string
	thumbnail string
	signature string
}

// generateSingleSegment encodes one teaser segment and writes the requested
// extra outputs from the same decoded picture. An extra output that came out
// empty does not fail the segment.
func (g *Generator) generateSingleSegment(ctx context.Context, index int, start, eachSec float64, fade, faststart bool, outputs segmentOutputs, link *drives.StreamLink, colorRepair *sourceColorRepair) (segmentFiles, error) {
	ctx, cancel := context.WithTimeout(ctx, teaserSegmentTimeout)
	defer cancel()

	ffmpegLink, cleanup, err := prepareFFmpegLink(ctx, link)
	if err != nil {
		return segmentFiles{}, err
	}
	defer cleanup()

	var files segmentFiles
	removeFiles := func() {
		for _, path := range []string{files.segment, files.thumbnail, files.signature} {
			if path != "" {
				_ = os.Remove(path)
			}
		}
	}
	for _, reserve := range []struct {
		wanted  bool
		pattern string
		path    *string
	}{
		{true, "teaser-seg-%d-*.mp4", &files.segment},
		{outputs.thumbnail, "thumb-seg-%d-*.jpg", &files.thumbnail},
		{outputs.signature, "sig-seg-%d-*.gray", &files.signature},
	} {
		if !reserve.wanted {
			continue
		}
		if *reserve.path, err = reserveTemp(g.cfg.LocalDir, fmt.Sprintf(reserve.pattern, index)); err != nil {
			removeFiles()
			return segmentFiles{}, err
		}
	}

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-filter_threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-filter_complex_threads", strconv.Itoa(g.cfg.FFmpegThreads),
		"-threads", strconv.Itoa(g.cfg.FFmpegThreads),
	}
	args = append(args,
		"-ss", fmt.Sprintf("%.2f", start),
		"-t", fmt.Sprintf("%.2f", eachSec),
	)
	args = append(args, g.hardware.inputOptions()...)
	outputArgs := []string{"-threads", strconv.Itoa(g.cfg.FFmpegThreads)}
	if outputs.thumbnail || outputs.signature {
		// The segment stays the last output, after the extra outputs.
		outputArgs = append(outputArgs, "-filter_complex", g.segmentGraph(fade, eachSec, outputs))
		if outputs.thumbnail {
			outputArgs = append(outputArgs, "-map", "[thumb]", "-frames:v", "1", "-q:v", "3", "-y", files.thumbnail)
		}
		if outputs.signature {
			outputArgs = append(outputArgs, "-map", "[sig]", "-f", "rawvideo", "-y", files.signature)
		}
		outputArgs = append(outputArgs, "-map", "[segment]")
	} else {
		outputArgs = append(outputArgs, "-vf", g.segmentFilter(fade, eachSec))
	}
	outputArgs = append(outputArgs, "-an")
	outputArgs = append(outputArgs, g.encoderOptions()...)
	if faststart {
		outputArgs = append(outputArgs, "-movflags", "+faststart")
	}
	outputArgs = append(outputArgs, "-y", files.segment)
	out, err := g.runMediaCommand(ctx, link, ffmpegLink, args, outputArgs, colorRepair)
	if err != nil {
		removeFiles()
		return segmentFiles{}, g.processingError(ffmpegCommandError("ffmpeg segment", err, out))
	}
	if info, statErr := os.Stat(files.segment); statErr != nil || info.Size() == 0 {
		removeFiles()
		return segmentFiles{}, g.processingError(fmt.Errorf("ffmpeg segment produced empty file, stderr: %s", string(out)))
	}
	if err := g.validateGeneratedTeaser(ctx, files.segment); err != nil {
		removeFiles()
		return segmentFiles{}, g.processingError(err)
	}
	for _, path := range []*string{&files.thumbnail, &files.signature} {
		if *path == "" {
			continue
		}
		if info, statErr := os.Stat(*path); statErr != nil || info.Size() == 0 {
			_ = os.Remove(*path)
			*path = ""
		}
	}
	return files, nil
}

// reserveTemp returns the name of a new empty file in dir.
func reserveTemp(dir, pattern string) (string, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func teaserSegmentFallbackAllowed(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := drives.RateLimitRetryAfter(err); ok {
		return false
	}
	// Authentication and precondition failures cannot be repaired by seeking to
	// another segment. Return them to the generation source refresh policy.
	if drives.ErrorMentionsHTTPStatus(err, http.StatusUnauthorized, http.StatusPreconditionFailed) {
		return false
	}

	text := strings.ToLower(err.Error())
	if strings.Contains(text, "server returned 403") ||
		strings.Contains(text, "403 forbidden") ||
		strings.Contains(text, "server returned 405") ||
		strings.Contains(text, "405 method") ||
		strings.Contains(text, "access denied") ||
		strings.Contains(text, "request has been blocked") ||
		strings.Contains(text, "访问被阻断") {
		return false
	}
	if deterministicMediaInputError(text) && !transientRemoteMediaReadText(text) {
		return false
	}
	return strings.Contains(text, "generated teaser has no video stream") ||
		strings.Contains(text, "generated teaser has invalid duration") ||
		strings.Contains(text, "generated teaser is empty") ||
		strings.Contains(text, "produced empty file") ||
		strings.Contains(text, "ffmpeg segment:") ||
		strings.Contains(text, "ffprobe teaser:")
}

func deterministicMediaInputError(text string) bool {
	text = strings.ToLower(text)
	// Color metadata can change between coded segments. A color failure at
	// one timestamp does not establish that the entire source is unusable.
	return strings.Contains(text, "invalid data found when processing input") ||
		strings.Contains(text, "could not find codec parameters") ||
		strings.Contains(text, "unknown format")
}

func transientRemoteMediaReadText(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "partial file") ||
		strings.Contains(text, "after eof") ||
		strings.Contains(text, "end of file") ||
		strings.Contains(text, "connection reset") ||
		strings.Contains(text, "connection timed out") ||
		strings.Contains(text, "i/o timeout") ||
		strings.Contains(text, "tls handshake timeout") ||
		strings.Contains(text, "context deadline exceeded") ||
		strings.Contains(text, "signal: killed")
}

// directMediaLinkRefreshAllowed identifies failures for which a newly signed
// ordinary download URL can materially change the result. Container/codec
// errors are deliberately excluded: refreshing those links only repeats a
// deterministic failure and increases pressure on the provider API.
func directMediaLinkRefreshAllowed(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	if drives.ErrorMentionsHTTPStatus(err,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusGone,
		http.StatusRequestedRangeNotSatisfiable,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	) || transientRemoteMediaReadText(text) || strings.Contains(text, "moov atom not found") {
		return true
	}
	if deterministicMediaInputError(text) {
		return false
	}
	return false
}

type localMediaProbe = mediaasset.MediaProbe

func (g *Generator) validateGeneratedTeaser(ctx context.Context, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("generated teaser is empty")
	}

	ctx2, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{
		"-v", "error",
		"-show_entries", "stream=codec_type,duration:format=start_time,duration",
		"-of", "json",
		path,
	}
	out, err := exec.CommandContext(ctx2, g.cfg.FFprobePath, args...).CombinedOutput()
	if err != nil {
		if ctx2.Err() != nil {
			err = ctx2.Err()
		}
		return ffmpegCommandError("ffprobe teaser", err, out)
	}

	var probe localMediaProbe
	if err := json.Unmarshal(out, &probe); err != nil {
		return fmt.Errorf("ffprobe teaser output: %w", err)
	}

	startTime := parseProbeDuration(probe.Format.StartTime)
	if startTime > 0.5 {
		return fmt.Errorf("generated teaser starts too late %.3fs", startTime)
	}

	duration := parseProbeDuration(probe.Format.Duration)
	hasVideo := false
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" {
			hasVideo = true
		}
		if d := parseProbeDuration(stream.Duration); d > duration {
			duration = d
		}
	}
	if !hasVideo {
		return errors.New("generated teaser has no video stream")
	}
	if duration <= 0.01 {
		return fmt.Errorf("generated teaser has invalid duration %.3fs", duration)
	}
	return nil
}

func parseProbeDuration(raw string) float64 {
	return mediaasset.ParseProbeDuration(raw)
}

func escapeConcatPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return strings.ReplaceAll(path, "'", "'\\''")
}

func prepareFFmpegLink(ctx context.Context, link *drives.StreamLink) (*drives.StreamLink, func(), error) {
	if link == nil {
		return nil, func() {}, errors.New("missing stream link")
	}
	if !shouldProxyFFmpegLink(link) {
		return link, func() {}, nil
	}
	return startLocalFFmpegProxy(ctx, link)
}

func shouldProxyFFmpegLink(link *drives.StreamLink) bool {
	if link == nil {
		return false
	}
	raw := strings.ToLower(link.URL)
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return false
	}
	// FFmpeg forwards custom Authorization/Cookie headers to redirect targets.
	// Keep protected first-hop links behind our loopback proxy so redirects are
	// followed with the shared cross-origin credential policy instead.
	if link.PassThroughRedirects {
		return true
	}
	if streamhttp.HasSensitiveHeaders(link.Headers) {
		return true
	}
	if strings.Contains(raw, "115cdn") {
		return true
	}
	return strings.Contains(strings.ToLower(link.Headers.Get("User-Agent")), "115")
}

func startLocalFFmpegProxy(ctx context.Context, link *drives.StreamLink) (*drives.StreamLink, func(), error) {
	localURL, cleanup, err := streamhttp.StartLoopbackRelay(ctx, link.URL, link.Headers)
	if err != nil {
		return nil, nil, err
	}

	proxied := *link
	proxied.URL = localURL
	proxied.Headers = nil
	proxied.PassThroughRedirects = false
	return &proxied, cleanup, nil
}

func ffmpegHTTPInputOptions(link *drives.StreamLink) []string {
	if link == nil {
		return nil
	}
	var args []string
	if ua := strings.TrimSpace(link.Headers.Get("User-Agent")); ua != "" {
		args = append(args, "-user_agent", ua)
	}
	if h := buildHeaders(link.Headers); h != "" {
		args = append(args, "-headers", h)
	}
	return args
}

func ffmpegCommandError(tool string, err error, output []byte) error {
	wrapped := fmt.Errorf("%s: %w, stderr: %s", tool, err, redactURLs(string(output)))
	// A relay already supplied structured retry metadata. Do not shadow it
	// with the default rate-limit wrapper inferred from subprocess text.
	if _, limited := drives.RateLimitRetryAfter(err); limited {
		return wrapped
	}
	if ffmpegOutputLooksRateLimited(output) || drives.ErrorMentionsHTTPStatus(err, http.StatusTooManyRequests) {
		return &drives.RateLimitError{
			Provider: "media source",
			Err:      wrapped,
		}
	}
	return wrapped
}

func redactURLs(text string) string {
	fields := strings.Fields(text)
	for i, field := range fields {
		if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
			suffix := ""
			for len(field) > 0 {
				last := field[len(field)-1]
				if last != '.' && last != ',' && last != ';' && last != ')' {
					break
				}
				suffix = string(last) + suffix
				field = field[:len(field)-1]
			}
			fields[i] = "https://<redacted>" + suffix
		}
	}
	return strings.Join(fields, " ")
}

func ffmpegOutputLooksRateLimited(output []byte) bool {
	return drives.TextMentionsHTTPStatus(string(output), http.StatusTooManyRequests)
}

// --- 本地落盘 ---

// MoveThumbnailToLocal moves a generated thumbnail to the video's thumbnail
// path and returns it.
func (g *Generator) MoveThumbnailToLocal(tmpPath, videoID string) (string, error) {
	dst := mediaasset.ThumbnailPath(g.cfg.LocalDir, videoID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := replaceFile(tmpPath, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// MoveToLocal 把临时文件改名到稳定位置，返回最终路径
func (g *Generator) MoveToLocal(tmpPath, videoID string) (string, error) {
	if err := os.MkdirAll(g.cfg.LocalDir, 0o755); err != nil {
		return "", err
	}
	dst := mediaasset.PreviewPath(g.cfg.LocalDir, videoID)
	if err := os.Rename(tmpPath, dst); err != nil {
		// 跨盘 rename 可能失败，fallback 到 copy
		partPath := dst + ".part"
		_ = os.Remove(partPath)
		if cerr := copyFile(tmpPath, partPath); cerr != nil {
			return "", cerr
		}
		if cerr := replaceFile(partPath, dst); cerr != nil {
			_ = os.Remove(partPath)
			return "", cerr
		}
		_ = os.Remove(tmpPath)
	}
	return dst, nil
}

func replaceFile(source, destination string) error {
	if err := os.Rename(source, destination); err == nil {
		return nil
	}
	// Windows cannot atomically rename over an existing destination. Removing
	// the old directory entry still preserves any hard-linked backup snapshot.
	if err := os.Remove(destination); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(source, destination)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// --- Jobs ---

// MediaJob is the media step of a drive: one read of a video's teaser
// segments yields the perceptual signature, the teaser while previews are
// enabled, and a thumbnail the job owns.
type MediaJob struct {
	Gen     MediaGenerator
	Catalog *catalog.Catalog
	Drive   drives.Drive
	// Gate is the shared preview switch. Jobs run either way; it decides
	// whether they produce teasers. Nil enables teasers.
	Gate *Gate
	// RateLimitCooldown is the pause when a throttling error gives no retry time.
	RateLimitCooldown time.Duration
	// Cooldown is the drive's provider cooldown, shared with its other steps.
	Cooldown *tasklimit.Cooldown
	// OnCooldown runs after a provider error paused the drive.
	OnCooldown func()
}

func NewMediaJob(gen MediaGenerator, cat *catalog.Catalog, drv drives.Drive) *MediaJob {
	return &MediaJob{Gen: gen, Catalog: cat, Drive: drv, Cooldown: &tasklimit.Cooldown{}}
}

func (w *MediaJob) enabled() bool {
	return w.Gate.Enabled()
}

// ThumbnailJob is the cover step of a drive for videos the media job left
// without one, and probes durations the other steps did not store.
type ThumbnailJob struct {
	Gen     ThumbnailGenerator
	Catalog *catalog.Catalog
	Drive   drives.Drive
	// RateLimitCooldown is the pause when a throttling error gives no retry time.
	RateLimitCooldown time.Duration
	// Cooldown is the drive's provider cooldown, shared with its other steps.
	Cooldown *tasklimit.Cooldown
	// OnCooldown runs after a provider error paused the drive.
	OnCooldown func()
}

func NewThumbnailJob(gen ThumbnailGenerator, cat *catalog.Catalog, drv drives.Drive) *ThumbnailJob {
	return &ThumbnailJob{Gen: gen, Catalog: cat, Drive: drv, Cooldown: &tasklimit.Cooldown{}}
}

const defaultThumbTransientMediaMaxFailures = 3

func (w *MediaJob) skipIfRateLimited() bool {
	until, ok := w.Cooldown.Until(time.Now())
	if ok {
		applog.Info(context.Background(), "Drive cooling down; keep media job pending", "component", applog.ComponentMedia, "asset", "preview", "driveId", generationDriveID(w.Drive), "until", until.Format(time.RFC3339))
	}
	return ok
}

func (w *MediaJob) pauseForRateLimit(err error, step, title string) bool {
	wait, ok := drives.RateLimitRetryAfter(err)
	if !ok {
		return false
	}
	until := pauseDrive(w.Cooldown, wait, w.RateLimitCooldown)
	w.notifyCooldown()
	applog.Warn(context.Background(), "Drive rate-limited; media job paused", err, "component", applog.ComponentMedia, "asset", "preview", "driveId", w.Drive.ID(), "stage", step, "video", title, "until", until.Format(time.RFC3339))
	return true
}

func (w *MediaJob) pauseForRecoverableError(err error, step, title string) bool {
	if w.pauseForRateLimit(err, step, title) {
		return true
	}
	if !driveErrorShouldCooldown(w.Drive, err) {
		return false
	}
	until := pauseDrive(w.Cooldown, 0, w.RateLimitCooldown)
	w.notifyCooldown()
	applog.Warn(context.Background(), "Transient media source error; drive cooling down", err, "component", applog.ComponentMedia, "asset", "preview", "driveId", w.Drive.ID(), "stage", step, "video", title, "until", until.Format(time.RFC3339))
	return true
}

func (w *ThumbnailJob) skipIfRateLimited() bool {
	until, ok := w.Cooldown.Until(time.Now())
	if ok {
		applog.Info(context.Background(), "Drive cooling down; keep thumbnail pending", "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "until", until.Format(time.RFC3339))
	}
	return ok
}

// pauseForProviderError shares provider cooldowns with metadata work without
// consuming thumbnail retries.
func (w *ThumbnailJob) pauseForProviderError(err error, step, title string) bool {
	wait, limited := drives.RateLimitRetryAfter(err)
	if !limited && !driveErrorShouldCooldown(w.Drive, err) {
		return false
	}
	until := pauseDrive(w.Cooldown, wait, w.RateLimitCooldown)
	w.notifyCooldown()
	applog.Warn(context.Background(), "Provider error cooldown", err, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "stage", step, "video", title, "until", until.Format(time.RFC3339))
	return true
}

func (w *ThumbnailJob) pauseForRecoverableError(ctx context.Context, v *catalog.Video, err error, step string) bool {
	title := ""
	videoID := ""
	if v != nil {
		title = v.Title
		videoID = v.ID
	}
	if isRateLimitError(err) {
		return w.pauseForProviderError(err, step, title)
	}
	if !driveErrorShouldCooldown(w.Drive, err) {
		return false
	}
	failures := 1
	if w.Catalog != nil && videoID != "" {
		count, countErr := w.Catalog.IncrementThumbnailFailuresForSource(ctx, v)
		if countErr != nil {
			applog.Warn(ctx, "Transient media source error count failed", countErr, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", w.Drive.ID(), "videoId", videoID, "stage", step, "video", title)
		} else {
			failures = count
		}
	}
	if failures >= defaultThumbTransientMediaMaxFailures {
		applog.Warn(ctx, "Transient media source error reached retry limit", err, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", w.Drive.ID(), "videoId", videoID, "stage", step, "video", title, "failures", failures, "maxFailures", defaultThumbTransientMediaMaxFailures)
		return false
	}
	applog.Warn(ctx, "Retry transient media source error", nil, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", w.Drive.ID(), "videoId", videoID, "stage", step, "video", title, "failures", failures, "maxFailures", defaultThumbTransientMediaMaxFailures)
	return w.pauseForProviderError(err, step, title)
}

// pauseDrive pauses the drive for the provider's retry time, or for the
// job's configured cooldown when the provider gave none.
func pauseDrive(cooldown *tasklimit.Cooldown, retryAfter, configured time.Duration) time.Time {
	wait := retryAfter
	if wait <= 0 {
		wait = configured
	}
	if wait <= 0 {
		wait = drives.DefaultCooldown
	}
	return cooldown.Pause(time.Now(), wait)
}

func driveErrorShouldCooldown(d drives.Drive, err error) bool {
	return d != nil && drives.ShouldCooldown(d.Kind(), err)
}

// Run generates a missing cover for v. It reports StepPaused when v stays
// pending because the drive is cooling down or the task was interrupted,
// StepUnsettled when the cover finished without obtaining a duration or
// saving metadata so later duration steps do not immediately re-probe the same
// source, and StepSettled otherwise.
func (w *ThumbnailJob) Run(ctx context.Context, v *catalog.Video) generation.StepOutcome {
	if w.skipIfRateLimited() {
		return generation.StepPaused
	}
	if w.Catalog == nil || v == nil || v.ID == "" || v.Hidden || v.ThumbnailURL != "" {
		return generation.StepSettled
	}
	ctx = applog.WithFields(applog.NewTask(ctx, applog.ComponentMedia, generationDriveID(w.Drive)), applog.Fields{VideoID: v.ID, FileID: v.FileID, Stage: "thumbnail"})
	_ = w.Catalog.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{ExpectedSource: v, ThumbnailStatus: "pending"})
	input, err := resolveGenerationInput(ctx, w.Drive, v.FileID)
	if err != nil {
		if ctx.Err() != nil {
			return generation.StepPaused
		}
		if w.pauseForRecoverableError(ctx, v, err, "streamURL") {
			return generation.StepPaused
		}
		applog.Error(ctx, "Thumbnail stream link failed: "+v.Title, err, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "videoId", v.ID, "fileId", v.FileID, "stage", "streamURL")
		_ = w.Catalog.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{ExpectedSource: v, ThumbnailStatus: "failed"})
		if v.DurationSeconds <= 0 {
			return generation.StepUnsettled
		}
		return generation.StepSettled
	}
	defer input.Close()
	probeOutcome := w.probeDuration(ctx, v, input)
	if probeOutcome == generation.StepPaused {
		return generation.StepPaused
	}

	if err := w.generateThumbnailWithFallback(ctx, v, input); err != nil {
		if ctx.Err() != nil {
			return generation.StepPaused
		}
		if w.pauseForRecoverableError(ctx, v, err, "generate") {
			return generation.StepPaused
		}
		applog.Error(ctx, "Thumbnail generation failed: "+v.Title, err, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "videoId", v.ID, "fileId", v.FileID, "stage", "generate")
		_ = w.Catalog.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{ExpectedSource: v, ThumbnailStatus: "failed"})
		if probeOutcome == generation.StepUnsettled {
			return generation.StepUnsettled
		}
		return generation.StepSettled
	}
	if probeOutcome == generation.StepUnsettled {
		return generation.StepUnsettled
	}
	return generation.StepSettled
}

func (w *ThumbnailJob) generateThumbnailFromLink(ctx context.Context, v *catalog.Video, link *drives.StreamLink, duration float64) error {
	var local string
	if staged, ok := w.Gen.(stagedThumbnailGenerator); ok {
		tmpPath, err := staged.GenerateThumbnailTemp(ctx, link, duration)
		if err != nil {
			return err
		}
		if err := persistence.RLockContext(ctx); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		defer persistence.RUnlock()
		ctx = context.WithoutCancel(ctx)
		local, err = staged.MoveThumbnailToLocal(tmpPath, v.ID)
		if err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
	} else {
		persistence.RLock()
		defer persistence.RUnlock()
		var err error
		local, err = w.Gen.GenerateThumbnail(ctx, link, v.ID, duration)
		if err != nil {
			return err
		}
	}
	if err := w.Catalog.SaveGeneratedThumbnailForSource(ctx, v); err != nil {
		_ = os.Remove(local)
		applog.Error(ctx, "Save thumbnail metadata failed: "+v.Title, err, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "videoId", v.ID, "stage", "save")
		return nil
	}
	v.ThumbnailURL = "/p/thumb/" + v.ID
	applog.Info(ctx, "Thumbnail ready: "+v.Title, "component", applog.ComponentMedia, "asset", "thumbnail", "driveId", generationDriveID(w.Drive), "videoId", v.ID)
	return nil
}

func (w *ThumbnailJob) generateThumbnailWithFallback(ctx context.Context, v *catalog.Video, input *generationInput) error {
	duration := float64(v.DurationSeconds)
	return input.run(ctx, func(ctx context.Context, link *drives.StreamLink) error {
		err := w.generateThumbnailFromLink(ctx, v, link, duration)
		if input.source == nil {
			return w.retryThumbnailWithFreshOriginal(ctx, v, err, duration)
		}
		return err
	})
}

func (w *ThumbnailJob) retryThumbnailWithFreshOriginal(ctx context.Context, v *catalog.Video, cause error, duration float64) error {
	if cause == nil || w.Drive == nil || w.Drive.Kind() != "p115" || !directMediaLinkRefreshAllowed(cause) {
		return cause
	}
	refreshed, err := w.Drive.StreamURL(ctx, v.FileID)
	if err != nil {
		return err
	}
	return w.generateThumbnailFromLink(ctx, v, refreshed, duration)
}

// Run performs v's media job: one pass over the teaser segments yields the
// perceptual signature, the teaser while previews are enabled, and the
// thumbnail the job owns. It reports StepPaused when v stays pending because
// the drive is cooling down or the task was interrupted, StepUnsettled when
// the source could not be resolved or probed cleanly so later steps do not
// immediately re-hit the same source, and StepSettled otherwise.
func (w *MediaJob) Run(ctx context.Context, v *catalog.Video) generation.StepOutcome {
	if w.skipIfRateLimited() {
		return generation.StepPaused
	}
	previews := w.enabled()
	if v == nil || !v.MediaWants(previews).Any() {
		return generation.StepSettled
	}
	ctx = applog.WithFields(applog.NewTask(ctx, applog.ComponentMedia, generationDriveID(w.Drive)), applog.Fields{VideoID: v.ID, FileID: v.FileID, Stage: "preview"})
	// An interrupted task is neither a media failure nor a provider cooldown:
	// the video stays pending and is retried once its context allows it.
	input, err := resolveGenerationInput(ctx, w.Drive, v.FileID)
	if err != nil {
		if ctx.Err() != nil {
			return generation.StepPaused
		}
		if w.pauseForRecoverableError(err, "streamURL", v.Title) {
			return generation.StepPaused
		}
		applog.Error(ctx, "Media stream link failed: "+v.Title, err, w.logArgs(v, "streamURL")...)
		w.failMedia(ctx, v, v.MediaWants(previews))
		if v.ThumbnailURL == "" || v.DurationSeconds <= 0 {
			return generation.StepUnsettled
		}
		return generation.StepSettled
	}
	defer input.Close()

	// Metadata failures do not prevent a teaser with the unknown-duration
	// plan, but a signature needs the duration.
	duration, probeErr := input.probe(ctx, func(ctx context.Context, link *drives.StreamLink) (float64, error) {
		return probeSourceDuration(ctx, w.Catalog, v, w.Gen, link)
	})
	if probeErr != nil {
		if ctx.Err() != nil {
			return generation.StepPaused
		}
		if w.pauseForRecoverableError(probeErr, "probe", v.Title) {
			return generation.StepPaused
		}
		applog.Error(ctx, "Media duration probe failed: "+v.Title, probeErr, w.logArgs(v, "probe")...)
	}
	// The probe stores the duration on v, which decides the signature.
	wants := v.MediaWants(previews)
	if !wants.Any() {
		// A pending job for a video too short to sample has nothing to do
		// until previews are enabled.
		if v.MediaPending() {
			_ = w.Catalog.CompleteMediaForSource(ctx, v, nil)
		}
		return generation.StepSettled
	}

	// The job owns covers it generated and renews them with every read.
	request := MediaRequest{
		Teaser:        wants.Teaser,
		Thumbnail:     v.GeneratesThumbnail(),
		SkipSignature: !wants.Signature,
	}
	media, err := w.generateMedia(ctx, v, input, duration, request)
	if err != nil {
		if ctx.Err() != nil {
			return generation.StepPaused
		}
		if w.pauseForRecoverableError(err, "generate", v.Title) {
			return generation.StepPaused
		}
		applog.Error(ctx, "Media generation failed: "+v.Title, err, w.logArgs(v, "generate")...)
		w.failMedia(ctx, v, wants)
		if probeErr != nil && v.ThumbnailURL != "" {
			return generation.StepUnsettled
		}
		return generation.StepSettled
	}

	// The outputs exist; saving them is cheaper than discarding finished work.
	ctx = context.WithoutCancel(ctx)
	persistence.RLock()
	defer persistence.RUnlock()
	if media.TeaserPath != "" {
		w.saveTeaser(ctx, v, media.TeaserPath)
	}
	w.completeMedia(ctx, v, wants, duration, media)
	if media.ThumbnailPath != "" {
		w.saveThumbnail(ctx, v, media.ThumbnailPath)
	}
	applog.Info(ctx, fmt.Sprintf("Media ready: %s (duration=%.1fs teaser=%v sampled=%v thumbnail=%v)",
		v.Title, duration, media.TeaserPath != "", media.Signature != nil, media.ThumbnailPath != ""),
		"component", applog.ComponentMedia, "asset", "preview", "driveId", generationDriveID(w.Drive), "videoId", v.ID)
	if probeErr != nil && v.ThumbnailURL != "" {
		return generation.StepUnsettled
	}
	return generation.StepSettled
}

func (w *MediaJob) logArgs(v *catalog.Video, stage string) []any {
	return []any{"component", applog.ComponentMedia, "asset", "preview", "driveId", generationDriveID(w.Drive), "videoId", v.ID, "fileId", v.FileID, "stage", stage}
}

// completeMedia settles the job once its segments were read. A signature
// missing planned windows is kept and read again by maintenance until it is
// complete, since a fallback window cannot be compared with other videos. A
// video long enough to sign whose segments could not be sampled fails the job
// so a retry admits it again. Any other due job is done, including one for a
// video too short to sign. A teaser generated for a job that was not due
// leaves the job and its signature as they are.
func (w *MediaJob) completeMedia(ctx context.Context, v *catalog.Video, wants catalog.MediaWants, duration float64, media Media) {
	var err error
	switch signature := media.Signature; {
	case signature != nil && !media.SignatureComplete:
		err = w.Catalog.CompletePartialMediaForSource(ctx, v, signature)
	case signature != nil:
		err = w.Catalog.CompleteMediaForSource(ctx, v, signature)
	case wants.Signature && secondsDuration(duration) >= mediasig.MinDuration:
		err = w.Catalog.MarkMediaFailedForSource(ctx, v)
	case v.MediaPending():
		err = w.Catalog.CompleteMediaForSource(ctx, v, nil)
	}
	if err != nil {
		applog.Warn(ctx, "Save media signature failed: "+v.Title, err, w.logArgs(v, "signature")...)
	}
}

// failMedia settles a failed media job so the video is not taken again until
// a retry resets it. A failed renewal keeps the teaser the video already has.
func (w *MediaJob) failMedia(ctx context.Context, v *catalog.Video, wants catalog.MediaWants) {
	if wants.Teaser && v.PreviewStatus != "ready" {
		_ = w.Catalog.UpdatePreviewForSource(ctx, v, "", "failed")
	}
	if v.MediaPending() {
		_ = w.Catalog.MarkMediaFailedForSource(ctx, v)
	}
}

func (w *MediaJob) saveTeaser(ctx context.Context, v *catalog.Video, path string) {
	local, err := w.Gen.MoveToLocal(path, v.ID)
	if err != nil {
		_ = os.Remove(path)
		applog.Error(ctx, "Preview file move failed: "+v.Title, err, w.logArgs(v, "move")...)
		if v.PreviewStatus != "ready" {
			_ = w.Catalog.UpdatePreviewForSource(ctx, v, "", "failed")
		}
		return
	}
	reference := filepath.Base(local)
	if err := w.Catalog.UpdatePreviewForSource(ctx, v, reference, "ready"); err != nil {
		w.discardUnsavedTeaser(ctx, v.ID, local)
		applog.Error(ctx, "Save preview metadata failed: "+v.Title, err, w.logArgs(v, "save")...)
		return
	}
	if previous, ok := localpath.Managed(filepath.Dir(local), v.PreviewLocal); ok {
		removePreviousLocalTeaser(ctx, previous, local)
	}
	v.PreviewLocal, v.PreviewStatus = reference, "ready"
}

func (w *MediaJob) saveThumbnail(ctx context.Context, v *catalog.Video, path string) {
	local, err := w.Gen.MoveThumbnailToLocal(path, v.ID)
	if err != nil {
		_ = os.Remove(path)
		applog.Error(ctx, "Thumbnail file move failed: "+v.Title, err, w.logArgs(v, "thumbnail")...)
		return
	}
	if err := w.Catalog.SaveGeneratedThumbnailForSource(ctx, v); err != nil {
		_ = os.Remove(local)
		applog.Error(ctx, "Save thumbnail metadata failed: "+v.Title, err, w.logArgs(v, "thumbnail")...)
		return
	}
	v.ThumbnailURL = "/p/thumb/" + v.ID
}

func (w *MediaJob) generateMedia(ctx context.Context, v *catalog.Video, input *generationInput, duration float64, request MediaRequest) (Media, error) {
	var media Media
	err := input.run(ctx, func(ctx context.Context, link *drives.StreamLink) error {
		var err error
		if input.source == nil {
			media, err = w.generateMediaFromOriginal(ctx, v, link, duration, request)
		} else {
			media, err = w.Gen.Generate(ctx, link, duration, request)
		}
		return err
	})
	return media, err
}

func (w *MediaJob) generateMediaFromOriginal(ctx context.Context, v *catalog.Video, link *drives.StreamLink, duration float64, request MediaRequest) (Media, error) {
	gen, ok := w.Gen.(refreshingMediaGenerator)
	if !ok || w.Drive == nil || w.Drive.Kind() != "p115" {
		return w.Gen.Generate(ctx, link, duration, request)
	}
	return gen.GenerateWithLinkRefresh(ctx, link, duration, request, func(ctx context.Context) (*drives.StreamLink, error) {
		return w.Drive.StreamURL(ctx, v.FileID)
	})
}

func isRateLimitError(err error) bool {
	_, ok := drives.RateLimitRetryAfter(err)
	return ok
}

// discardUnsavedTeaser removes a teaser whose metadata write was rejected.
// MoveToLocal writes the stable per-video path, so the row may still reference
// that file. A source update that keeps the reference keeps the same bytes;
// one that changes the content clears the reference first.
func (w *MediaJob) discardUnsavedTeaser(ctx context.Context, videoID, local string) {
	current, err := w.Catalog.GetVideo(ctx, videoID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		if referenced, ok := localpath.Managed(filepath.Dir(local), current.PreviewLocal); ok &&
			filepath.Clean(referenced) == filepath.Clean(local) {
			return
		}
	}
	removePreviousLocalTeaser(ctx, local, "")
}

func removePreviousLocalTeaser(ctx context.Context, previous, current string) {
	if previous == "" {
		return
	}
	if filepath.Clean(previous) == filepath.Clean(current) {
		return
	}
	if err := os.Remove(previous); err != nil && !os.IsNotExist(err) {
		applog.Warn(ctx, "Remove old local teaser failed", err, "component", applog.ComponentMedia, "asset", "preview", "path", previous)
	}
}

func (w *MediaJob) notifyCooldown() {
	if w.OnCooldown != nil {
		w.OnCooldown()
	}
}

func (w *ThumbnailJob) notifyCooldown() {
	if w.OnCooldown != nil {
		w.OnCooldown()
	}
}

// --- utils ---

func buildHeaders(h map[string][]string) string {
	if len(h) == 0 {
		return ""
	}
	var sb strings.Builder
	for k, vs := range h {
		if strings.EqualFold(k, "User-Agent") ||
			strings.EqualFold(k, "Authorization") ||
			strings.EqualFold(k, "Proxy-Authorization") ||
			strings.EqualFold(k, "Cookie") {
			continue
		}
		for _, v := range vs {
			sb.WriteString(k)
			sb.WriteString(": ")
			sb.WriteString(v)
			sb.WriteString("\r\n")
		}
	}
	return sb.String()
}
