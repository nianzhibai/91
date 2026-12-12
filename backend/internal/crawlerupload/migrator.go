// Package crawlerupload uploads videos saved by script crawlers to a configured
// target drive. Each crawler drive chooses its own upload target.
//
//   - 改写 catalog 行：drive_id / file_id / content_hash 改成目标盘的；
//     视频自身的 id 不变，video_tags、收藏、点赞、views 等关联数据全部保留
//   - 删除爬虫本地 mp4 和源 thumb；公共 /p/thumb/<videoID> 副本会保留
//
// 之后回放时，videoSource() 自动落到 /p/stream/<target>/<file_id>，
// proxy 层走对应盘的直链 / 302 直连。
//
// 下次目标盘扫盘时，scanner 通过 (content_hash) / (file_name+size)
// 已有的 findDuplicate 兜底逻辑，不会为同一物理文件再建一行。
package crawlerupload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/persistence"
	"github.com/nianzhibai/91/backend/internal/videoname"
)

var thumbExts = []string{".jpg", ".jpeg", ".png", ".webp", ".gif"}

// uploadTarget 是 migrator 调用目标 drive 的最小接口。任何实现 drives.Uploader
// 或 drives.HashUploader 的网盘都通过统一的 driveUploadTarget 适配，无需按盘写样板适配器。
type uploadTarget interface {
	ID() string
	Kind() string
	RootID() string
	EnsureDir(ctx context.Context, pathFromRoot string) (string, error)
	UploadAndReportHash(ctx context.Context, parentID, name string, r io.Reader, size int64) (UploadResult, error)
}

// existingUploadFinder reconciles the deterministic destination name before a
// new upload. It closes the unavoidable remote-write/catalog-write crash
// window: after a restart the worker binds the local row to the already-created
// remote object instead of uploading another copy.
type existingUploadFinder interface {
	FindExisting(ctx context.Context, parentID, name string, size int64) (*UploadResult, error)
}

// LocalSource is the local source interface used by the migration
// worker. scriptcrawler.Driver satisfies it when mounted for a crawler that
// keeps videos in local storage before uploading them to a target drive.
type LocalSource interface {
	drives.Drive
	VideosDir() string
	ThumbsDir() string
	VideoPath(fileID string) (string, error)
	ThumbPath(fileID string) (string, error)
}

// UploadResult 是 uploadTarget.UploadAndReportHash 的归一返回。
//
// FileID  目标盘上的新文件 ID；
// Hash    GCID（PikPak）、MD5 HEX（123 / Google Drive）或 SHA1 HEX（115 / OneDrive），写入 catalog.content_hash 用于跨盘去重；
// Size    实际上传字节数。
type UploadResult struct {
	FileID string
	Hash   string
	Size   int64
}

type UploadProgress struct {
	DriveID      string
	State        string
	CurrentTitle string
	QueueLength  int
	DoneCount    int
	TotalCount   int
}

const scriptCrawlerUploadRootDirName = "Script Crawlers"

type migrationPlan struct {
	source         LocalSource
	row            *catalog.Drive
	targetDriveID  string
	target         uploadTarget
	uploadDir      string
	uploadProxyURL string
}

// driveUploadTarget wraps any drives.Drive implementing drives.Uploader (and
// optionally drives.HashUploader) into an uploadTarget with synchronized
// destination directory reconciliation caching.
type driveUploadTarget struct {
	d            drives.Drive
	uploader     drives.Uploader
	hashUploader drives.HashUploader
	existingUploadCache
}

func (a *driveUploadTarget) ID() string     { return a.d.ID() }
func (a *driveUploadTarget) Kind() string   { return a.d.Kind() }
func (a *driveUploadTarget) RootID() string { return a.d.RootID() }

func (a *driveUploadTarget) EnsureDir(ctx context.Context, pathFromRoot string) (string, error) {
	return a.uploader.EnsureDir(ctx, pathFromRoot)
}

func (a *driveUploadTarget) UploadAndReportHash(ctx context.Context, parentID, name string, r io.Reader, size int64) (UploadResult, error) {
	var out UploadResult
	if a.hashUploader != nil {
		res, err := a.hashUploader.UploadHash(ctx, parentID, name, r, size)
		if err != nil {
			return UploadResult{}, err
		}
		out = UploadResult{FileID: res.FileID, Hash: res.Hash, Size: res.Size}
	} else {
		fileID, err := a.uploader.Upload(ctx, parentID, name, r, size)
		if err != nil {
			return UploadResult{}, err
		}
		out = UploadResult{FileID: fileID, Size: size}
	}
	return out, nil
}

func (a *driveUploadTarget) FindExisting(ctx context.Context, parentID, name string, size int64) (*UploadResult, error) {
	return findExistingDriveUpload(ctx, a.d, &a.existingUploadCache, parentID, name, size)
}

type existingUploadCache struct {
	mu       sync.Mutex
	byParent map[string]map[string]UploadResult
}

func (c *existingUploadCache) invalidateExisting(parent string) {
	c.mu.Lock()
	delete(c.byParent, parent)
	c.mu.Unlock()
}

func findExistingDriveUpload(ctx context.Context, d drives.Drive, cache *existingUploadCache, parentID, name string, size int64) (*UploadResult, error) {
	if cache == nil {
		cache = &existingUploadCache{}
	}
	cache.mu.Lock()
	files, loaded := cache.byParent[parentID]
	if loaded {
		result, ok := files[uploadDestinationSignature(name, size)]
		cache.mu.Unlock()
		if !ok {
			return nil, nil
		}
		return &result, nil
	}
	cache.mu.Unlock()

	entries, err := d.List(ctx, parentID)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]UploadResult, len(entries))
	for _, entry := range entries {
		if entry.IsDir || strings.TrimSpace(entry.ID) == "" {
			continue
		}
		listed[uploadDestinationSignature(entry.Name, entry.Size)] = UploadResult{
			FileID: entry.ID, Hash: entry.Hash, Size: entry.Size,
		}
	}
	cache.mu.Lock()
	if cache.byParent == nil {
		cache.byParent = make(map[string]map[string]UploadResult)
	}
	cache.byParent[parentID] = listed
	result, ok := listed[uploadDestinationSignature(name, size)]
	cache.mu.Unlock()
	if !ok {
		return nil, nil
	}
	return &result, nil
}

func uploadDestinationSignature(name string, size int64) string {
	return name + "\x00" + strconv.FormatInt(size, 10)
}

// adaptUploadTarget wraps any upload-capable drives.Drive into an uploadTarget.
func adaptUploadTarget(d drives.Drive) (uploadTarget, error) {
	if d == nil {
		return nil, errors.New("upload target drive is nil")
	}
	if t, ok := d.(uploadTarget); ok {
		return t, nil
	}
	if u, ok := d.(drives.Uploader); ok {
		hu, _ := d.(drives.HashUploader)
		return &driveUploadTarget{d: d, uploader: u, hashUploader: hu}, nil
	}
	return nil, fmt.Errorf("drive %q kind=%s does not support crawler upload", d.ID(), d.Kind())
}

// Registry 是 worker 用来按 driveID 取 driver 的最小依赖。
type Registry interface {
	Get(id string) (drives.Drive, bool)
	All() []drives.Drive
}

type Config struct {
	// PreviewEnabled reads the global policy before admitting each upload.
	// Nil requires ready previews for standalone callers.
	PreviewEnabled func() bool
	Catalog        *catalog.Catalog
	Registry       Registry
	// GetDrive returns the task-generation configuration snapshot. Production
	// supplies this while deferred admin edits are pending; tests and standalone
	// users may omit it to read Catalog directly.
	GetDrive func(context.Context, string) (*catalog.Drive, error)
	// PageSize is the internal page size, not a cap on a completed sweep.
	PageSize int
	// CaptchaCooldown is the destination cooldown after provider captcha challenges.
	// Zero defaults to five minutes; negative disables it in tests.
	CaptchaCooldown  time.Duration
	CommonThumbDir   string
	OnMigrated       func(videoID string)
	OnUploadProgress func(UploadProgress)
}

type Migrator struct {
	cfg           Config
	mu            sync.Mutex
	running       bool            // exclusive global sweep active (RunOnce / RunDrives / tryBeginRun)
	finished      chan struct{}   // closed when exclusive global sweep finishes
	activeSources map[string]bool // active per-source sweeps
	activeTargets map[string]bool // active per-target destinations (allows concurrent uploads to distinct targets)
	slotChanged   chan struct{}   // closed & replaced on every slot release

	// Cooldowns belong to destination accounts, so throttling one provider
	// cannot block uploads to an unrelated target.
	cooldownMu sync.Mutex
	cooldowns  map[string]time.Time
}

func New(cfg Config) *Migrator {
	if cfg.PageSize <= 0 {
		cfg.PageSize = 50
	}
	if cfg.CaptchaCooldown == 0 {
		cfg.CaptchaCooldown = 5 * time.Minute
	}
	return &Migrator{
		cfg: cfg,
	}
}

func (m *Migrator) inCooldown(targetID string) (bool, time.Time) {
	m.cooldownMu.Lock()
	defer m.cooldownMu.Unlock()
	until := m.cooldowns[targetID]
	if !time.Now().Before(until) {
		delete(m.cooldowns, targetID)
		return false, time.Time{}
	}
	return true, until
}

func (m *Migrator) setCooldown(targetID string, delay time.Duration) {
	if delay <= 0 {
		return
	}
	m.cooldownMu.Lock()
	defer m.cooldownMu.Unlock()
	if m.cooldowns == nil {
		m.cooldowns = make(map[string]time.Time)
	}
	m.cooldowns[targetID] = time.Now().Add(delay)
}

func (m *Migrator) slotChangedChanLocked() chan struct{} {
	if m.slotChanged == nil {
		m.slotChanged = make(chan struct{})
	}
	return m.slotChanged
}

func (m *Migrator) broadcastSlotChangedLocked() {
	if m.slotChanged != nil {
		close(m.slotChanged)
		m.slotChanged = nil
	}
}

func (m *Migrator) resolveConfiguredTarget(ctx context.Context, driveID string) (*catalog.Drive, string, error) {
	row, err := m.getDrive(ctx, driveID)
	if err != nil {
		return nil, "", err
	}
	if row == nil {
		return nil, "", nil
	}
	return row, strings.TrimSpace(row.Credentials["upload_drive_id"]), nil
}

func (m *Migrator) tryAcquireDriveSlot(driveID, targetID string) (func(), bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running || m.activeSources[driveID] || (targetID != "" && m.activeTargets[targetID]) {
		return nil, false
	}
	if m.activeSources == nil {
		m.activeSources = make(map[string]bool)
	}
	if m.activeTargets == nil {
		m.activeTargets = make(map[string]bool)
	}
	m.activeSources[driveID] = true
	if targetID != "" {
		m.activeTargets[targetID] = true
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.activeSources, driveID)
			if targetID != "" {
				delete(m.activeTargets, targetID)
			}
			m.broadcastSlotChangedLocked()
			m.mu.Unlock()
		})
	}, true
}

func (m *Migrator) acquireDriveSlotWaiting(ctx context.Context, driveID, targetID string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		if !m.running && !m.activeSources[driveID] && (targetID == "" || !m.activeTargets[targetID]) {
			if m.activeSources == nil {
				m.activeSources = make(map[string]bool)
			}
			if m.activeTargets == nil {
				m.activeTargets = make(map[string]bool)
			}
			m.activeSources[driveID] = true
			if targetID != "" {
				m.activeTargets[targetID] = true
			}
			m.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					m.mu.Lock()
					delete(m.activeSources, driveID)
					if targetID != "" {
						delete(m.activeTargets, targetID)
					}
					m.broadcastSlotChangedLocked()
					m.mu.Unlock()
				})
			}, nil
		}
		waitCh := m.slotChangedChanLocked()
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-waitCh:
		}
	}
}

// RunOnce executes one sweep of configured crawler destinations. Completed
// outcomes are persisted per crawler; failures are returned to orchestration.
func (m *Migrator) RunOnce(ctx context.Context) error {
	if !m.tryBeginRun() {
		return errors.New("已有爬虫上传任务正在运行")
	}
	defer m.finishRun()
	return m.run(ctx, nil)
}

// RunDrives migrates exactly the supplied crawler IDs. The application uses
// this after admitting the same source set, so a crawler attached concurrently
// cannot escape task/configuration coordination.
func (m *Migrator) RunDrives(ctx context.Context, driveIDs []string) error {
	seen := make(map[string]struct{}, len(driveIDs))
	cleaned := make([]string, 0, len(driveIDs))
	for _, driveID := range driveIDs {
		driveID = strings.TrimSpace(driveID)
		if driveID == "" {
			continue
		}
		if _, exists := seen[driveID]; exists {
			continue
		}
		seen[driveID] = struct{}{}
		cleaned = append(cleaned, driveID)
	}
	if len(cleaned) == 0 {
		return nil
	}
	if !m.tryBeginRun() {
		return errors.New("已有爬虫上传任务正在运行")
	}
	defer m.finishRun()
	return m.run(ctx, cleaned)
}

// RunDrive completes an admitted crawl's upload stage. Crawlers targeting
// distinct destination drives run concurrently, while sweeps targeting the same
// destination or overlapping a global sweep wait cleanly while honoring ctx.
func (m *Migrator) RunDrive(ctx context.Context, driveID string) error {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return errors.New("missing crawler drive ID")
	}
	row, targetID, err := m.resolveConfiguredTarget(ctx, driveID)
	if err != nil {
		return err
	}
	release, err := m.acquireDriveSlotWaiting(ctx, driveID, targetID)
	if err != nil {
		return err
	}
	defer release()
	result, err := m.acceptDrive(ctx, driveID)
	if err != nil {
		return err
	}
	return m.runDrive(ctx, driveID, row, make(map[string]error), result)
}

// StartDrive 原子地占用源爬虫与目标网盘上传槽位并异步迁移指定的单个爬虫。
// 指向不同目标网盘的爬虫可以并发上传；同一爬虫、同一目标网盘或全量迁移运行中时
// 返回 false。完成通道只会返回一个结果并随后关闭。
func (m *Migrator) StartDrive(ctx context.Context, driveID string) (<-chan error, bool) {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return nil, false
	}
	row, targetID, err := m.resolveConfiguredTarget(ctx, driveID)
	if err != nil {
		applog.Error(ctx, "Resolve crawler upload target failed", err, "component", applog.ComponentCrawler, "stage", "upload", "driveId", driveID)
		return nil, false
	}
	release, ok := m.tryAcquireDriveSlot(driveID, targetID)
	if !ok {
		return nil, false
	}
	result, err := m.acceptDrive(ctx, driveID)
	if err != nil {
		release()
		applog.Error(ctx, "Crawler upload admission failed", err, "component", applog.ComponentCrawler, "stage", "upload", "driveId", driveID)
		return nil, false
	}
	done := make(chan error, 1)
	go func() {
		err := func() error {
			defer release()
			return m.runDrive(ctx, driveID, row, make(map[string]error), result)
		}()
		done <- err
		close(done)
	}()
	return done, true
}

// tryBeginRun synchronously reserves the exclusive global migration slot.
func (m *Migrator) tryBeginRun() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running || len(m.activeSources) > 0 {
		return false
	}
	m.running = true
	m.finished = make(chan struct{})
	return true
}

func (m *Migrator) finishRun() {
	m.mu.Lock()
	m.running = false
	if m.finished != nil {
		close(m.finished)
		m.finished = nil
	}
	m.broadcastSlotChangedLocked()
	m.mu.Unlock()
}

func (m *Migrator) reportUploadProgress(progress UploadProgress) {
	if m == nil || m.cfg.OnUploadProgress == nil {
		return
	}
	progress.DriveID = strings.TrimSpace(progress.DriveID)
	if progress.DriveID == "" {
		return
	}
	if progress.State == "" {
		progress.State = "idle"
	}
	m.cfg.OnUploadProgress(progress)
}

func (m *Migrator) resolveTargetID(id string) (string, uploadTarget, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", nil, errors.New("target drive not configured")
	}
	if m.cfg.Registry == nil {
		return "", nil, errors.New("registry not configured")
	}
	d, ok := m.cfg.Registry.Get(id)
	if !ok {
		return "", nil, fmt.Errorf("target drive %q not in registry", id)
	}
	t, err := adaptUploadTarget(d)
	if err != nil {
		return "", nil, err
	}
	return id, t, nil
}

func (m *Migrator) getDrive(ctx context.Context, driveID string) (*catalog.Drive, error) {
	if m != nil && m.cfg.GetDrive != nil {
		return m.cfg.GetDrive(ctx, driveID)
	}
	if m == nil || m.cfg.Catalog == nil {
		return nil, errors.New("catalog not configured")
	}
	return m.cfg.Catalog.GetDrive(ctx, driveID)
}

func (m *Migrator) migrationPlan(ctx context.Context, driveID string, snapshot *catalog.Drive) (migrationPlan, error) {
	d, ok := m.cfg.Registry.Get(driveID)
	if !ok {
		return migrationPlan{}, errors.New("爬虫本地存储未挂载")
	}
	src, ok := d.(LocalSource)
	if !ok {
		return migrationPlan{}, errors.New("爬虫不支持本地文件读取")
	}
	row := snapshot
	if row == nil {
		var err error
		row, err = m.getDrive(ctx, driveID)
		if err != nil {
			return migrationPlan{}, err
		}
	}
	if row == nil || row.Kind != scriptcrawler.Kind || !scriptcrawler.IsConfigured(row.Credentials) {
		return migrationPlan{}, errors.New("爬虫配置不可用")
	}
	targetID := strings.TrimSpace(row.Credentials["upload_drive_id"])
	if targetID == "" {
		return migrationPlan{}, errors.New("请先配置上传网盘")
	}
	resolvedID, target, err := m.resolveTargetID(targetID)
	if err != nil {
		return migrationPlan{}, fmt.Errorf("上传目标不可用: %w", err)
	}
	return migrationPlan{
		source: src, row: row, targetDriveID: resolvedID, target: target,
		uploadDir:      scriptCrawlerUploadDir(row.ID),
		uploadProxyURL: strings.TrimSpace(row.Credentials["upload_proxy"]),
	}, nil
}

func scriptCrawlerUploadDir(driveID string) string {
	driveID = sanitizeUploadDirSegment(driveID)
	if driveID == "" {
		driveID = "crawler"
	}
	return scriptCrawlerUploadRootDirName + "/" + driveID
}

func sanitizeUploadDirSegment(raw string) string {
	clean := sanitizeTitle(raw)
	clean = strings.Trim(clean, "/")
	if clean == "." || clean == ".." {
		return ""
	}
	return clean
}

// migrateOne uploads or reconciles one validated local video. The boolean
// identifies reuse of an existing remote file, rather than a new upload.
func (m *Migrator) migrateOne(ctx context.Context, v *catalog.Video, plan migrationPlan, parent string, uploadedInRun map[string]string) (bool, error) {
	src := plan.source
	pp := plan.target
	filePath, err := src.VideoPath(v.FileID)
	if err != nil {
		return false, fmt.Errorf("resolve local path: %w", err)
	}
	info, err := os.Lstat(filePath)
	if err != nil {
		return false, fmt.Errorf("stat local: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() != v.Size {
		return false, fmt.Errorf("local file invalid: dir=%v size=%d", info.IsDir(), info.Size())
	}

	f, err := os.Open(filePath)
	if err != nil {
		return false, fmt.Errorf("open local: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, opened) || opened.Size() != info.Size() {
		return false, errors.New("本地视频在读取期间发生变化")
	}

	uploadName := desiredUploadName(v.Title, sourceIDForUploadName(v, plan), v.Ext)
	nameKey := parent + "\x00" + uploadName
	if uploadedInRun != nil {
		if prevID := uploadedInRun[nameKey]; prevID != "" && prevID != v.ID {
			return false, fmt.Errorf("上传目标文件名冲突（已由 %s 使用）: %s", prevID, uploadName)
		}
	}
	if finder, ok := pp.(existingUploadFinder); ok {
		existing, err := finder.FindExisting(ctx, parent, uploadName, info.Size())
		if err != nil {
			return false, fmt.Errorf("%s reconcile destination: %w", pp.Kind(), err)
		}
		if existing != nil {
			if strings.TrimSpace(existing.FileID) == "" {
				return false, fmt.Errorf("%s reconcile destination returned empty file id", pp.Kind())
			}
			ownerID, err := m.cfg.Catalog.FindVideoIDByDriveFile(ctx, plan.targetDriveID, existing.FileID)
			if err != nil {
				return false, fmt.Errorf("check destination file owner: %w", err)
			}
			if ownerID != "" && ownerID != v.ID {
				return false, fmt.Errorf("目标网盘同名文件已属于其他视频 (%s): %s", ownerID, uploadName)
			}
			if err := m.completeMigration(ctx, v, plan, *existing, uploadName, parent); err != nil {
				return false, err
			}
			if uploadedInRun != nil {
				uploadedInRun[nameKey] = v.ID
			}
			applog.Info(ctx, "Reconciled existing uploaded video", "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID, "targetDriveId", plan.targetDriveID, "targetKind", pp.Kind(), "targetFileId", existing.FileID, "name", uploadName)
			return true, nil
		}
	}
	res, err := pp.UploadAndReportHash(ctx, parent, uploadName, io.NewSectionReader(f, 0, info.Size()), info.Size())
	if err != nil {
		return false, fmt.Errorf("%s upload: %w", pp.Kind(), err)
	}
	if res.FileID == "" {
		return false, fmt.Errorf("%s returned empty file id", pp.Kind())
	}

	if err := m.completeMigration(ctx, v, plan, res, uploadName, parent); err != nil {
		return false, err
	}
	if uploadedInRun != nil {
		uploadedInRun[nameKey] = v.ID
	}

	applog.Info(ctx, "Migrated video to target drive", "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID, "targetDriveId", plan.targetDriveID, "targetKind", pp.Kind(), "targetFileId", res.FileID, "name", uploadName)
	return false, nil
}

func (m *Migrator) completeMigration(ctx context.Context, v *catalog.Video, plan migrationPlan, res UploadResult, uploadName, parentID string) error {
	// Normalize any crawled thumbnail to the shared directory before acquiring
	// persistence.RLock so image encoding never blocks backup snapshots.
	thumbPrepared := m.prepareCrawledThumbnail(ctx, plan.source, v)

	// The catalog rewrite is one atomic UPDATE. If the process stops after the
	// remote write but before this point, FindExisting reconciles it next run.
	if err := persistence.RLockContext(ctx); err != nil {
		return err
	}
	title := firstNonEmpty(videoname.TitleFromFileName(uploadName), v.Title)
	migrateErr := m.cfg.Catalog.MigrateVideoToDrive(ctx, v.ID, catalog.VideoDriveMigration{
		SourceDriveID: v.DriveID,
		SourceFileID:  v.FileID,
		DriveID:       plan.targetDriveID,
		FileID:        res.FileID,
		ContentHash:   res.Hash,
		ParentID:      strings.TrimSpace(parentID),
		DirName:       uploadDirectoryLabel(plan),
		FileName:      uploadName,
		Title:         title,
	})
	if migrateErr == nil && thumbPrepared {
		m.recordPreservedThumbnailMeta(ctx, v)
	}
	persistence.RUnlock()
	if migrateErr != nil {
		return fmt.Errorf("catalog migrate: %w", migrateErr)
	}

	// 删除本地 mp4 和源 thumb（公共 /p/thumb 副本已在 prepareCrawledThumbnail 中保留）。
	CleanupLocal(plan.source, v.FileID)
	return nil
}

func uploadDirectoryLabel(plan migrationPlan) string {
	clean := strings.Trim(strings.TrimSpace(plan.uploadDir), "/")
	label := strings.TrimSpace(path.Base(clean))
	if label != "" && label != "." {
		return label
	}
	if plan.row != nil {
		return strings.TrimSpace(plan.row.ID)
	}
	return ""
}

func (m *Migrator) bindToExistingTarget(ctx context.Context, v, target *catalog.Video, plan migrationPlan) (bool, error) {
	if v == nil || target == nil || plan.source == nil {
		return false, nil
	}
	if plan.targetDriveID == "" || target.FileID == "" {
		return false, nil
	}
	thumbPrepared := m.prepareCrawledThumbnail(ctx, plan.source, v)

	if err := persistence.RLockContext(ctx); err != nil {
		return false, err
	}
	fileName := firstNonEmpty(target.FileName, v.FileName)
	title := v.Title
	if target.FileName != "" {
		title = firstNonEmpty(videoname.TitleFromFileName(target.FileName), title)
	}
	migrateErr := m.cfg.Catalog.MigrateVideoToDrive(ctx, v.ID, catalog.VideoDriveMigration{
		SourceDriveID:    v.DriveID,
		SourceFileID:     v.FileID,
		DriveID:          plan.targetDriveID,
		FileID:           target.FileID,
		ContentHash:      firstNonEmpty(target.ContentHash, v.ContentHash),
		ParentID:         target.ParentID,
		DirName:          firstNonEmpty(target.DirName, v.DirName),
		AncestorDirNames: target.AncestorDirNames,
		FileName:         fileName,
		Title:            title,
	})
	if migrateErr == nil && thumbPrepared {
		m.recordPreservedThumbnailMeta(ctx, v)
	}
	persistence.RUnlock()
	if migrateErr != nil {
		return false, fmt.Errorf("catalog bind existing target: %w", migrateErr)
	}

	CleanupLocal(plan.source, v.FileID)
	applog.Info(ctx, "Bound video to existing target video", "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID, "targetDriveId", plan.targetDriveID, "targetKind", plan.target.Kind(), "targetFileId", target.FileID, "duplicateVideoId", target.ID)
	return true, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func sourceIDForUploadName(v *catalog.Video, plan migrationPlan) string {
	if v == nil {
		return ""
	}
	prefix := scriptcrawler.Kind + "-" + plan.source.ID() + "-"
	if strings.HasPrefix(v.ID, prefix) {
		return strings.TrimPrefix(v.ID, prefix)
	}
	if v.FileID != "" {
		return stripExt(v.FileID)
	}
	return extractSourceID(v.ID)
}

func (m *Migrator) prepareCrawledThumbnail(ctx context.Context, src LocalSource, v *catalog.Video) bool {
	if m == nil || m.cfg.Catalog == nil || src == nil || v == nil || v.ID == "" || v.FileID == "" {
		return false
	}
	commonDir := strings.TrimSpace(m.cfg.CommonThumbDir)
	if commonDir == "" {
		return false
	}
	thumbPath, ok := findCrawlerThumbPath(src, v.FileID)
	if !ok {
		if v.ThumbnailURL == "" {
			applog.Warn(ctx, "Crawled thumbnail missing before migration cleanup", nil, "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID)
		}
		return false
	}
	if err := os.MkdirAll(commonDir, 0o755); err != nil {
		applog.Warn(ctx, "Create common thumbnail directory failed", err, "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID)
		return false
	}
	dst := mediaasset.ThumbnailPathInDir(commonDir, v.ID)
	if _, err := os.Stat(dst); err != nil {
		if !os.IsNotExist(err) {
			applog.Warn(ctx, "Stat common thumbnail failed", err, "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID)
			return false
		}
		if err := mediaasset.NormalizeThumbnailJPEG(thumbPath, dst); err != nil {
			applog.Warn(ctx, "Preserve crawled thumbnail failed", err, "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID)
			return false
		}
	}
	return true
}

func (m *Migrator) recordPreservedThumbnailMeta(ctx context.Context, v *catalog.Video) {
	if err := m.cfg.Catalog.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{
		ThumbnailURL: catalog.GeneratedThumbnailURL(v.ID), ThumbnailSource: catalog.ThumbnailProvided,
	}); err != nil {
		applog.Warn(ctx, "Update crawled thumbnail URL failed", err, "component", applog.ComponentCrawler, "stage", "upload", "videoId", v.ID)
		return
	}
	v.ThumbnailURL, v.ThumbnailSource = catalog.GeneratedThumbnailURL(v.ID), catalog.ThumbnailProvided
}

func findCrawlerThumbPath(src LocalSource, fileID string) (string, bool) {
	thumbBase := stripExt(fileID)
	for _, ext := range thumbExts {
		thumbPath, err := src.ThumbPath(thumbBase + ext)
		if err != nil {
			continue
		}
		info, statErr := os.Stat(thumbPath)
		if statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return thumbPath, true
		}
	}
	return "", false
}

// CleanupLocal 删除已上传视频的本地 mp4 和 thumb。
//
// thumb 删除是 best-effort —— 找不到就算了；逐个尝试常见后缀。
//
// 暴露成包级函数方便 cleanup 模块复用。
func CleanupLocal(src LocalSource, fileID string) {
	videoPath, err := src.VideoPath(fileID)
	if err == nil {
		if err := os.Remove(videoPath); err != nil && !os.IsNotExist(err) {
			applog.Warn(context.Background(), "Remove local mp4 failed", err, "component", applog.ComponentCrawler, "stage", "upload", "fileId", fileID, "path", videoPath)
		}
	}
	// thumb 文件名是 <sourceID>.<ext>；fileID 是 <sourceID>.<videoExt>，
	// 不一定相同。尝试用 fileID 去掉视频扩展名后拼 thumb 常见后缀。
	thumbBase := stripExt(fileID)
	for _, ext := range thumbExts {
		thumbPath, err := src.ThumbPath(thumbBase + ext)
		if err != nil {
			continue
		}
		_ = os.Remove(thumbPath) // 忽略错误：找不到很正常
	}
}

func stripExt(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}

// cleanupOldLocalVideos 是防御性兜底：扫爬虫本地 videos/ 目录，
// 删除所有 catalog 中已经迁移到别处（drive_id != src.ID()）的本地残留。
//
// 批量查询归属 drive_id，避免按文件 N+1 查库；未知文件和待恢复文件保持不动。
func (m *Migrator) cleanupOldLocalVideos(ctx context.Context, plan migrationPlan) (int, error) {
	src := plan.source
	if src == nil {
		return 0, nil
	}
	entries, err := os.ReadDir(src.VideosDir())
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	type fileCandidate struct {
		name    string
		videoID string
	}
	candidates := make([]fileCandidate, 0, len(entries))
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(strings.ToLower(e.Name()), ".part") {
			continue
		}
		vid := scriptcrawler.BuildVideoID(src.ID(), stripExt(e.Name()))
		candidates = append(candidates, fileCandidate{name: e.Name(), videoID: vid})
		ids = append(ids, vid)
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	owners, err := m.cfg.Catalog.GetVideoDriveIDs(ctx, ids)
	if err != nil {
		return 0, err
	}

	deleted := 0
	for _, item := range candidates {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		ownerDriveID, exists := owners[item.videoID]
		if !exists || ownerDriveID == src.ID() {
			continue
		}
		videoPath, perr := src.VideoPath(item.name)
		if perr != nil {
			continue
		}
		if err := os.Remove(videoPath); err != nil && !os.IsNotExist(err) {
			applog.Warn(ctx, "Cleanup remove local video failed", err, "component", applog.ComponentCrawler, "stage", "upload", "path", videoPath)
			continue
		}
		// thumb 一并删（best-effort）
		thumbBase := stripExt(item.name)
		for _, ext := range thumbExts {
			tp, terr := src.ThumbPath(thumbBase + ext)
			if terr != nil {
				continue
			}
			_ = os.Remove(tp)
		}
		deleted++
	}
	return deleted, nil
}
