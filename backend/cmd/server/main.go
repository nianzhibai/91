package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/backuptransfer"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/crawlerupload"
	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/frontend"
	"github.com/nianzhibai/91/backend/internal/httpapi"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
	"github.com/nianzhibai/91/backend/internal/nightly"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/subtitles"
	"github.com/nianzhibai/91/backend/internal/telegram"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

const (
	blacklistSourceDeletePace            = 250 * time.Millisecond
	blacklistSourceDeleteDefaultCooldown = 30 * time.Second
	blacklistSourceDeleteMaxAttempts     = 4
)

func main() {
	if handled, err := runServerCommand(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// Bootstrap console logging to stderr before configuration paths are resolved.
	bootstrapLogs, _ := applog.OpenRuntime(applog.RuntimeConfig{
		Level:         applog.LevelInfo,
		ConsoleFormat: applog.ConsoleFormatText,
		ConsoleWriter: os.Stderr,
		FileEnabled:   false,
	})
	bootstrapLogs.InstallDefault()

	cfgPath := applicationConfigPath()
	workingDir, err := os.Getwd()
	if err != nil {
		exitFatal("resolve startup directory", err)
	}
	fileConfig, cfg, err := loadStartupApplicationConfig(cfgPath, workingDir)
	if err != nil {
		exitFatal("load config", err)
	}

	// A restore is activated before SQLite is opened. The switch itself only
	// uses same-directory renames; opening and migrating the restored catalog
	// below is the commit check. If that check fails, every switched path is
	// returned to its pre-restore value.
	dataRoot := cfg.Storage.DataDir
	_, pendingRestoreStatErr := os.Stat(backup.PendingMarkerPath(dataRoot))
	pendingRestoreAtStartup := pendingRestoreStatErr == nil
	appliedRestore, err := backup.ApplyPendingRestore(dataRoot)
	if err != nil {
		exitFatal("apply pending restore", err)
	}
	// Reload after either applying a restore or resuming an interrupted
	// rollback. The config read before ApplyPendingRestore may have belonged to
	// the opposite side of the directory switch.
	if appliedRestore != nil || pendingRestoreAtStartup {
		fileConfig, cfg, err = loadStartupApplicationConfig(cfgPath, workingDir)
		if err != nil {
			if appliedRestore != nil {
				if rollbackErr := backup.RollbackAppliedRestore(appliedRestore, err); rollbackErr != nil {
					exitFatal("reload restored config and rollback failed", err, "rollbackError", rollbackErr.Error())
				}
				exitFatal("reload restored config failed; old data restored", err)
			}
			exitFatal("reload config after restore rollback", err)
		}
	}

	logRuntime := openRuntimeLogs(cfg.Logging)
	defer func() {
		if err := logRuntime.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close runtime log: %s\n", applog.Redact(err.Error()))
		}
	}()
	logStore := logRuntime.Store()
	if err := os.MkdirAll(filepath.Dir(cfg.Storage.DBPath), 0o755); err != nil {
		exitFatal("mkdir db dir", err, "dir", filepath.Dir(cfg.Storage.DBPath))
	}
	if err := os.MkdirAll(cfg.Storage.LocalPreviewDir, 0o755); err != nil {
		exitFatal("mkdir preview dir", err, "dir", cfg.Storage.LocalPreviewDir)
	}
	assetLease, err := acquireAssetDirectoryLease(cfg.Storage.LocalPreviewDir, cfg.Storage.DBPath)
	if err != nil {
		exitFatal("acquire generated asset directory lease", err)
	}
	defer func() {
		if closeErr := assetLease.Close(); closeErr != nil {
			applog.Warn(context.Background(), "release generated asset directory lease failed", closeErr, "component", applog.ComponentServer)
		}
	}()
	removeRetiredFrameSignatureCache(cfg.Storage.LocalPreviewDir)

	cat, err := openStartupCatalog(context.Background(), cfg.Storage, appliedRestore)
	if err != nil {
		exitFatal("open startup catalog", err)
	}
	defer cat.Close()
	configManager, err := config.NewManager(cfgPath)
	if err != nil {
		exitFatal("configure config manager", err)
	}
	if err := migrateApplicationConfig(context.Background(), cat, configManager); err != nil {
		exitFatal("migrate config.yaml", err)
	}
	fileConfig, cfg, err = loadApplicationConfig(cfgPath, workingDir)
	if err != nil {
		exitFatal("reload migrated config", err)
	}

	app := &App{
		cfg:            cfg,
		cat:            cat,
		configManager:  configManager,
		logRuntime:     logRuntime,
		registry:       proxy.NewRegistry(),
		scriptCrawlers: make(map[string]*scriptcrawler.Crawler),
	}
	app.proxy = proxy.New(app.registry)
	app.proxy.SetAllowForcedRelay(cfg.Proxy.AllowsForcedRelay())
	app.proxy.SetStreamStatusReporter(app.recordPlaybackDriveStatus)
	app.crawlerUploader = crawlerupload.New(crawlerupload.Config{
		Catalog:          cat,
		Registry:         app.registry,
		GetDrive:         app.activeDriveConfig,
		PreviewEnabled:   app.previewEnabled,
		CommonThumbDir:   app.commonThumbsDir(),
		OnUploadProgress: app.updateCrawlerUploadProgress,
	})

	// 初始化本地内置盘；外部云盘放到 HTTP 服务启动后异步挂载，避免上游
	// 登录态校验拖慢端口监听。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := configManager.SetApply(func(settings config.LiveSettings) error {
		return app.applyLiveConfig(ctx, settings)
	}); err != nil {
		exitFatal("apply initial live configuration", err)
	}

	legacyCrawlerStats, err := app.cleanupLegacyDeletedCrawlers(ctx)
	if err != nil {
		applog.Warn(ctx, "legacy deleted crawler cleanup incomplete", err,
			"component", applog.ComponentCrawler,
			"stage", "maintenance",
			"removedCrawlers", legacyCrawlerStats.RemovedCrawlers,
			"removedVideos", legacyCrawlerStats.RemovedVideos,
		)
	} else if legacyCrawlerStats.RemovedCrawlers > 0 {
		applog.Info(ctx, "removed legacy deleted crawlers",
			"component", applog.ComponentCrawler,
			"stage", "maintenance",
			"removedCrawlers", legacyCrawlerStats.RemovedCrawlers,
			"removedVideos", legacyCrawlerStats.RemovedVideos,
		)
	}
	orphanStats, err := app.cleanupOrphanCrawlerArtifacts(ctx)
	if err != nil {
		applog.Warn(ctx, "orphan crawler artifact cleanup incomplete", err,
			"component", applog.ComponentCrawler,
			"stage", "maintenance",
			"reconciledPartFiles", orphanStats.ReconciledPartFiles,
			"removedWorkspaces", orphanStats.RemovedWorkspaces,
			"removedPartFiles", orphanStats.RemovedPartFiles,
			"removedScriptImports", orphanStats.RemovedScriptImports,
		)
	} else if orphanStats.ReconciledPartFiles > 0 || orphanStats.RemovedWorkspaces > 0 || orphanStats.RemovedPartFiles > 0 || orphanStats.RemovedScriptImports > 0 {
		applog.Info(ctx, "cleaned orphan crawler artifacts",
			"component", applog.ComponentCrawler,
			"stage", "maintenance",
			"reconciledPartFiles", orphanStats.ReconciledPartFiles,
			"removedWorkspaces", orphanStats.RemovedWorkspaces,
			"removedPartFiles", orphanStats.RemovedPartFiles,
			"removedScriptImports", orphanStats.RemovedScriptImports,
		)
	}
	app.loadTheme(ctx)
	if orphans, err := app.cat.ListVideosWithMissingDrive(ctx); err != nil {
		applog.Warn(ctx, "inspect orphan drive videos failed", err, "component", applog.ComponentCatalog, "stage", "maintenance")
	} else if len(orphans) > 0 {
		applog.Info(ctx, "preserved videos with missing drive metadata; assets are removed only by an explicit drive deletion",
			"component", applog.ComponentCatalog,
			"stage", "maintenance",
			"count", len(orphans),
		)
	}
	if err := app.attachLocalUpload(ctx); err != nil {
		applog.Error(ctx, "attach local upload failed", err, "component", applog.ComponentUpload, "stage", "local")
	}
	if err := app.cleanupTelegramUploadSources(ctx); err != nil {
		applog.Warn(ctx, "telegram upload startup source cleanup failed", err, "component", applog.ComponentTelegram, "stage", "cleanup")
	}
	go app.runDeletedVideoAssetCleanup(ctx)

	telegramService := telegram.NewIntegration(cat, configManager, app.localUploadDir(), cfg.RemoteUpload.DiskReserveBytes)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = telegramService.Shutdown(shutdownCtx)
	}()

	ytdlpService := ytdlp.NewService(ytdlp.ServiceConfig{
		Catalog:       cat,
		ConfigManager: configManager,
		FFmpegPath:    cfg.Preview.FFmpegPath,
		DiskReserve:   cfg.RemoteUpload.DiskReserveBytes,
	})

	remoteUploader, err := mediaimport.New(mediaimport.Config{
		TelegramSource: telegramService,
		YTDLPSource:    ytdlpService,
		Catalog:        cat,
		UploadDir:      app.localUploadDir(),
		CommonThumbDir: app.commonThumbsDir(),
		FFprobePath:    cfg.Preview.FFprobePath,
		DiskReserve:    cfg.RemoteUpload.DiskReserveBytes,
		IdleTimeout:    time.Duration(cfg.RemoteUpload.IdleTimeoutSeconds) * time.Second,
		OnVideoUploaded: func(v *catalog.Video) {
			app.wakeDriveGeneration(v.DriveID)
		},
	})
	if err != nil {
		exitFatal("configure remote upload", err)
	}
	if err := remoteUploader.Start(ctx); err != nil {
		exitFatal("start remote upload", err)
	}
	app.wakeImports = remoteUploader.Wake
	ytdlpService.SetWake(remoteUploader.Wake)
	telegramService.SetImportManager(remoteUploader)
	telegramService.SetExternalSpeed(ytdlpService.Speed)
	telegramService.Start(ctx)

	authr := &auth.Authenticator{Catalog: cat}
	versionFilePath := strings.TrimSpace(os.Getenv("VIDEO_VERSION_FILE"))
	if versionFilePath == "" {
		versionFilePath = filepath.Join(filepath.Dir(cfgPath), ".version")
	}
	imageVersion := strings.TrimSpace(os.Getenv("VIDEO_IMAGE_VERSION"))
	appVersion := imageVersion
	if appVersion == "" {
		appVersion = readVersionFile(versionFilePath)
	}
	githubRepo := strings.TrimSpace(os.Getenv("VIDEO_GITHUB_REPO"))
	if githubRepo == "" {
		githubRepo = strings.TrimSpace(os.Getenv("GITHUB_REPO"))
	}
	backupManager, err := backup.NewManager(backup.Config{
		Catalog:           cat,
		TelegramFilesRoot: func() string { return configManager.TelegramSettings().LocalFilesRoot },
		AppConfig:         fileConfig,
		RuntimeStorage:    cfg.Storage,
		ConfigPath:        cfgPath,
		AppVersion:        appVersion,
		RestartManaged:    restartIsManaged(),
	})
	if err != nil {
		exitFatal("configure backup service", err)
	}
	backupManager.Start(ctx)
	defer backupManager.Close()
	backupTransferManager, err := backuptransfer.New(backuptransfer.Config{
		Backups: backupManager,
		RootDir: filepath.Join(cfg.Storage.DataDir, "backups", ".peer-transfer"),
	})
	if err != nil {
		exitFatal("configure backup transfer service", err)
	}
	backupTransferManager.Start(ctx)
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := backupTransferManager.Shutdown(shutdownCtx); err != nil {
			applog.Warn(shutdownCtx, "backup transfer shutdown failed", err, "component", applog.ComponentBackup, "stage", "transfer")
		}
	}()

	apiServer := &api.Server{
		Catalog:        cat,
		Proxy:          app.proxy,
		SubtitleClient: subtitles.NewGuangYaPanClient(subtitles.GuangYaPanConfig{}),
		LocalDir:       cfg.Storage.LocalPreviewDir,
		UploadDir:      app.localUploadDir(),
		OnVideoUploaded: func(v *catalog.Video) {
			app.wakeDriveGeneration(v.DriveID)
		},
		RemoteUploads: remoteUploader,
		// 前台「不再展示」走拉黑逻辑：删记录 + 删本地封面/预览 + 写墓碑，
		// 保留网盘源文件（deleteSource=false）。后续任务不再入库；可重新发现的
		// 普通网盘/爬虫来源可在后台解除墓碑，操作本身不会立即触发扫盘或爬取。
		OnHideVideo: func(reqCtx context.Context, videoID string) error {
			_, err := app.deleteVideo(reqCtx, videoID, catalog.VideoDeletionOptions{})
			return err
		},
		GetTheme:             func() string { return app.Theme() },
		PreviewEnabled:       app.previewEnabled,
		SearchMatchDirectory: app.searchMatchDirectory,
	}
	app.onTagsChanged = apiServer.InvalidateTagCache

	adminServer := &api.AdminServer{
		Telegram:               telegramService,
		YTDLP:                  ytdlpService,
		Imports:                remoteUploader,
		Catalog:                cat,
		Auth:                   authr,
		Backups:                backupManager,
		BackupTransfers:        backupTransferManager,
		Logs:                   logStore,
		ConfigManager:          configManager,
		PreviewEnabled:         app.previewEnabled,
		SearchMatchDirectory:   app.searchMatchDirectory,
		GPU:                    app.generationHardware(),
		VersionFilePath:        versionFilePath,
		ImageVersion:           imageVersion,
		GitHubRepo:             githubRepo,
		LocalPreviewDir:        cfg.Storage.LocalPreviewDir,
		BeginDriveConfigUpdate: app.beginDriveConfigUpdate,
		OnDriveRuntimeConfigChanged: func(driveID string) error {
			return app.reloadDriveRuntime(ctx, driveID)
		},
		OnDriveGenerationParallelismChanged: func(driveID string) error {
			return app.applyDriveGenerationParallelism(ctx, driveID)
		},
		OnPrepareDriveDelete: func(deleteCtx context.Context, driveID string) error {
			app.cancelDriveTasks(ctx, driveID)
			return app.waitDriveTasksStopped(deleteCtx, driveID)
		},
		OnDriveDeleteCleanup: func(cleanupCtx context.Context, driveID string) (int, error) {
			return app.cleanupDriveVideosForDelete(cleanupCtx, driveID)
		},
		OnDriveRemoved: func(driveID string) {
			app.detachDrive(driveID)
		},
		OnScanRequested: func(requestCtx context.Context, driveID string) bool {
			taskCtx := applog.WithFields(ctx, applog.ContextFields(requestCtx))
			// 爬虫类 drive 的"重扫"等同于手动触发一次爬取；其它 drive 走标准 scan
			isScriptCrawler := false
			if d, err := app.cat.GetDrive(ctx, driveID); err == nil && d != nil {
				isScriptCrawler = d.Kind == scriptcrawler.Kind
			}
			if isScriptCrawler {
				return app.scheduleScriptCrawlerCrawl(taskCtx, driveID)
			}
			return app.scheduleScan(taskCtx, driveID)
		},
		OnCrawlerRunRequested: func(requestCtx context.Context, driveID string) (string, error) {
			return app.startScriptCrawlerCrawl(applog.WithFields(ctx, applog.ContextFields(requestCtx)), driveID)
		},
		OnCrawlerTaskCancel: func(driveID, taskID string) bool {
			app.mu.Lock()
			crawler := app.scriptCrawlers[driveID]
			app.mu.Unlock()
			return crawler != nil && crawler.CancelTask(taskID)
		},
		OnCrawlerUploadRequested: func(driveID string) (bool, string) {
			return app.scheduleManualCrawlerUploadMigration(ctx, driveID)
		},
		OnStopDriveTasks: func(driveID string) bool {
			return app.stopDriveTasks(ctx, driveID)
		},
		OnStopAllTasks: func() int {
			return app.stopAllDriveTasks(ctx)
		},
		OnRegenPreview: func(videoID string) {
			go app.regenPreview(ctx, videoID)
		},
		OnRegenAllPreviews: func() {
			go app.regenAllPreviews(ctx)
		},
		OnDriveGenerationRequested: app.requestDriveGeneration,
		OnDeleteVideo:              app.deleteVideo,
		OnDeleteMergedSource:       app.deleteMergedSource,
		OnMergeDuplicateReview:     app.mergeDuplicateReview,
		OnStartBlacklistSourceDelete: func(req api.BlacklistSourceDeleteRequest) bool {
			return app.startBlacklistSourceDelete(ctx, req)
		},
		GetBlacklistSourceDeleteStatus: func() api.BlacklistSourceDeleteStatus {
			return app.blacklistSourceDeleteStatus()
		},
		OnRemoveBlacklist: func(reqCtx context.Context, videoID string) error {
			return app.restoreDeletedVideo(reqCtx, videoID)
		},
		OnStartTagRetag: func() bool {
			return app.startTagRetag(ctx)
		},
		OnTagsChanged: apiServer.InvalidateTagCache,
		OnUserDeleted: apiServer.InvalidateUserState,
		GetTagJobStatus: func() api.TagJobStatus {
			return app.tagJobStatus()
		},
		GetDriveGenerationStatus: app.driveGenerationStatus,
		GetDriveGenerationStatuses: func() map[string]api.DriveGenerationStatuses {
			return app.driveGenerationStatuses()
		},
		GetPreviewGenerationVideoIDs: func() map[string]bool {
			return app.previewGenerationVideoIDs()
		},
		GetTheme: func() string { return app.Theme() },
		SetTheme: func(theme string) error {
			return app.SetTheme(ctx, theme)
		},
		OnRunScanAllJob: func() bool {
			if app.nightlyRunner != nil {
				return app.nightlyRunner.TriggerScanAll()
			}
			return false
		},
		GetNightlyJobStatus: func() api.NightlyJobStatus {
			return app.nightlyJobStatus()
		},
		ListDriveDirChildren: func(reqCtx context.Context, driveID, parentID string) ([]api.DriveDirEntry, error) {
			return app.listDriveDirChildren(reqCtx, driveID, parentID)
		},
	}

	r := chi.NewRouter()
	r.Use(requestLogMiddleware())
	r.Use(responseCompressionMiddleware)
	r.Use(middleware.Recoverer)
	r.Use(corsMiddleware(cfg.Server.AllowedOrigins))

	apiServer.RegisterRoutes(r, authr)
	builtinFrontend, _ := resolveFrontendDir()
	frontendManager, err := frontend.New(cfg.Storage.DataDir, builtinFrontend, httpapi.Version)
	if err != nil {
		exitFatal("prepare frontend storage", err)
	}
	if err := frontendManager.RetainBuiltin(); err != nil {
		exitFatal("retain bundled frontend", err)
	}
	adminServer.Frontend = frontendManager
	adminServer.Register(r, apiServer.RegisterAdminRoutes)
	if err := mountFrontend(r, frontendManager); err != nil {
		exitFatal("mount frontend", err)
	}

	// 凌晨流水线：每天按后台可热更新的 HH:mm + IANA 时区触发一次，依次运行以下阶段：
	//   Phase 1 并行扫所有非爬虫 / localupload 网盘 + 跳过策略/缺失确认清理 + 入队封面/预览视频
	//   Phase 1b 对账本地封面/预览文件 + 将丢失资产重置入队并等待补生成
	//   Phase 2 脚本爬虫 + 入队预览视频
	//   Phase 3 爬虫本地视频 → 云盘上传
	//   Phase 4 扫描爬虫本地目录并恢复已取消拉黑的视频
	//   Phase 5 全库重复视频维护：精确指纹去重 + 标题/时长/封面近似去重
	// 每个存储在自身资源生成完成后补全缺失时长，各存储独立推进。
	// 标签匹配不在夜间流水线中全库重算；新视频入库和管理员修改标签规则时按事件刷新。
	// admin "扫描所有网盘" 使用同一个 Runner 的独立 scan-all 模式，只运行
	// 云盘扫描、本地资产对账和全库重复维护，不触发爬虫、迁移或恢复，也不占用当天的定时执行标记。
	liveSettings := app.liveConfigSettings()
	app.nightlyRunner = nightly.New(nightly.Config{
		OnStatusChanged:             func() { cat.DriveEvents().Notify("", true, driveevents.ActivityChanged) },
		Settings:                    cat,
		Disabled:                    liveSettings.NightlyDisabled,
		StartTime:                   liveSettings.NightlyStartTime,
		Timezone:                    liveSettings.NightlyTimezone,
		ListScanTargets:             app.listScanTargetIDs,
		RunScan:                     app.runScan,
		ListCrawlerDrives:           app.listCrawlerDriveIDs,
		RunCrawlerCrawl:             app.runScriptCrawlerCrawl,
		CrawlerConcurrency:          2,
		WaitGenerationIdle:          app.waitAllGenerationIdle,
		RunLocalAssetReconciliation: app.reconcileLocalGeneratedAssets,

		RunTelegramUpload: app.runTelegramUploadMigration,

		RunDedupeAssetCleanup: app.cleanupDuplicateVideoAssets,
	})
	go configManager.Watch(ctx)
	go app.nightlyRunner.Run(ctx)

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	listener, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		exitFatal("listen failed", err, "addr", cfg.Server.Listen)
	}
	go func() {
		applog.Info(ctx, "91 backend listening on "+cfg.Server.Listen, "component", applog.ComponentServer, "addr", cfg.Server.Listen)
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			exitFatal("server error", err, "addr", cfg.Server.Listen)
		}
	}()
	go app.attachExistingDrives(ctx)
	go app.runStartupThumbnailNormalization(ctx)
	go app.migrateHiddenVideosToTombstone(ctx)

	// 等待退出信号或恢复任务要求的受控重启。
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	restoreRestart := false
	select {
	case <-sigs:
	case <-backupManager.RestartRequested():
		restoreRestart = true
	}
	signal.Stop(sigs)
	applog.Info(context.Background(), "shutting down", "component", applog.ComponentServer)
	cancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	remoteShutCtx, remoteShutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer remoteShutCancel()
	if err := remoteUploader.Shutdown(remoteShutCtx); err != nil {
		applog.Warn(remoteShutCtx, "remote upload shutdown failed", err, "component", applog.ComponentUpload, "stage", "shutdown")
	}
	if restoreRestart {
		// Keep the restore maintenance barrier held until process exit. Releasing
		// it here would let canceled background workers write after the target
		// snapshot that is about to replace the live database.
		applog.Info(context.Background(), "pending restore staged; exiting with restart code",
			"component", applog.ComponentBackup,
			"stage", "restore",
			"exitCode", backup.RestartExitCode,
		)
		os.Exit(backup.RestartExitCode)
	}
	backupManager.Close()
}

func exitFatal(msg string, err error, args ...any) {
	attrs := append([]any{"component", applog.ComponentServer}, args...)
	applog.Error(context.Background(), msg, err, attrs...)
	os.Exit(1)
}

func openRuntimeLogs(cfg config.Logging) *applog.Runtime {
	level, err := applog.ParseLevel(cfg.Level)
	if err != nil {
		level = applog.LevelInfo
	}
	format, err := applog.ParseConsoleFormat(cfg.ConsoleFormat)
	if err != nil {
		format = applog.ConsoleFormatText
	}
	rt, storeErr := applog.OpenRuntime(applog.RuntimeConfig{
		Directory:         cfg.Directory,
		Level:             level,
		ConsoleFormat:     format,
		ConsoleWriter:     os.Stderr,
		FileEnabled:       cfg.IsFileEnabled(),
		MaxTotalSizeBytes: int64(cfg.MaxTotalSizeMB) * 1024 * 1024,
		RetentionDays:     cfg.EffectiveRetentionDays(),
	})
	rt.InstallDefault()
	if storeErr != nil {
		applog.Warn(context.Background(), "durable runtime log store unavailable; falling back to console only", storeErr, "component", applog.ComponentServer, "stage", "logging", "dir", cfg.Directory)
	} else if rt.Store() != nil {
		applog.Info(context.Background(), "runtime log store enabled",
			"component", applog.ComponentServer,
			"stage", "logging",
			"db", rt.Store().DBPath(),
			"level", string(level),
			"consoleFormat", string(format),
			"maxTotalMB", cfg.MaxTotalSizeMB,
			"retentionDays", cfg.EffectiveRetentionDays(),
		)
	}
	return rt
}

func loadApplicationConfig(path, workingDir string) (*config.Config, *config.Config, error) {
	fileConfig, err := config.Load(path)
	if err != nil {
		return nil, nil, err
	}
	return resolveApplicationConfig(fileConfig, workingDir)
}

func loadStartupApplicationConfig(path, workingDir string) (*config.Config, *config.Config, error) {
	fileConfig, _, err := config.LoadStartup(path)
	if err != nil {
		return nil, nil, err
	}
	return resolveApplicationConfig(fileConfig, workingDir)
}

func resolveApplicationConfig(fileConfig *config.Config, workingDir string) (*config.Config, *config.Config, error) {
	runtimeStorage, err := config.ResolveStoragePaths(fileConfig.Storage, workingDir)
	if err != nil {
		return nil, nil, err
	}
	runtimeConfig := *fileConfig
	runtimeConfig.Storage = runtimeStorage
	runtimeLogging, err := config.ResolveLoggingPaths(fileConfig.Logging, workingDir)
	if err != nil {
		return nil, nil, err
	}
	runtimeConfig.Logging = runtimeLogging
	return fileConfig, &runtimeConfig, nil
}

// Convert legacy file references before workers, asset maintenance or HTTP
// handlers can observe paths tied to the previous deployment directory.
func openApplicationCatalog(storage config.Storage) (*catalog.Catalog, error) {
	cat, err := catalog.Open(storage.DBPath)
	if err != nil {
		return nil, err
	}
	changed, err := cat.MigrateManagedPaths(context.Background(), storage.LocalPreviewDir)
	if err != nil {
		_ = cat.Close()
		return nil, fmt.Errorf("convert managed file references: %w", err)
	}
	if changed > 0 {
		applog.Info(context.Background(), "converted catalog records to portable file references", "component", applog.ComponentCatalog, "stage", "storage", "count", changed)
	}
	return cat, nil
}

func readVersionFile(path string) string {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return ""
	}
	line := strings.SplitN(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n", 2)[0]
	return strings.TrimSpace(line)
}

func restartIsManaged() bool {
	if raw := strings.TrimSpace(os.Getenv("VIDEO_RESTART_MANAGED")); raw != "" {
		return parseBoolDefault(raw, false)
	}
	if strings.TrimSpace(os.Getenv("INVOCATION_ID")) != "" {
		return true
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	return false
}

func runHashPasswordCommand(r io.Reader, w io.Writer) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read password: %w", err)
	}
	password := strings.TrimRight(string(data), "\r\n")
	if err := auth.ValidatePassword(password); err != nil {
		return err
	}
	hashed, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	_, err = fmt.Fprintln(w, hashed)
	return err
}
