package scriptcrawler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/fingerprint"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/persistence"
)

const defaultUserAgent = "Mozilla/5.0 (compatible; 91-scriptcrawler/3.0)"

type ImportOutcome string

const (
	ImportAdded     ImportOutcome = "added"
	ImportKnown     ImportOutcome = "known"
	ImportDuplicate ImportOutcome = "duplicate"
	ImportFailed    ImportOutcome = "failed"
)

type ImporterConfig struct {
	Driver                                               *Driver
	Catalog                                              *catalog.Catalog
	CrawlerName, FFmpegPath, FFprobePath, CommonThumbDir string
	FFmpegThreads                                        int
	HTTPClient                                           *http.Client
	DownloadTimeout                                      time.Duration
	DownloadStallTimeout                                 time.Duration
	OnVideoImported                                      func(videoID string)
}

type Importer struct {
	cfg         ImporterConfig
	hlsCapsOnce sync.Once
	hlsCaps     ffmpegHLSCapabilities
}

// PreparedImport holds downloaded and analyzed staged files ready to be
// admitted and published in discovery order via CommitImport.
type PreparedImport struct {
	item                 Item
	sourceID             string
	video                *catalog.Video
	probedDuration       float64
	videoPartPath        string
	videoFinalPath       string
	thumbPartPath        string
	thumbFinalPath       string
	commonThumbPartPath  string
	commonThumbFinalPath string
	stagedFiles          []string
	tagAssignments       []catalog.TagAssignment
	crawlerTagLabel      string
	nearMatch            *nearDuplicateMatch
	extractedSig         *mediasig.Signature
	sigComplete          bool
	likelySkip           bool
	cleaned              bool
}

// Cleanup removes any remaining staged .part files if this preparation is
// discarded or fails to commit.
func (p *PreparedImport) Cleanup() {
	if p == nil || p.cleaned {
		return
	}
	p.cleaned = true
	for _, f := range p.stagedFiles {
		if f != "" {
			_ = os.Remove(f)
		}
	}
}

// Import uses downloadCtx only to acquire the video. Processing a complete
// video belongs to the task lifetime, including generation and upload, so a
// request to stop crawling cannot interrupt it. Hard cancellation still can.
func (c *Importer) Import(downloadCtx, ctx context.Context, item Item) (ImportOutcome, error) {
	prepared, outcome, err := c.PrepareImport(downloadCtx, ctx, item)
	if err != nil || prepared == nil {
		return outcome, err
	}
	return c.CommitImport(ctx, prepared)
}

// PrepareImport executes the heavy, side-effect-free acquisition and analysis
// phase (download to .part, ffprobe, sampled fingerprint, thumbnail staging,
// perceptual signature extraction) without committing catalog rows so
// concurrent download workers never race canonical admission order.
func (c *Importer) PrepareImport(downloadCtx, ctx context.Context, item Item) (*PreparedImport, ImportOutcome, error) {
	if err := validateItem(item, Candidate{DiscoveryKey: item.DiscoveryKey}); err != nil {
		return nil, ImportFailed, err
	}
	sourceID := item.SourceID
	videoID := importVideoID(c.cfg.Driver.ID(), sourceID)
	known, err := c.cfg.Catalog.KnownCrawlerCandidates(ctx, c.cfg.Driver.ID(), []catalog.CrawlerIdentity{{DiscoveryKey: item.DiscoveryKey, SourceID: sourceID}})
	if err != nil {
		return nil, ImportFailed, err
	}
	if known[item.DiscoveryKey] {
		if err := c.cfg.Catalog.BindCrawlerDiscovery(ctx, c.cfg.Driver.ID(), item.DiscoveryKey, sourceID); err != nil {
			return nil, ImportFailed, err
		}
		return nil, ImportKnown, nil
	}

	videoExt := detectVideoExt(item.Media.URL)
	fileStem := mediaFileStem(sourceID)
	videoFile := fileStem + videoExt
	videoPath, err := c.cfg.Driver.VideoPath(videoFile)
	if err != nil {
		return nil, ImportFailed, err
	}
	videoPartPath := videoPath + ".part"
	size, err := c.materializeMediaPart(downloadCtx, item.Media, videoPartPath)
	if err != nil {
		return nil, ImportFailed, fmt.Errorf("video: %w", err)
	}
	prepared := &PreparedImport{
		item:           item,
		sourceID:       sourceID,
		videoPartPath:  videoPartPath,
		videoFinalPath: videoPath,
		stagedFiles:    []string{videoPartPath},
	}
	handedOff := false
	defer func() {
		if !handedOff {
			prepared.Cleanup()
		}
	}()

	probedDuration, err := c.probeDownloadedVideo(ctx, videoPartPath)
	if err != nil {
		return nil, ImportFailed, fmt.Errorf("video invalid: %w", err)
	}
	if mediaasset.PlausibleMediaDuration(size, probedDuration) {
		prepared.probedDuration = probedDuration
	}

	now := time.Now()
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = sourceID
	}
	author := strings.TrimSpace(item.Author)
	durationSeconds := item.DurationSeconds
	if durationSeconds <= 0 && prepared.probedDuration > 0 {
		if secs, ok := mediaasset.StoredDurationSeconds(size, prepared.probedDuration); ok {
			durationSeconds = secs
		}
	}

	v := &catalog.Video{
		ID:              videoID,
		DriveID:         c.cfg.Driver.ID(),
		FileID:          videoFile,
		FileName:        videoFile,
		Title:           title,
		Author:          author,
		DurationSeconds: durationSeconds,
		Size:            size,
		Ext:             strings.TrimPrefix(videoExt, "."),
		PreviewStatus:   "pending",
		PublishedAt:     now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	sampled, err := fingerprint.ComputeLocalFile(ctx, videoPartPath, size)
	if err != nil {
		return nil, ImportFailed, fmt.Errorf("fingerprint: %w", err)
	}
	v.SampledSHA256 = sampled
	v.FingerprintStatus = "ready"
	prepared.video = v

	// Fast read-only pre-checks avoid downloading thumbnails or running
	// perceptual signature extraction for already-known exact duplicates or
	// blacklisted content. Final admission still happens atomically in
	// discovery order inside CommitImport.
	if duplicate, err := c.cfg.Catalog.FindEquivalentVideo(ctx, v); err == nil && duplicate != nil {
		prepared.likelySkip = true
		handedOff = true
		return prepared, "", nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, ImportFailed, fmt.Errorf("duplicate lookup: %w", err)
	}
	if blacklisted, err := c.cfg.Catalog.HasBlacklistedContent(ctx, v); err != nil {
		return nil, ImportFailed, fmt.Errorf("blacklist lookup: %w", err)
	} else if blacklisted {
		prepared.likelySkip = true
		handedOff = true
		return prepared, "", nil
	}

	// 标签策略：
	//   1. 脚本返回的 tags 只挂已存在的标签，不自动创建新标签 → source=crawler；
	//   2. 规则引擎按标题/文件名/作者匹配已有标签池 → source=auto；
	//   3. 视频成功入库后才确保并强制挂载爬虫名标签（不受人工锁定影响）。
	prepared.tagAssignments = c.resolveTagAssignments(ctx, item.Tags, title, videoFile, author)
	prepared.crawlerTagLabel = c.crawlerTagName()

	// Stage optional thumbnail and normalized JPEG alongside the staged video
	// so neither appears in final directories until catalog admission commits.
	thumbReady := false
	if item.Thumbnail != nil {
		thumbFile := fileStem + detectThumbExt(item.Thumbnail.URL)
		if dst, pathErr := c.cfg.Driver.ThumbPath(thumbFile); pathErr == nil {
			part := dst + ".part"
			prepared.stagedFiles = append(prepared.stagedFiles, part)
			if _, err := c.materializeMediaPart(ctx, *item.Thumbnail, part); err != nil {
				applog.Warn(ctx, "thumbnail download failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", videoID, "stage", "import", "source_id", sourceID)
			} else {
				prepared.thumbPartPath = part
				prepared.thumbFinalPath = dst
				if c.cfg.CommonThumbDir != "" {
					if err := os.MkdirAll(c.cfg.CommonThumbDir, 0o755); err != nil {
						applog.Warn(ctx, "common thumbs mkdir failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "stage", "import")
					} else {
						commonDst := mediaasset.ThumbnailPathInDir(c.cfg.CommonThumbDir, videoID)
						commonPart := commonDst + ".part"
						prepared.stagedFiles = append(prepared.stagedFiles, commonPart)
						if err := mediaasset.NormalizeThumbnailJPEG(prepared.thumbPartPath, commonPart); err != nil {
							applog.Warn(ctx, "normalize thumbnail failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", videoID, "stage", "import", "source_id", sourceID)
						} else {
							prepared.commonThumbPartPath = commonPart
							prepared.commonThumbFinalPath = commonDst
							thumbReady = true
						}
					}
				}
			}
		}
	}
	if thumbReady {
		v.ThumbnailURL, v.ThumbnailSource = catalog.GeneratedThumbnailURL(v.ID), catalog.ThumbnailProvided
	}

	nearMatch, extractedSig, sigComplete, err := c.findNearDuplicateWithSignature(ctx, v, videoPartPath, prepared.probedDuration)
	if err != nil {
		return nil, ImportFailed, fmt.Errorf("near duplicate lookup: %w", err)
	}
	prepared.nearMatch = nearMatch
	prepared.extractedSig = extractedSig
	prepared.sigComplete = sigComplete

	handedOff = true
	return prepared, "", nil
}

// CommitImport atomically admits a prepared import into SQLite, publishes its
// staged files, and attaches tags. Callers invoke CommitImport in discovery
// order so canonical duplicate ownership matches serial execution.
func (c *Importer) CommitImport(ctx context.Context, p *PreparedImport) (ImportOutcome, error) {
	if p == nil || p.video == nil {
		return ImportFailed, errors.New("missing prepared import")
	}
	keepStaged := false
	defer func() {
		if !keepStaged {
			p.Cleanup()
		}
	}()

	v := p.video
	sourceID := p.sourceID

	// Re-check near-duplicate against videos committed while this item was
	// downloading concurrently (reusing extractedSig when available to avoid
	// decoding media twice).
	nearMatch := p.nearMatch
	extractedSig := p.extractedSig
	sigComplete := p.sigComplete
	if !p.likelySkip && nearMatch == nil {
		if extractedSig != nil {
			var err error
			nearMatch, err = c.matchNearDuplicateSignature(ctx, v, extractedSig)
			if err != nil {
				return ImportFailed, fmt.Errorf("near duplicate lookup: %w", err)
			}
		} else {
			var err error
			nearMatch, extractedSig, sigComplete, err = c.findNearDuplicateWithSignature(ctx, v, p.videoPartPath, p.probedDuration)
			if err != nil {
				return ImportFailed, fmt.Errorf("near duplicate lookup: %w", err)
			}
		}
	}

	// Coordinate only the short atomic admission and staged-to-final publish
	// boundary under persistence.RLock so backups never observe half-published state.
	if err := persistence.RLockContext(ctx); err != nil {
		return ImportFailed, err
	}
	admitOpts := catalog.CrawlerAdmissionOptions{
		Signature:         extractedSig,
		SignatureComplete: sigComplete,
	}
	if nearMatch != nil && nearMatch.video != nil {
		// Ingress keeps the admitted copy even when the new file is larger: it
		// may already be uploaded, shared or referenced. Only maintenance merges
		// existing rows, where the larger file survives.
		admitOpts.NearDuplicate = nearMatch.video
		admitOpts.NearDuplicateEvidence = nearMatch.evidence(nearMatch.video.ID, nearMatch.video.ID, "keep_existing")
	}
	admitOutcome, admitErr := c.cfg.Catalog.AdmitCrawlerVideo(ctx, v, sourceID, p.item.DiscoveryKey, admitOpts)
	if admitErr != nil {
		persistence.RUnlock()
		if admitOpts.NearDuplicate != nil {
			return ImportFailed, fmt.Errorf("record near duplicate: %w", admitErr)
		}
		return ImportFailed, admitErr
	}
	switch admitOutcome {
	case catalog.CrawlerAdmissionKnown:
		persistence.RUnlock()
		return ImportKnown, nil
	case catalog.CrawlerAdmissionDuplicate, catalog.CrawlerAdmissionBlacklisted:
		persistence.RUnlock()
		return ImportDuplicate, nil
	case catalog.CrawlerAdmissionAdded:
		// Publish staged files atomically now that catalog ownership is committed.
		if err := publishStagedFile(p.videoPartPath, p.videoFinalPath); err != nil {
			// Compensate the committed admission so the video is never left
			// permanently marked imported without a backing media file.
			rollbackCtx := context.WithoutCancel(ctx)
			if rollbackErr := c.cfg.Catalog.RollbackCrawlerAdmission(rollbackCtx, v.ID, c.cfg.Driver.ID(), sourceID, p.item.DiscoveryKey); rollbackErr != nil {
				keepStaged = true
				applog.Error(ctx, "rollback crawler admission after publish failure failed; retaining staged file for startup reconciliation", rollbackErr,
					"component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", v.ID, "stage", "import")
			}
			persistence.RUnlock()
			return ImportFailed, fmt.Errorf("publish video: %w", err)
		}
		if p.thumbPartPath != "" && p.thumbFinalPath != "" {
			if err := publishStagedFile(p.thumbPartPath, p.thumbFinalPath); err != nil {
				applog.Warn(ctx, "publish raw thumbnail failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", v.ID, "stage", "import")
				_ = os.Remove(p.thumbPartPath)
			}
		}
		if p.commonThumbPartPath != "" && p.commonThumbFinalPath != "" {
			if err := publishStagedFile(p.commonThumbPartPath, p.commonThumbFinalPath); err != nil {
				applog.Warn(ctx, "publish common thumbnail failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", v.ID, "stage", "import")
				_ = os.Remove(p.commonThumbPartPath)
			}
		}
		keepStaged = true
		persistence.RUnlock()
	default:
		persistence.RUnlock()
		return ImportFailed, fmt.Errorf("unexpected crawler admission outcome: %s", admitOutcome)
	}

	if len(p.tagAssignments) > 0 {
		if _, err := c.cfg.Catalog.AddVideoTagAssignments(ctx, v.ID, p.tagAssignments); err != nil {
			applog.Warn(ctx, "attach tags failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", v.ID, "stage", "import", "source_id", sourceID)
		} else {
			for _, a := range p.tagAssignments {
				v.Tags = append(v.Tags, a.Label)
			}
		}
	}
	if p.crawlerTagLabel != "" {
		if _, err := c.cfg.Catalog.EnsureCrawlerTagForVideo(ctx, v.ID, p.crawlerTagLabel); err != nil {
			applog.Warn(ctx, "attach crawler tag failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", v.ID, "stage", "import", "source_id", sourceID, "tag", p.crawlerTagLabel)
		} else {
			seenTag := false
			for _, label := range v.Tags {
				if strings.EqualFold(label, p.crawlerTagLabel) {
					seenTag = true
					break
				}
			}
			if !seenTag {
				v.Tags = append(v.Tags, p.crawlerTagLabel)
			}
		}
	}
	if c.cfg.OnVideoImported != nil {
		c.cfg.OnVideoImported(v.ID)
	}
	return ImportAdded, nil
}

func (c *Importer) resolveTagAssignments(ctx context.Context, scriptTags []string, title, videoFile, author string) []catalog.TagAssignment {
	var tagAssignments []catalog.TagAssignment
	tagLabelSeen := map[string]bool{}
	appendAssignment := func(a catalog.TagAssignment) {
		key := strings.ToLower(strings.TrimSpace(a.Label))
		if key == "" || tagLabelSeen[key] {
			return
		}
		tagLabelSeen[key] = true
		tagAssignments = append(tagAssignments, a)
	}
	cleanedTags := cleanStringList(scriptTags)
	if len(cleanedTags) > 0 {
		if canonical, err := c.cfg.Catalog.LookupTagLabels(ctx, cleanedTags); err == nil {
			for _, scriptTag := range cleanedTags {
				if label, ok := canonical[strings.ToLower(scriptTag)]; ok {
					appendAssignment(catalog.TagAssignment{Label: label, Source: "crawler", Evidence: "脚本标签"})
				}
			}
		}
	}
	if matched, err := c.cfg.Catalog.MatchTagAssignments(ctx, title, videoFile, author, ""); err == nil {
		for _, a := range matched {
			appendAssignment(a)
		}
	}
	return tagAssignments
}

func publishStagedFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Cross-device fallback for custom external thumbnail directories.
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".copy"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(out, in, make([]byte, downloadCopyBufferSize))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Remove(src)
	return nil
}

// RestoreRequestedVideos scans only the requested retained local videos after
// the crawl/generation/upload pipeline has finished. Only tombstones that the
// user explicitly removed from the blacklist are eligible.
func (c *Importer) RestoreRequestedVideos(ctx context.Context) (int, error) {
	if c == nil || c.cfg.Driver == nil || c.cfg.Catalog == nil {
		return 0, errors.New("scriptcrawler: restore dependencies not set")
	}
	if err := c.cfg.Driver.Init(ctx); err != nil {
		return 0, fmt.Errorf("scriptcrawler: restore driver init: %w", err)
	}
	requests, err := c.cfg.Catalog.ListCrawlerRestoreRequests(ctx, c.cfg.Driver.ID())
	if err != nil || len(requests) == 0 {
		return 0, err
	}
	return c.RestoreVideos(ctx, requests)
}

// RestoreVideos restores the given preloaded restore requests without re-querying
// the catalog or listing the entire retained videos directory.
func (c *Importer) RestoreVideos(ctx context.Context, requests []catalog.CrawlerRestoreRequest) (int, error) {
	if c == nil || c.cfg.Driver == nil || c.cfg.Catalog == nil {
		return 0, errors.New("scriptcrawler: restore dependencies not set")
	}
	if len(requests) == 0 {
		return 0, nil
	}
	if err := c.cfg.Driver.Init(ctx); err != nil {
		return 0, fmt.Errorf("scriptcrawler: restore driver init: %w", err)
	}

	restored := 0
	var restoreErrors []error
	for _, request := range requests {
		if err := ctx.Err(); err != nil {
			return restored, err
		}
		fileID := strings.TrimSpace(request.FileID)
		if fileID == "" {
			continue
		}
		entry, statErr := c.cfg.Driver.Stat(ctx, fileID)
		if statErr != nil || entry == nil || entry.IsDir || entry.Size <= 0 {
			continue
		}

		video := &catalog.Video{}
		if request.Video != nil {
			copy := *request.Video
			video = &copy
		}
		video.ID = request.ID
		video.DriveID = c.cfg.Driver.ID()
		video.FileID = fileID
		if strings.TrimSpace(video.FileName) == "" {
			video.FileName = strings.TrimSpace(request.FileName)
		}
		if strings.TrimSpace(video.FileName) == "" {
			video.FileName = fileID
		}
		if strings.TrimSpace(video.Title) == "" {
			video.Title = strings.TrimSuffix(video.FileName, filepath.Ext(video.FileName))
		}
		video.Ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(fileID)), ".")
		if request.Size != entry.Size {
			video.SampledSHA256 = ""
			video.FingerprintStatus = "pending"
			video.FingerprintError = ""
		}
		video.Size = entry.Size
		video.ThumbnailURL = ""
		video.PreviewFileID = ""
		video.PreviewLocal = ""
		video.PreviewStatus = "pending"
		if video.CreatedAt.IsZero() {
			video.CreatedAt = entry.ModTime
		}
		// Crawler timestamps are backend-owned. Restoring an older crawler
		// tombstone must not reintroduce a source-supplied publication date.
		video.PublishedAt = video.CreatedAt
		if c.restoreCrawlerThumbnail(ctx, video, fileID) {
			video.ThumbnailURL, video.ThumbnailSource = catalog.GeneratedThumbnailURL(video.ID), catalog.ThumbnailProvided
		}

		sourceID, sourceErr := c.cfg.Catalog.CrawlerSourceForVideo(ctx, c.cfg.Driver.ID(), request.ID)
		if sourceErr != nil && !errors.Is(sourceErr, sql.ErrNoRows) {
			restoreErrors = append(restoreErrors, sourceErr)
			continue
		}
		if sourceID == "" {
			sourceID = strings.TrimPrefix(request.ID, BuildVideoID(c.cfg.Driver.ID(), ""))
			if strings.HasPrefix(sourceID, "v3~") {
				restoreErrors = append(restoreErrors, fmt.Errorf("restore %s: explicit source identity missing", request.ID))
				continue
			}
		}
		if err := c.cfg.Catalog.CompleteCrawlerRestore(ctx, video, sourceID); err != nil {
			restoreErrors = append(restoreErrors, fmt.Errorf("complete restore %s: %w", request.ID, err))
			continue
		}
		restored++
		applog.Info(ctx, "restored retained video", "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", request.ID, "fileId", fileID, "stage", "restore", "size", entry.Size)
	}
	return restored, errors.Join(restoreErrors...)
}

func (c *Importer) restoreCrawlerThumbnail(ctx context.Context, video *catalog.Video, fileID string) bool {
	if video == nil || strings.TrimSpace(c.cfg.CommonThumbDir) == "" {
		return false
	}
	stem := strings.TrimSuffix(fileID, filepath.Ext(fileID))
	for _, ext := range crawlerThumbExts {
		source, err := c.cfg.Driver.ThumbPath(stem + ext)
		if err != nil {
			continue
		}
		info, err := os.Stat(source)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		if err := os.MkdirAll(c.cfg.CommonThumbDir, 0o755); err != nil {
			return false
		}
		if err := mediaasset.NormalizeThumbnailJPEG(source, mediaasset.ThumbnailPathInDir(c.cfg.CommonThumbDir, video.ID)); err != nil {
			applog.Warn(ctx, "restore thumbnail failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", video.ID, "stage", "restore")
			return false
		}
		return true
	}
	return false
}

func (c *Importer) crawlerTagName() string {
	if c == nil {
		return ""
	}
	if v := strings.TrimSpace(c.cfg.CrawlerName); v != "" {
		return v
	}
	if c.cfg.Driver != nil {
		return strings.TrimSpace(c.cfg.Driver.ID())
	}
	return ""
}

// BuildVideoID describes the historical crawler namespace. New imports use
// opaque IDs below and persist their source identity separately in Catalog.
func BuildVideoID(driveID, sourceID string) string { return Kind + "-" + driveID + "-" + sourceID }
func importVideoID(driveID, sourceID string) string {
	return BuildVideoID(driveID, mediaFileStem(sourceID))
}
func mediaFileStem(sourceID string) string {
	sum := sha256.Sum256([]byte(sourceID))
	return "v3~" + hex.EncodeToString(sum[:])
}

func detectVideoExt(rawURL string) string {
	if ext := mediaExt(rawURL, true); ext != "" {
		return ext
	}
	return ".mp4"
}

func detectThumbExt(rawURL string) string {
	if ext := mediaExt(rawURL, false); ext != "" {
		return ext
	}
	return ".jpg"
}

func mediaExt(raw string, video bool) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	value := raw
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u != nil && u.Path != "" {
		value = u.Path
	}
	ext := strings.ToLower(path.Ext(value))
	if video {
		switch ext {
		case ".mp4", ".webm", ".mkv", ".mov", ".m4v", ".flv", ".avi":
			return ext
		}
		return ""
	}
	for _, allowed := range crawlerThumbExts {
		if ext == allowed {
			return ext
		}
	}
	return ""
}

func cleanStringList(in []string) []string {
	out := []string{}
	seen := map[string]struct{}{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		key := strings.ToLower(s)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out
}
