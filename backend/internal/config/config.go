package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/atomicfile"
	"github.com/nianzhibai/91/backend/internal/localpath"
	"github.com/nianzhibai/91/backend/internal/schedule"
	"gopkg.in/yaml.v3"
)

const (
	DefaultNightlyDisabled       = false
	DefaultNightlyStartTime      = "01:00"
	DefaultNightlyTimezone       = schedule.DefaultTimezone
	DefaultGenerationConcurrency = 1
	MaxGenerationConcurrency     = 5
	// Mirrored by the admin settings range in 91-web (src/admin/settings/configYaml.ts).
	DefaultLogMaxTotalSizeMB = applog.DefaultMaxTotalSizeBytes / (1024 * 1024)
	MinLogMaxTotalSizeMB     = 30
	MaxLogMaxTotalSizeMB     = 500
)

var ErrInvalidNightlyStartTime = errors.New("nightly start time must use HH:mm")
var ErrInvalidNightlyTimezone = schedule.ErrInvalidTimezone

var defaultVideoExtensions = []string{".mp4", ".mkv", ".mov", ".webm", ".avi"}

type Config struct {
	Server       Server       `yaml:"server"`
	Storage      Storage      `yaml:"storage"`
	Logging      Logging      `yaml:"logging"`
	Scanner      Scanner      `yaml:"scanner"`
	Preview      Preview      `yaml:"preview"`
	Search       Search       `yaml:"search"`
	Generation   Generation   `yaml:"generation"`
	Proxy        Proxy        `yaml:"proxy"`
	Nightly      Nightly      `yaml:"nightly"`
	RemoteUpload RemoteUpload `yaml:"remote_upload"`
	// Telegram configuration is persisted in YAML and applied without restarting.
	Telegram Telegram `yaml:"telegram"`
	// YTDLP configuration is persisted in YAML and applied without restarting.
	YTDLP YTDLP `yaml:"ytdlp"`
}

type Server struct {
	Listen string `yaml:"listen"`
	// AllowedOrigins 是允许跨源访问的前端 Origin 白名单（如 "https://video.example.com"）。
	// 默认空 → 不开启 CORS 跨源；同源部署（前后端在同一个域名 + 端口下）不需要配置此项。
	// 浏览器对不在列表里的 Origin 不会拿到 Access-Control-Allow-Origin 头，自然就读不到响应。
	// 不要写 "*"；带 cookie 的 CORS 必须是具体 Origin。
	AllowedOrigins []string `yaml:"allowed_origins"`
}

func ensureDocumentMapping(root *yaml.Node) *yaml.Node {
	if root.Kind == 0 {
		root.Kind = yaml.DocumentNode
		root.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	if root.Kind != yaml.DocumentNode {
		clone := *root
		root.Kind = yaml.DocumentNode
		root.Content = []*yaml.Node{&clone}
	}
	if len(root.Content) == 0 || root.Content[0] == nil {
		root.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	if root.Content[0].Kind != yaml.MappingNode {
		root.Content[0].Kind = yaml.MappingNode
		root.Content[0].Content = nil
	}
	return root.Content[0]
}

func ensureMappingValue(parent *yaml.Node, key string) *yaml.Node {
	if parent.Kind != yaml.MappingNode {
		parent.Kind = yaml.MappingNode
		parent.Content = nil
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			if parent.Content[i+1].Kind != yaml.MappingNode {
				parent.Content[i+1].Kind = yaml.MappingNode
				parent.Content[i+1].Content = nil
			}
			return parent.Content[i+1]
		}
	}
	value := &yaml.Node{Kind: yaml.MappingNode}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		value,
	)
	return value
}

func setScalarValue(parent *yaml.Node, key, value string) {
	setScalarNode(parent, key, "!!str", value)
}

func setIntValue(parent *yaml.Node, key string, value int) {
	setScalarNode(parent, key, "!!int", strconv.Itoa(value))
}

func setScalarNode(parent *yaml.Node, key, tag, value string) {
	if parent.Kind != yaml.MappingNode {
		parent.Kind = yaml.MappingNode
		parent.Content = nil
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			target := parent.Content[i+1]
			if target.Kind == yaml.AliasNode || target.Tag != tag {
				target.Style = 0
			}
			target.Kind = yaml.ScalarNode
			target.Tag = tag
			target.Value = value
			target.Content = nil
			target.Alias = nil
			return
		}
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value},
	)
}

type Storage struct {
	DataDir string `yaml:"data_dir"`
	DBDir   string `yaml:"db_dir"` // empty inherits DataDir
	// Derived paths are runtime details, never independent YAML settings.
	DBPath          string `yaml:"-"`
	LocalPreviewDir string `yaml:"-"`
}

type Logging struct {
	Level          string `yaml:"level"`
	ConsoleFormat  string `yaml:"console_format"`
	FileEnabled    *bool  `yaml:"file_enabled"`
	Directory      string `yaml:"-"`                          // derived from storage.data_dir
	MaxFileSizeMB  int    `yaml:"max_file_size_mb,omitempty"` // retired; ignored when loading legacy config
	MaxTotalSizeMB int    `yaml:"max_total_size_mb"`
	RetentionDays  *int   `yaml:"retention_days"`
}

func (l Logging) IsFileEnabled() bool {
	return l.FileEnabled == nil || *l.FileEnabled
}

func (l Logging) EffectiveRetentionDays() int {
	if l.RetentionDays == nil {
		return 14
	}
	return *l.RetentionDays
}

// ResolveStoragePaths returns the storage configuration used by the running
// process. Values in config.yaml remain unchanged, while every subsystem gets
// the same absolute paths resolved from the process startup directory.
func ResolveStoragePaths(storage Storage, baseDir string) (Storage, error) {
	dataDir, err := localpath.Resolve(baseDir, storage.DataDir)
	if err != nil {
		return Storage{}, fmt.Errorf("resolve data directory: %w", err)
	}
	dbDir := dataDir
	if strings.TrimSpace(storage.DBDir) != "" {
		dbDir, err = localpath.Resolve(baseDir, storage.DBDir)
		if err != nil {
			return Storage{}, fmt.Errorf("resolve database directory: %w", err)
		}
	}
	return Storage{
		DataDir:         dataDir,
		DBDir:           dbDir,
		DBPath:          filepath.Join(dbDir, "91.db"),
		LocalPreviewDir: filepath.Join(dataDir, "previews"),
	}, nil
}

// ResolveLoggingPaths resolves the log directory derived from storage.data_dir
// against the startup directory without changing the file configuration.
func ResolveLoggingPaths(logging Logging, baseDir string) (Logging, error) {
	directory, err := localpath.Resolve(baseDir, logging.Directory)
	if err != nil {
		return Logging{}, fmt.Errorf("resolve log directory: %w", err)
	}
	logging.Directory = directory
	return logging, nil
}

type Scanner struct {
	// IntervalSeconds 已废弃。旧版每天 02:00–07:00 窗口内按这个间隔重复扫盘；
	// 新版统一由 nightly 调度器调度，此字段被忽略，保留仅为兼容旧 yaml。
	IntervalSeconds int `yaml:"interval_seconds"`
	// MaxDepth 已废弃。扫描会递归到叶子目录；字段仅用于兼容旧 yaml。
	MaxDepth        int      `yaml:"max_depth"`
	VideoExtensions []string `yaml:"video_extensions"`
}

// Generation bounds work across every drive, independently of scan concurrency.
type Generation struct {
	UseGPU bool `yaml:"use_gpu"`
	// Concurrency is how many videos run asset steps (media jobs, covers and
	// durations) at once across every source. Fingerprints take no slot.
	Concurrency int `yaml:"concurrency"`
}

type Preview struct {
	// Enabled is the hot-reloadable lightweight switch: off stops preview
	// generation and every task derived from previews, and stops serving them.
	Enabled         bool   `yaml:"enabled"`
	FFmpegPath      string `yaml:"ffmpeg_path"`
	FFprobePath     string `yaml:"ffprobe_path"`
	FFmpegThreads   int    `yaml:"ffmpeg_threads"`
	DurationSeconds int    `yaml:"duration_seconds"`
	Width           int    `yaml:"width"`
	Segments        int    `yaml:"segments"`
}

type Search struct {
	// MatchDirectory controls whether keyword search also matches video
	// directory paths (below the scan root) and groups directory matches in
	// relevance order. Defaults to false so searches match title, author and
	// file name only unless opted in.
	MatchDirectory bool `yaml:"match_directory"`
}

type Proxy struct {
	// AllowForcedRelay controls whether authenticated playback clients may ask
	// the backend to relay an otherwise redirectable stream. nil preserves the
	// historical/default behavior (enabled).
	AllowForcedRelay *bool `yaml:"allow_forced_relay"`
}

func (p Proxy) AllowsForcedRelay() bool {
	return p.AllowForcedRelay == nil || *p.AllowForcedRelay
}

// Nightly 是凌晨流水线（扫盘 → 爬虫 → 迁移 → 去重维护）的调度配置。
//
// 一个进程只跑一条 nightly 流水线；该 cron 时间到达且当天还没跑过时触发。
// 管理后台「扫描所有网盘」与它共享任务协调器，但只运行扫盘和去重阶段。
type Nightly struct {
	// Disabled 阻止每日自然调度触发新的流水线。它不影响管理员手动触发的
	// 扫描任务，也不会取消已经开始执行的流水线。
	Disabled bool `yaml:"disabled,omitempty"`
	// StartTime 是每日触发时间，采用严格的 24 小时 HH:mm 格式。该字段可在
	// 管理后台热更新；配置面板与源码编辑器都直接读写 config.yaml。
	StartTime string `yaml:"start_time,omitempty"`
	// Timezone 是独立于宿主机系统时区的 IANA 时区名。调度时间和每日去重
	// 日期均按该时区计算；修改它不会修改操作系统时区。
	Timezone string `yaml:"timezone,omitempty"`
	// CronHour 仅用于读取旧版配置。启动迁移会把它转换为 start_time。
	CronHour int `yaml:"cron_hour,omitempty"`
}

func NormalizeNightlyStartTime(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	parsed, err := time.Parse("15:04", trimmed)
	if err != nil || len(trimmed) != len("15:04") {
		return "", ErrInvalidNightlyStartTime
	}
	return parsed.Format("15:04"), nil
}

func NormalizeNightlyTimezone(value string) (string, error) {
	normalized, _, err := schedule.LoadTimezone(value)
	if err != nil {
		return "", ErrInvalidNightlyTimezone
	}
	return normalized, nil
}

type RemoteUpload struct {
	// DiskReserveBytes 是直链下载期间必须留给数据盘的最小可用空间。
	DiskReserveBytes int64 `yaml:"disk_reserve_bytes"`
	// IdleTimeoutSeconds 是响应正文连续无数据时中止任务的秒数。
	IdleTimeoutSeconds int `yaml:"idle_timeout_seconds"`
}

// Load 读取配置；若不存在则从 config.example.yaml 复制一份并返回
func Load(path string) (*Config, error) {
	b, err := readOrInitConfigFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func readOrInitConfigFile(path string) ([]byte, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		example := filepath.Join(filepath.Dir(path), "config.example.yaml")
		data, err := os.ReadFile(example)
		if err != nil {
			return nil, fmt.Errorf("config not found and example missing: %w", err)
		}
		if err := writeFileAtomically(path, data, 0o644); err != nil {
			return nil, fmt.Errorf("write default config: %w", err)
		}
	}

	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return b, nil
}

// Parse validates and normalizes a complete YAML configuration. Both startup
// loading (after legacy migrations) and the management API use this function,
// so an accepted panel save is guaranteed to satisfy the same invariants as a
// process restart.
func Parse(data []byte) (*Config, error) {
	c, _, err := parseConfig(data, false)
	return c, err
}

func parseConfig(data []byte, clampLegacyLogSize bool) (*Config, LogMaxTotalSizeMigration, error) {
	c := Config{Preview: Preview{Enabled: true}}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, LogMaxTotalSizeMigration{}, fmt.Errorf("parse config: %w", err)
	}
	if err := c.importLegacyDataDirectory(data); err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	if err := c.importLegacyTelegram(data); err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	var logSizeMigration LogMaxTotalSizeMigration
	if clampLegacyLogSize {
		if clamped, ok := clampLegacyLogMaxTotalSize(c.Logging.MaxTotalSizeMB); ok {
			logSizeMigration = LogMaxTotalSizeMigration{
				Migrated:   true,
				PreviousMB: c.Logging.MaxTotalSizeMB,
				CurrentMB:  clamped,
			}
			c.Logging.MaxTotalSizeMB = clamped
		}
	}
	if err := c.applyDefaults(); err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	if err := c.Telegram.Validate(); err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	if err := c.YTDLP.Validate(); err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	return &c, logSizeMigration, nil
}

func (c *Config) applyDefaults() error {
	if c.Server.Listen == "" {
		c.Server.Listen = "0.0.0.0:9191"
	}
	c.Storage.DataDir = strings.TrimSpace(c.Storage.DataDir)
	if c.Storage.DataDir == "" {
		c.Storage.DataDir = "./data"
	}
	c.Storage.DBDir = strings.TrimSpace(c.Storage.DBDir)
	dbDir := c.Storage.DBDir
	if dbDir == "" {
		dbDir = c.Storage.DataDir
	}
	c.Storage.DBPath = filepath.Join(dbDir, "91.db")
	c.Storage.LocalPreviewDir = filepath.Join(c.Storage.DataDir, "previews")
	if c.Logging.FileEnabled == nil {
		enabled := true
		c.Logging.FileEnabled = &enabled
	}
	c.Logging.Level = strings.ToLower(strings.TrimSpace(c.Logging.Level))
	switch c.Logging.Level {
	case "":
		c.Logging.Level = "info"
	case "warning":
		c.Logging.Level = "warn"
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("logging.level must be one of debug, info, warn, error (got %q)", c.Logging.Level)
	}
	c.Logging.ConsoleFormat = strings.ToLower(strings.TrimSpace(c.Logging.ConsoleFormat))
	switch c.Logging.ConsoleFormat {
	case "":
		c.Logging.ConsoleFormat = "text"
	case "text", "json":
	default:
		return fmt.Errorf("logging.console_format must be text or json (got %q)", c.Logging.ConsoleFormat)
	}
	c.Logging.Directory = filepath.Join(c.Storage.DataDir, "logs")
	if c.Logging.MaxTotalSizeMB == 0 {
		c.Logging.MaxTotalSizeMB = DefaultLogMaxTotalSizeMB
	}
	if c.Logging.MaxTotalSizeMB < MinLogMaxTotalSizeMB || c.Logging.MaxTotalSizeMB > MaxLogMaxTotalSizeMB {
		return fmt.Errorf("logging.max_total_size_mb must be between %d and %d", MinLogMaxTotalSizeMB, MaxLogMaxTotalSizeMB)
	}
	if c.Logging.RetentionDays == nil {
		days := 14
		c.Logging.RetentionDays = &days
	}
	if *c.Logging.RetentionDays < 0 || *c.Logging.RetentionDays > 3650 {
		return errors.New("logging.retention_days must be between 0 and 3650")
	}
	if c.Scanner.MaxDepth == 0 {
		c.Scanner.MaxDepth = 5
	}
	if len(c.Scanner.VideoExtensions) == 0 {
		c.Scanner.VideoExtensions = append([]string{}, defaultVideoExtensions...)
	}
	if c.Generation.Concurrency == 0 {
		c.Generation.Concurrency = DefaultGenerationConcurrency
	}
	if c.Generation.Concurrency < 1 || c.Generation.Concurrency > MaxGenerationConcurrency {
		return fmt.Errorf("generation.concurrency must be between 1 and %d", MaxGenerationConcurrency)
	}
	if c.Preview.FFmpegThreads == 0 {
		c.Preview.FFmpegThreads = 1
	}
	if c.Preview.FFmpegThreads < 1 || c.Preview.FFmpegThreads > 16 {
		return fmt.Errorf("preview.ffmpeg_threads must be between 1 and 16")
	}
	if c.Preview.FFmpegPath == "" {
		c.Preview.FFmpegPath = "ffmpeg"
	}
	if c.Preview.FFprobePath == "" {
		c.Preview.FFprobePath = "ffprobe"
	}
	if c.Preview.DurationSeconds != 3 {
		c.Preview.DurationSeconds = 3
	}
	if c.Preview.Width == 0 {
		c.Preview.Width = 480
	}
	if c.Preview.Segments == 0 {
		c.Preview.Segments = 3
	}
	if c.Nightly.CronHour <= 0 || c.Nightly.CronHour > 23 {
		c.Nightly.CronHour = 1
	}
	if strings.TrimSpace(c.Nightly.StartTime) == "" {
		c.Nightly.StartTime = fmt.Sprintf("%02d:00", c.Nightly.CronHour)
	} else {
		startTime, err := NormalizeNightlyStartTime(c.Nightly.StartTime)
		if err != nil {
			return fmt.Errorf("nightly.start_time: %w", err)
		}
		c.Nightly.StartTime = startTime
	}
	if strings.TrimSpace(c.Nightly.Timezone) == "" {
		c.Nightly.Timezone = DefaultNightlyTimezone
	} else {
		timezone, err := NormalizeNightlyTimezone(c.Nightly.Timezone)
		if err != nil {
			return fmt.Errorf("nightly.timezone: %w", err)
		}
		c.Nightly.Timezone = timezone
	}
	if c.RemoteUpload.DiskReserveBytes <= 0 {
		c.RemoteUpload.DiskReserveBytes = 1 << 30
	}
	if c.RemoteUpload.IdleTimeoutSeconds <= 0 {
		c.RemoteUpload.IdleTimeoutSeconds = 120
	}
	return nil
}

func configFileMode(path string) os.FileMode {
	if st, err := os.Stat(path); err == nil {
		return st.Mode().Perm()
	}
	return 0o644
}

// writeFileAtomically replaces path only after the new bytes are fully written
// and synced in the same directory. A failed validation or write therefore
// never leaves a partially truncated configuration behind.
func writeFileAtomically(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set temporary config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	// Directory Sync is best-effort because several supported filesystems (and
	// Windows) reject syncing directory handles. The rename has already committed
	// at this point, so returning an error would falsely tell callers that the
	// save failed even though config.yaml was replaced.
	_ = atomicfile.SyncDirectory(dir)
	return nil
}
