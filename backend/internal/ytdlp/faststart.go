package ytdlp

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

const (
	maxMP4TopLevelBoxes   = 200000
	remuxDiskPollInterval = time.Second
)

// mp4NeedsFaststartRemux inspects top-level ISO BMFF boxes and reports whether
// an MP4 file needs a lossless faststart remux for progressive HTML5 playback:
//   - fragmented MP4 (any top-level "moof" box, e.g. single-stream HLS/fMP4
//     concatenated by yt-dlp without triggering the Merger postprocessor), or
//   - non-faststart MP4 ("mdat" appears before "moov").
//
// Standard faststart MP4 files ("ftyp", "moov", ..., "mdat") and non-MP4
// containers return false in a few small header reads.
func mp4NeedsFaststartRemux(path string) (bool, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v":
	default:
		return false, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	fileSize := info.Size()
	if fileSize < 8 {
		return false, nil
	}

	var hdr [16]byte
	var offset int64
	sawMoov := false
	for boxes := 0; boxes < maxMP4TopLevelBoxes && offset+8 <= fileSize; boxes++ {
		if _, err := f.ReadAt(hdr[:8], offset); err != nil {
			return false, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		switch {
		case boxSize == 1:
			if offset+16 > fileSize {
				return false, nil
			}
			if _, err := f.ReadAt(hdr[8:16], offset+8); err != nil {
				return false, err
			}
			size64 := binary.BigEndian.Uint64(hdr[8:16])
			if size64 < 16 || size64 > uint64(fileSize-offset) {
				return false, nil
			}
			boxSize = int64(size64)
		case boxSize == 0:
			boxSize = fileSize - offset
		case boxSize < 8 || boxSize > fileSize-offset:
			return false, nil
		}

		if offset == 0 && boxType != "ftyp" {
			return false, nil
		}
		switch boxType {
		case "moof":
			return true, nil
		case "moov":
			sawMoov = true
		case "mdat":
			if !sawMoov {
				return true, nil
			}
		}
		offset += boxSize
	}
	return false, nil
}

// normalizeMP4Faststart losslessly remuxes a fragmented or moov-at-tail MP4 in
// place so browsers can read the full moov sample index at the start of the
// file without scanning the entire media payload.
func normalizeMP4Faststart(
	ctx context.Context,
	runCtx context.Context,
	ffmpegPath string,
	mediaPath string,
	workDir string,
	currentSize int64,
	maxFileSize int64,
	checkDisk func(int64) bool,
	onRemuxStart func(),
) (int64, error) {
	needsRemux, err := mp4NeedsFaststartRemux(mediaPath)
	if err != nil || !needsRemux {
		return currentSize, nil
	}

	if onRemuxStart != nil {
		onRemuxStart()
	}
	if checkDisk != nil && checkDisk(dirSizeBytes(workDir)) {
		return 0, classifyCommandError(nil, "", false, false, true)
	}

	ff := strings.TrimSpace(ffmpegPath)
	if ff == "" {
		ff = "ffmpeg"
	}
	tmpOut := filepath.Join(workDir, ".faststart-"+filepath.Base(mediaPath))
	_ = os.Remove(tmpOut)
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpOut)
		}
	}()

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-i", mediaPath,
		"-map", "0:v?",
		"-map", "0:a?",
		"-c", "copy",
		"-movflags", "+faststart",
		"-f", "mp4",
		tmpOut,
	}
	cmd := exec.Command(ff, args...)
	cmd.Env = cleanCommandEnv()
	setProcAttr(cmd)

	var stderrBuf limitedBuffer
	stderrBuf.limit = maxStderrCapture
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		applog.Warn(ctx, "yt-dlp faststart remux skipped", err,
			"component", applog.ComponentUpload,
			"stage", "ytdlp_remuxing",
		)
		return currentSize, nil
	}

	var diskLowFired atomic.Bool
	var stopOnce sync.Once
	stopCmd := func() {
		stopOnce.Do(func() {
			terminateProcessGroup(cmd)
			time.AfterFunc(2*time.Second, func() {
				killProcessGroup(cmd)
			})
		})
	}

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			stopCmd()
		case <-doneCh:
		}
	}()

	var monitorDone chan struct{}
	if checkDisk != nil {
		monitorDone = make(chan struct{})
		go func() {
			defer close(monitorDone)
			ticker := time.NewTicker(remuxDiskPollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-runCtx.Done():
					return
				case <-ticker.C:
					if checkDisk(dirSizeBytes(workDir)) {
						diskLowFired.Store(true)
						stopCmd()
						return
					}
				}
			}
		}()
	}

	waitErr := cmd.Wait()
	close(doneCh)
	if monitorDone != nil {
		<-monitorDone
	}

	if waitErr != nil {
		if diskLowFired.Load() {
			return 0, classifyCommandError(waitErr, stderrBuf.String(), false, false, true)
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return 0, classifyCommandError(waitErr, stderrBuf.String(), true, false, false)
		}
		applog.Warn(ctx, "yt-dlp faststart remux skipped", waitErr,
			"component", applog.ComponentUpload,
			"stage", "ytdlp_remuxing",
			"stderr", strings.TrimSpace(stderrBuf.String()),
		)
		return currentSize, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	outInfo, err := os.Stat(tmpOut)
	if err != nil || !outInfo.Mode().IsRegular() || outInfo.Size() <= 0 {
		applog.Warn(ctx, "yt-dlp faststart remux produced empty output", err,
			"component", applog.ComponentUpload,
			"stage", "ytdlp_remuxing",
		)
		return currentSize, nil
	}
	if maxFileSize > 0 && outInfo.Size() > maxFileSize {
		return 0, &mediaimport.SourceError{Message: "视频超过配置的单文件大小限制"}
	}
	if stillNeeds, checkErr := mp4NeedsFaststartRemux(tmpOut); checkErr != nil || stillNeeds {
		applog.Warn(ctx, "yt-dlp faststart remux output still non-faststart", checkErr,
			"component", applog.ComponentUpload,
			"stage", "ytdlp_remuxing",
		)
		return currentSize, nil
	}
	if err := os.Rename(tmpOut, mediaPath); err != nil {
		return 0, err
	}
	keepTmp = true
	return outInfo.Size(), nil
}
