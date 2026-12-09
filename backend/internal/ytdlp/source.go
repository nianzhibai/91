package ytdlp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
	"github.com/nianzhibai/91/backend/internal/persistence"
	"github.com/nianzhibai/91/backend/internal/videoname"
)

// Service implements mediaimport.ConcurrentFileSource for external links resolved
// through yt-dlp, storing Telegram-origin videos inside telegram-local so they
// integrate with TG replies, tagging, and nightly cloud uploads.
type Service struct {
	cat           *catalog.Catalog
	configManager *config.Manager
	ffmpegPath    string
	diskReserve   int64
	runner        Runner
	speeds        *speedTracker
	releaseAPIURL string
	httpClient    *http.Client
	goos          string
	goarch        string

	updateMu    sync.Mutex
	mu          sync.RWMutex
	wakeImports func()
}

type ServiceConfig struct {
	Catalog       *catalog.Catalog
	ConfigManager *config.Manager
	FFmpegPath    string
	DiskReserve   int64
	Runner        Runner
	ReleaseAPIURL string
	HTTPClient    *http.Client
	GOOS          string
	GOARCH        string
}

func NewService(cfg ServiceConfig) *Service {
	runner := cfg.Runner
	if runner == nil {
		runner = &ExecRunner{}
	}
	ffmpeg := strings.TrimSpace(cfg.FFmpegPath)
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	reserve := cfg.DiskReserve
	if reserve <= 0 {
		reserve = 1 << 30
	}
	return &Service{
		cat:           cfg.Catalog,
		configManager: cfg.ConfigManager,
		ffmpegPath:    ffmpeg,
		diskReserve:   reserve,
		runner:        runner,
		speeds:        newSpeedTracker(),
		releaseAPIURL: cfg.ReleaseAPIURL,
		httpClient:    cfg.HTTPClient,
		goos:          cfg.GOOS,
		goarch:        cfg.GOARCH,
	}
}

func (s *Service) SetWake(wake func()) {
	s.mu.Lock()
	s.wakeImports = wake
	s.mu.Unlock()
}

func (s *Service) wake() {
	s.mu.RLock()
	fn := s.wakeImports
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *Service) Settings() config.YTDLP {
	return s.configManager.YTDLPSettings()
}

func (s *Service) Status(ctx context.Context) Status {
	return InspectStatus(ctx, s.Settings())
}

func (s *Service) Available() bool {
	cfg := s.Settings()
	if !cfg.Enabled {
		return false
	}
	if _, ok := s.runner.(*ExecRunner); ok {
		return ResolveBinary(cfg) != ""
	}
	return true
}

func (s *Service) Concurrency() int {
	n := s.Settings().Concurrency
	if n < 1 {
		return 1
	}
	return n
}

func (s *Service) Speed(jobID string, now time.Time) int64 {
	return s.speeds.speed(jobID, now)
}

func (s *Service) Fetch(
	ctx context.Context,
	job *catalog.RemoteUploadJob,
	report func(stage string, downloaded, total int64) error,
) (mediaimport.SourceFile, error) {
	var out mediaimport.SourceFile
	cfg := s.Settings()
	if !cfg.Enabled {
		return out, &mediaimport.SourceError{
			Message:             "yt-dlp 外链解析未启用",
			WaitForAvailability: true,
		}
	}
	src, err := catalog.DecodeYTDLPSource(job)
	if err != nil {
		return out, &mediaimport.SourceError{Message: "外链任务信息无效"}
	}
	u, defaultLabel, err := ValidateTargetURL(ctx, src.URL, cfg.Proxy != "")
	if err != nil {
		return out, &mediaimport.SourceError{Message: err.Error()}
	}
	targetURL := u.String()
	src.URL = targetURL

	if err := report("ytdlp_extracting", 0, 0); err != nil {
		return out, err
	}

	probe, err := s.runner.Probe(ctx, cfg, s.ffmpegPath, targetURL)
	if err != nil {
		applog.Warn(ctx, "yt-dlp metadata probe failed", err, "component", applog.ComponentUpload, "stage", "ytdlp_probe", "taskId", job.ID, "sourceLabel", defaultLabel)
		return out, err
	}
	if probe == nil || len(probe.Entries) == 0 {
		return out, &mediaimport.SourceError{Message: "未从链接中解析到可下载的视频"}
	}

	// Expand multi-video links (e.g. X tweets with multiple videos, small playlists)
	// into sibling jobs attached to the same Telegram receipt. Already-expanded
	// child jobs (src.EntryIndex > 0) select their target entry without re-expanding.
	var entry ProbeEntry
	playlistItem := 0
	if probe.IsPlaylist && len(probe.Entries) > 1 && src.EntryIndex == 0 {
		groupKey := externalGroupKey(src.Origin, targetURL)
		groupTitle := strings.TrimSpace(probe.GroupTitle)
		if groupTitle == "" {
			groupTitle = strings.TrimSpace(probe.Entries[0].Title)
		}
		groupDate := src.GroupDate
		if groupDate <= 0 {
			groupDate = time.Now().Unix()
		}
		entries := make([]catalog.ExternalMediaEntry, 0, len(probe.Entries))
		for i, item := range probe.Entries {
			itemID := job.ID
			if i > 0 {
				var randBytes [12]byte
				if _, rerr := rand.Read(randBytes[:]); rerr != nil {
					return out, rerr
				}
				itemID = "ytdlp-" + hex.EncodeToString(randBytes[:])
			}
			title := entryTitleWithIndex(src.CustomTitle, item.Title, groupTitle, groupDate, i+1, len(probe.Entries))
			entries = append(entries, catalog.ExternalMediaEntry{
				JobID:       itemID,
				URL:         item.URL,
				Extractor:   item.Extractor,
				ExternalID:  item.ID,
				Title:       title,
				SourceLabel: firstNonEmpty(item.SourceLabel, defaultLabel),
			})
		}
		maxPending := s.configManager.TelegramSettings().MaxPendingJobs
		if _, err := s.cat.ExpandYTDLPJob(ctx, job.ID, src, groupKey, groupTitle, groupDate, entries, maxPending); err != nil {
			if errors.Is(err, catalog.ErrRemoteUploadCanceled) {
				return out, catalog.ErrRemoteUploadCanceled
			}
			return out, &mediaimport.SourceError{Message: err.Error()}
		}
		s.wake()
		entry = probe.Entries[0]
		entry.Title = entries[0].Title
		src.URL = entry.URL
		src.Extractor = strings.ToLower(strings.TrimSpace(entry.Extractor))
		src.ExternalID = strings.TrimSpace(entry.ID)
		src.EntryIndex = 1
		src.EntryCount = len(probe.Entries)
		src.GroupKey = groupKey
		src.GroupTitle = groupTitle
		src.GroupDate = groupDate
		if strings.EqualFold(strings.TrimSpace(entry.URL), targetURL) {
			playlistItem = 1
		}
	} else if probe.IsPlaylist && len(probe.Entries) > 1 && src.EntryIndex > 0 {
		selectedIdx := min(src.EntryIndex-1, len(probe.Entries)-1)
		for i, item := range probe.Entries {
			if src.ExternalID != "" && strings.TrimSpace(item.ID) == src.ExternalID {
				selectedIdx = i
				break
			}
		}
		entry = probe.Entries[selectedIdx]
		playlistItem = selectedIdx + 1
	} else {
		entry = probe.Entries[0]
		if entry.URL != "" {
			if nu, _, nerr := ValidateTargetURL(ctx, entry.URL, cfg.Proxy != ""); nerr == nil {
				entry.URL = nu.String()
			}
		}
	}

	if err := validateProbedEntry(entry, cfg); err != nil {
		return out, err
	}

	resolvedTitle := resolveEntryTitle(src, entry, job.CreatedAt)
	sourceLabel := firstNonEmpty(entry.SourceLabel, defaultLabel)

	claim, err := s.cat.ClaimExternalMediaSource(ctx, job.ID, entry.Extractor, entry.ID, resolvedTitle, sourceLabel, &src)
	if err != nil {
		return out, err
	}
	if claim.Duplicate {
		return mediaimport.SourceFile{AlreadyResolved: true}, nil
	}

	downloadURL := firstNonEmpty(entry.URL, targetURL)
	tgCfg := s.configManager.TelegramSettings()
	tgRoot := tgCfg.LocalFilesRoot
	if strings.TrimSpace(tgRoot) == "" {
		return out, &mediaimport.SourceError{
			Message:             "TG 视频存储目录未配置",
			WaitForAvailability: true,
		}
	}

	if err := os.MkdirAll(tgRoot, 0o750); err != nil {
		return out, &mediaimport.SourceError{
			Message:             "无法创建视频存储目录",
			WaitForAvailability: true,
		}
	}

	estimatedSize := entry.Filesize
	if estimatedSize <= 0 {
		estimatedSize = entry.FilesizeApprox
	}
	space, err := s.claimDownloadSpace(cfg, tgRoot, estimatedSize)
	if err != nil {
		return out, err
	}
	defer space.release()

	if err := report("ytdlp_downloading", 0, estimatedSize); err != nil {
		return out, err
	}

	s.speeds.start(job.ID, time.Now())
	defer s.speeds.finish(job.ID)

	var lastReportMu sync.Mutex
	var lastReportAt time.Time
	var lastStage string
	dlResult, err := s.runner.Download(ctx, cfg, s.ffmpegPath, DownloadRequest{
		JobID:        job.ID,
		URL:          downloadURL,
		PlaylistItem: playlistItem,
		CheckDisk:    space.syncAndCheckLow,
	}, func(p Progress) {
		now := time.Now()
		stage := "ytdlp_downloading"
		if p.Status == "finished" {
			stage = "ytdlp_remuxing"
		}
		s.speeds.update(job.ID, p.DownloadedBytes, p.SpeedBytesPerS, now)

		lastReportMu.Lock()
		shouldReport := stage != lastStage || lastReportAt.IsZero() || now.Sub(lastReportAt) >= time.Second
		if shouldReport {
			lastStage = stage
			lastReportAt = now
		}
		lastReportMu.Unlock()

		if shouldReport {
			total := p.TotalBytes
			if total <= 0 {
				total = estimatedSize
			}
			_ = report(stage, p.DownloadedBytes, total)
		}
	})
	if err != nil {
		applog.Warn(ctx, "yt-dlp download failed", err, "component", applog.ComponentUpload, "stage", "ytdlp_download", "taskId", job.ID, "sourceLabel", sourceLabel)
		return out, err
	}
	defer func() {
		if dlResult.TempDir != "" {
			_ = os.RemoveAll(dlResult.TempDir)
		}
	}()

	space.finishDownload()
	if !space.admitDestination(dlResult.Size) {
		return out, errDownloadSpace
	}
	local, destination, err := s.storeDownloadedFile(ctx, job.ID, src, tgRoot, dlResult.FilePath, space.dest)
	if err != nil {
		return out, err
	}

	// Copy thumbnail to a temporary file outside dlResult.TempDir if present so
	// mediaimport can normalize it into common thumbs right before FinalizeRemoteUpload.
	thumbTemp := ""
	if dlResult.ThumbnailPath != "" {
		if copied, cerr := copyThumbnailTemp(dlResult.ThumbnailPath); cerr == nil {
			thumbTemp = copied
		}
	}

	if err := report("ytdlp_downloading", dlResult.Size, dlResult.Size); err != nil {
		if thumbTemp != "" {
			_ = os.Remove(thumbTemp)
		}
		return out, err
	}

	ext := strings.ToLower(filepath.Ext(dlResult.FilePath))
	if ext == "" {
		ext = ".mp4"
	}
	mimeType := mime.TypeByExtension(ext)
	if mimeType == "" {
		mimeType = "video/mp4"
	}
	return mediaimport.SourceFile{
		Name:              "ytdlp-video" + ext,
		MIME:              mimeType,
		Path:              destination,
		DriveID:           telegramstorage.DriveID,
		FileID:            local.FileID,
		Size:              dlResult.Size,
		Title:             resolvedTitle,
		Author:            strings.TrimSpace(entry.Author),
		DurationSeconds:   entry.Duration,
		ThumbnailTempPath: thumbTemp,
		SourceTags:        entry.Tags,
	}, nil
}

// storeDownloadedFile reserves the telegram-local identity, prepares the target
// directory, and moves the finished download into place. Reserving only at commit
// time avoids creating empty group directories during downloads, and retrying on
// os.ErrNotExist handles a concurrent sibling deletion pruning an empty group
// directory between Prepare and moveFileDurable.
func (s *Service) storeDownloadedFile(
	ctx context.Context,
	jobID string,
	src catalog.YTDLPSource,
	tgRoot, srcPath string,
	destClaim *mediaimport.DiskClaim,
) (catalog.TelegramLocalFile, string, error) {
	if err := persistence.RLockContext(ctx); err != nil {
		return catalog.TelegramLocalFile{}, "", err
	}
	defer persistence.RUnlock()

	local, err := s.cat.TelegramLocalFile(ctx, jobID+".media")
	if errors.Is(err, sql.ErrNoRows) {
		groupDir := ""
		if src.GroupKey != "" {
			groupDir = externalGroupDirectory(src.GroupTitle, src.GroupDate, src.GroupKey)
		}
		local, err = s.cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{
			FileID:    jobID + ".media",
			JobID:     jobID,
			Directory: groupDir,
			GroupKey:  src.GroupKey,
		})
	}
	if err != nil {
		return catalog.TelegramLocalFile{}, "", &mediaimport.SourceError{
			Message:             "无法准备视频存储目录",
			WaitForAvailability: true,
		}
	}

	var destination string
	for attempt := 0; attempt < 5; attempt++ {
		destination, err = telegramstorage.Prepare(tgRoot, local)
		if err != nil {
			return catalog.TelegramLocalFile{}, "", &mediaimport.SourceError{
				Message:             "无法准备视频存储目录",
				WaitForAvailability: true,
			}
		}
		moveErr := moveFileDurable(srcPath, destination, destClaim)
		if moveErr == nil {
			return local, destination, nil
		}
		if !errors.Is(moveErr, os.ErrNotExist) {
			break
		}
	}
	return catalog.TelegramLocalFile{}, "", &mediaimport.SourceError{
		Message:             "无法保存下载的视频文件，请检查磁盘空间和目录权限",
		WaitForAvailability: true,
	}
}

var errDownloadSpace = &mediaimport.SourceError{
	Message:             "视频存储目录可用空间不足",
	WaitForAvailability: true,
}

// downloadSpace holds one download's disk claims. yt-dlp writes into the work
// directory and the finished file then moves into Telegram storage, which may
// be another filesystem; there the move is a copy that needs space too.
type downloadSpace struct {
	reserve   int64
	estimate  int64
	workDir   string
	work      *mediaimport.DiskClaim
	destDir   string
	dest      *mediaimport.DiskClaim // nil when destDir shares workDir's filesystem
	available func(string) (int64, error)
}

// claimDownloadSpace admits estimate bytes (0 when unknown) on the work
// filesystem and, when different, on the destination filesystem. While yt-dlp
// runs, syncWritten() trims work's pending bytes by what is already on disk so
// concurrent imports do not count written bytes twice.
func (s *Service) claimDownloadSpace(cfg config.YTDLP, destDir string, estimate int64) (*downloadSpace, error) {
	space := &downloadSpace{
		reserve:   s.diskReserve,
		estimate:  max(estimate, 0),
		workDir:   workRoot(cfg),
		destDir:   destDir,
		available: mediaimport.AvailableBytes,
	}
	if err := os.MkdirAll(space.workDir, 0o750); err != nil {
		return nil, &mediaimport.SourceError{
			Message:             "无法创建 yt-dlp 临时下载目录",
			WaitForAvailability: true,
		}
	}
	var err error
	if space.work, err = mediaimport.ClaimDisk(space.workDir); err != nil {
		return nil, errDownloadSpace
	}
	same, err := mediaimport.SameFilesystem(space.workDir, destDir)
	if err == nil && !same {
		space.dest, err = mediaimport.ClaimDisk(destDir)
	}
	if err != nil || !space.admit(space.work, space.workDir, space.estimate) ||
		(space.dest != nil && !space.admit(space.dest, destDir, space.estimate)) {
		space.release()
		return nil, errDownloadSpace
	}
	return space, nil
}

func (d *downloadSpace) admit(claim *mediaimport.DiskClaim, dir string, n int64) bool {
	available, err := d.available(dir)
	return err == nil && claim.Admit(available, n, d.reserve)
}

// syncWritten updates work's remaining pending bytes against what yt-dlp has
// already written to disk. Merging separate video+audio streams briefly peaks
// near 2x the final size after downloaded bytes reach estimate (when pending
// hits 0); we intentionally reserve 1x estimate to avoid over-rejecting
// single-stream sites and small disks, relying on live reserve polling to abort
// and retry if concurrent writes consume that brief remux headroom.
func (d *downloadSpace) syncWritten(onDisk int64) {
	d.work.SetPending(d.estimate - max(onDisk, 0))
}

// low reports whether the work filesystem dropped below reserve once other
// imports' pending writes are counted.
func (d *downloadSpace) low() bool {
	available, err := d.available(d.workDir)
	return err == nil && !d.work.Fits(available, 0, d.reserve)
}

func (d *downloadSpace) syncAndCheckLow(onDisk int64) bool {
	d.syncWritten(onDisk)
	return d.low()
}

// finishDownload releases the work claim once yt-dlp has finished writing to
// workDir so its bytes (now reflected in OS free space) do not linger during
// cross-filesystem moves.
func (d *downloadSpace) finishDownload() {
	d.work.Release()
}

// admitDestination atomically reserves the finished file's actual size on
// destDir when moving across filesystems, replacing the initial probe estimate.
func (d *downloadSpace) admitDestination(size int64) bool {
	if d.dest == nil {
		return true
	}
	return d.admit(d.dest, d.destDir, size)
}

func (d *downloadSpace) release() {
	d.work.Release()
	d.dest.Release()
}

func (s *Service) Discard(ctx context.Context, job *catalog.RemoteUploadJob) error {
	return telegramstorage.New(s.cat, func() string { return s.configManager.TelegramSettings().LocalFilesRoot }).Remove(ctx, job.ID+".media")
}

func validateProbedEntry(entry ProbeEntry, cfg config.YTDLP) error {
	if entry.IsLive || entry.LiveStatus == "is_live" || entry.LiveStatus == "is_upcoming" {
		return &mediaimport.SourceError{Message: "暂不支持保存直播或尚未开播的视频"}
	}
	if cfg.MaxDurationSeconds > 0 && entry.Duration > cfg.MaxDurationSeconds {
		return &mediaimport.SourceError{
			Message: fmt.Sprintf("视频时长超过配置上限（最多 %d 分钟）", cfg.MaxDurationSeconds/60),
		}
	}
	if entry.Filesize > 0 && entry.Filesize > cfg.MaxFileSizeBytes {
		return &mediaimport.SourceError{Message: "视频超过配置的单文件大小限制"}
	}
	return nil
}

func resolveEntryTitle(src catalog.YTDLPSource, entry ProbeEntry, createdAt time.Time) string {
	ts := createdAt.Unix()
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	suffix := ""
	if src.EntryCount > 1 && src.EntryIndex > 0 {
		suffix = fmt.Sprintf(" - %d", src.EntryIndex)
	}
	base := strings.TrimSpace(src.CustomTitle)
	if base == "" {
		base = strings.TrimSpace(entry.Title)
	}
	if base == "" {
		base = strings.TrimSpace(src.GroupTitle)
	}
	return sanitizeVideoTitle(base, ts, suffix)
}

func entryTitleWithIndex(customTitle, entryTitle, groupTitle string, ts int64, index, total int) string {
	base := strings.TrimSpace(customTitle)
	if base == "" {
		base = strings.TrimSpace(entryTitle)
	}
	if base == "" {
		base = strings.TrimSpace(groupTitle)
	}
	suffix := ""
	if total > 1 {
		suffix = fmt.Sprintf(" - %d", index)
	}
	return sanitizeVideoTitle(base, ts, suffix)
}

func sanitizeVideoTitle(raw string, timestamp int64, suffix string) string {
	title := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(raw))
	title = strings.Trim(strings.Join(strings.Fields(title), " "), ". ")
	if suffix != "" && strings.HasSuffix(title, suffix) {
		suffix = ""
	}
	for len(title)+len(suffix) > 120 {
		rs := []rune(title)
		if len(rs) == 0 {
			break
		}
		title = string(rs[:len(rs)-1])
	}
	title = strings.TrimSpace(title)
	if title == "" || title == "." {
		title = strconv.FormatInt(timestamp, 10)
	}
	title = title + suffix
	if videoname.ValidateUploadTitle(title, ".mp4") != nil {
		title = strconv.FormatInt(timestamp, 10) + suffix
	}
	return title
}

func externalGroupKey(origin, rawURL string) string {
	sum := sha256.Sum256([]byte("ytdlp:" + origin + ":" + rawURL))
	return hex.EncodeToString(sum[:])
}

func externalGroupDirectory(groupTitle string, groupDate int64, groupKey string) string {
	if groupDate <= 0 {
		groupDate = time.Now().Unix()
	}
	firstLine := ""
	for _, line := range strings.Split(groupTitle, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			firstLine = trimmed
			break
		}
	}
	title := sanitizeVideoTitle(firstLine, groupDate, "")
	if firstLine == "" {
		title = time.Unix(groupDate, 0).UTC().Format("2006-01-02_15-04-05")
	}
	short := groupKey
	if len(short) > 16 {
		short = short[:16]
	}
	return fmt.Sprintf("%s-%s", title, short)
}

type diskClaimWriter struct {
	dst   io.Writer
	claim *mediaimport.DiskClaim
}

func (w diskClaimWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.claim.Wrote(int64(n))
	return n, err
}

// moveFileDurable moves src into dst atomically, falling back to a synced
// same-directory copy + rename when src and dst live on different filesystems.
func moveFileDurable(src, dst string, destClaim *mediaimport.DiskClaim) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if errors.Is(err, os.ErrNotExist) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	part := dst + ".part"
	_ = os.Remove(part)
	out, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(diskClaimWriter{dst: out, claim: destClaim}, in, make([]byte, 1<<20))
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(part)
		return errors.Join(copyErr, syncErr, closeErr)
	}
	if err := os.Rename(part, dst); err != nil {
		_ = os.Remove(part)
		return err
	}
	_ = os.Remove(src)
	return nil
}

func copyThumbnailTemp(src string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	ext := filepath.Ext(src)
	if ext == "" {
		ext = ".jpg"
	}
	tmp, err := os.CreateTemp("", "91-ytdlp-thumb-*"+ext)
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}
