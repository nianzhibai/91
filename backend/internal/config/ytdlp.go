package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nianzhibai/91/backend/internal/scopedproxy"
	"gopkg.in/yaml.v3"
)

const (
	DefaultYTDLPBinaryPath         = "yt-dlp"
	DefaultYTDLPMaxHeight          = 1080
	DefaultYTDLPMaxFileSizeBytes   = int64(4 << 30)
	DefaultYTDLPMaxDurationSeconds = 14400
	DefaultYTDLPMaxPlaylistItems   = 10
	DefaultYTDLPTimeoutSeconds     = 1800
	DefaultYTDLPConcurrency        = 1
	MaxYTDLPConcurrency            = 3
)

var ytdlpImpersonatePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

type YTDLP struct {
	Enabled            bool   `yaml:"enabled" json:"enabled"`
	BinaryPath         string `yaml:"binary_path" json:"binaryPath"`
	JSRuntimePath      string `yaml:"js_runtime_path" json:"jsRuntimePath"`
	Proxy              string `yaml:"proxy" json:"-"`
	CookiesDir         string `yaml:"cookies_dir" json:"cookiesDir"`
	MaxHeight          *int   `yaml:"max_height" json:"maxHeight"`
	Format             string `yaml:"format" json:"format"`
	MaxFileSizeBytes   int64  `yaml:"max_file_size_bytes" json:"maxFileSizeBytes"`
	MaxDurationSeconds int    `yaml:"max_duration" json:"maxDurationSeconds"`
	MaxPlaylistItems   int    `yaml:"max_playlist_items" json:"maxPlaylistItems"`
	TimeoutSeconds     int    `yaml:"timeout_seconds" json:"timeoutSeconds"`
	Concurrency        int    `yaml:"concurrency" json:"concurrency"`
	UseSourceThumbnail *bool  `yaml:"use_source_thumbnail" json:"useSourceThumbnail"`
	Impersonate        string `yaml:"impersonate" json:"impersonate"`

	// Runtime-resolved absolute directories, never serialized to YAML/JSON.
	CookiesRoot string `yaml:"-" json:"-"`
	ToolsRoot   string `yaml:"-" json:"-"`
	WorkRoot    string `yaml:"-" json:"-"`
}

func (y *YTDLP) UnmarshalYAML(node *yaml.Node) error {
	var fields struct {
		MaxHeight          any `yaml:"max_height"`
		MaxDurationSeconds any `yaml:"max_duration"`
		MaxPlaylistItems   any `yaml:"max_playlist_items"`
		TimeoutSeconds     any `yaml:"timeout_seconds"`
		Concurrency        any `yaml:"concurrency"`
	}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	for _, check := range []struct {
		value any
		name  string
	}{
		{fields.MaxHeight, "ytdlp.max_height"},
		{fields.MaxDurationSeconds, "ytdlp.max_duration"},
		{fields.MaxPlaylistItems, "ytdlp.max_playlist_items"},
		{fields.TimeoutSeconds, "ytdlp.timeout_seconds"},
		{fields.Concurrency, "ytdlp.concurrency"},
	} {
		if check.value != nil {
			if _, ok := check.value.(int); !ok {
				return errors.New(check.name + " 必须为整数")
			}
		}
	}
	type plain YTDLP
	return node.Decode((*plain)(y))
}

func (y YTDLP) EffectiveMaxHeight() int {
	if y.MaxHeight == nil {
		return DefaultYTDLPMaxHeight
	}
	return *y.MaxHeight
}

func (y YTDLP) UsesSourceThumbnail() bool {
	return y.UseSourceThumbnail == nil || *y.UseSourceThumbnail
}

func (y *YTDLP) Validate() error {
	y.BinaryPath = strings.TrimSpace(y.BinaryPath)
	if y.BinaryPath == "" {
		y.BinaryPath = DefaultYTDLPBinaryPath
	}
	if strings.ContainsAny(y.BinaryPath, "\x00\r\n") {
		return errors.New("ytdlp.binary_path 路径无效")
	}
	y.JSRuntimePath = strings.TrimSpace(y.JSRuntimePath)
	if strings.ContainsAny(y.JSRuntimePath, "\x00\r\n") {
		return errors.New("ytdlp.js_runtime_path 路径无效")
	}
	proxy, err := scopedproxy.Normalize(y.Proxy)
	if err != nil {
		return errors.New("ytdlp.proxy 必须为有效的 HTTP、HTTPS、SOCKS5 或 SOCKS5H 代理地址")
	}
	y.Proxy = proxy
	y.CookiesDir = strings.TrimSpace(y.CookiesDir)
	if strings.ContainsAny(y.CookiesDir, "\x00\r\n") {
		return errors.New("ytdlp.cookies_dir 路径无效")
	}
	if y.MaxHeight == nil {
		v := DefaultYTDLPMaxHeight
		y.MaxHeight = &v
	}
	if *y.MaxHeight < 0 || *y.MaxHeight > 8640 {
		return errors.New("ytdlp.max_height 必须在 0 到 8640 之间")
	}
	y.Format = strings.TrimSpace(y.Format)
	if strings.ContainsAny(y.Format, "\x00\r\n") || len(y.Format) > 512 {
		return errors.New("ytdlp.format 无效")
	}
	if y.MaxFileSizeBytes == 0 {
		y.MaxFileSizeBytes = DefaultYTDLPMaxFileSizeBytes
	}
	if y.MaxFileSizeBytes < 1 || y.MaxFileSizeBytes > 16<<30 {
		return errors.New("ytdlp.max_file_size_bytes 必须在 1 字节到 16 GiB 之间")
	}
	if y.MaxDurationSeconds == 0 {
		y.MaxDurationSeconds = DefaultYTDLPMaxDurationSeconds
	}
	if y.MaxDurationSeconds < 60 || y.MaxDurationSeconds > 86400 {
		return errors.New("ytdlp.max_duration 必须在 60 到 86400 之间")
	}
	if y.MaxPlaylistItems == 0 {
		y.MaxPlaylistItems = DefaultYTDLPMaxPlaylistItems
	}
	if y.MaxPlaylistItems < 1 || y.MaxPlaylistItems > 50 {
		return errors.New("ytdlp.max_playlist_items 必须在 1 到 50 之间")
	}
	if y.TimeoutSeconds == 0 {
		y.TimeoutSeconds = DefaultYTDLPTimeoutSeconds
	}
	if y.TimeoutSeconds < 30 || y.TimeoutSeconds > 86400 {
		return errors.New("ytdlp.timeout_seconds 必须在 30 到 86400 之间")
	}
	if y.Concurrency == 0 {
		y.Concurrency = DefaultYTDLPConcurrency
	}
	if y.Concurrency < 1 || y.Concurrency > MaxYTDLPConcurrency {
		return errors.New("ytdlp.concurrency 必须在 1 到 3 之间")
	}
	if y.UseSourceThumbnail == nil {
		v := true
		y.UseSourceThumbnail = &v
	}
	y.Impersonate = strings.TrimSpace(y.Impersonate)
	if y.Impersonate != "" && !ytdlpImpersonatePattern.MatchString(y.Impersonate) {
		return errors.New("ytdlp.impersonate 仅允许字母、数字及 . _ : - 字符")
	}
	return nil
}

// YTDLPSettings returns an isolated copy of the validated live yt-dlp configuration.
func (m *Manager) YTDLPSettings() YTDLP {
	if m == nil {
		cfg := YTDLP{}
		_ = cfg.Validate()
		return cfg
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg := m.current.YTDLP
	if cfg.MaxHeight != nil {
		v := *cfg.MaxHeight
		cfg.MaxHeight = &v
	}
	if cfg.UseSourceThumbnail != nil {
		v := *cfg.UseSourceThumbnail
		cfg.UseSourceThumbnail = &v
	}
	cookiesRoot := cfg.CookiesDir
	if cookiesRoot == "" {
		cookiesRoot = filepath.Join(m.ytdlpRoot, "cookies")
	} else if !filepath.IsAbs(cookiesRoot) {
		cookiesRoot = filepath.Join(m.workingDir, cookiesRoot)
	}
	cfg.CookiesRoot = filepath.Clean(cookiesRoot)
	cfg.ToolsRoot = filepath.Clean(m.toolsRoot)
	cfg.WorkRoot = filepath.Clean(filepath.Join(m.ytdlpRoot, "work"))
	return cfg
}
