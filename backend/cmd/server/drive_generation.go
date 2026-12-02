package main

import (
	"context"
	"fmt"
	"time"

	"github.com/nianzhibai/91/backend/internal/api"
)

// requestDriveGeneration retries every failed generation kind for the drive,
// lifts deferrals, and wakes its runner. Missing durations alone are probed in
// the background while the drive reports ready.
func (a *App) requestDriveGeneration(ctx context.Context, driveID string) (api.DriveGenerationResult, error) {
	if _, err := a.cat.GetDrive(ctx, driveID); err != nil {
		return api.DriveGenerationResult{}, err
	}
	taskCtx, done, admitted := a.registerDriveTaskContext(ctx, driveID, 0)
	if !admitted {
		return api.DriveGenerationResult{State: "busy", Message: "当前网盘配置正在切换或正在删除，请稍后重试"}, nil
	}
	defer done()
	if a.generationRunner(driveID) == nil {
		return api.DriveGenerationResult{}, fmt.Errorf("资源生成服务尚未就绪，请稍后重试")
	}
	if _, err := a.resetFailedGeneration(taskCtx, driveID); err != nil {
		return api.DriveGenerationResult{}, err
	}
	previewsEnabled := a.previewEnabled()
	counts, err := a.cat.CountDueGeneration(taskCtx, driveID, previewsEnabled, time.Now())
	if err != nil {
		return api.DriveGenerationResult{}, err
	}
	if counts.Fingerprints > 0 || counts.Media > 0 || counts.Thumbnails > 0 {
		a.wakeDriveGeneration(driveID)
		return api.DriveGenerationResult{State: "started", Message: "已触发资源生成"}, nil
	}
	stats, err := a.cat.CountDriveAssetStatsForDrive(taskCtx, driveID)
	if err != nil {
		return api.DriveGenerationResult{}, err
	}
	remaining := stats.Thumbnails[driveID].Pending + stats.Thumbnails[driveID].Failed +
		stats.Fingerprints[driveID].Pending + stats.Fingerprints[driveID].Failed +
		stats.Teasers[driveID].Failed
	if previewsEnabled {
		remaining += stats.Teasers[driveID].Pending
	}
	if remaining > 0 {
		return api.DriveGenerationResult{}, fmt.Errorf("资源尚未就绪，但当前没有可生成的项目")
	}
	// Durations complete after the other steps; a drive with nothing else
	// due may still have some to probe.
	if counts.Any() {
		a.wakeDriveGeneration(driveID)
	}
	return api.DriveGenerationResult{State: "ready", Message: "资源已全部就绪"}, nil
}
