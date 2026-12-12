package scriptcrawler

import (
	"context"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/hlsplaylist"
)

const ffmpegHLSCapabilityProbeTimeout = hlsplaylist.DefaultFFmpegProbeTimeout

type ffmpegHLSCapabilities struct {
	allowedSegmentExtensions bool
	extensionPicky           bool
}

func (c *Importer) ffmpegHLSInputOptions(ctx context.Context) []string {
	c.hlsCapsOnce.Do(func() {
		// Capability discovery should not be permanently poisoned by a canceled
		// crawl. Bound it independently and cache the result for this crawler.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ffmpegHLSCapabilityProbeTimeout)
		defer cancel()

		caps, err := probeFFmpegHLSCapabilities(probeCtx, c.cfg.FFmpegPath)
		if err != nil {
			applog.Warn(probeCtx, "inspect ffmpeg HLS capabilities failed; using legacy-compatible options", err, "component", applog.ComponentCrawler, "stage", "hls")
			return
		}
		c.hlsCaps = caps
	})
	return buildFFmpegHLSInputOptions(c.hlsCaps)
}

func probeFFmpegHLSCapabilities(ctx context.Context, ffmpegPath string) (ffmpegHLSCapabilities, error) {
	caps, out, err := hlsplaylist.ProbeFFmpegHLSCapabilities(ctx, ffmpegPath)
	if err != nil {
		return ffmpegHLSCapabilities{}, mediaCommandError("ffmpeg hls capability probe", err, out)
	}
	return ffmpegHLSCapabilities{
		allowedSegmentExtensions: caps.AllowedSegmentExtensions,
		extensionPicky:           caps.ExtensionPicky,
	}, nil
}

func parseFFmpegHLSCapabilities(help string) ffmpegHLSCapabilities {
	caps := hlsplaylist.ParseFFmpegHLSCapabilities(help)
	return ffmpegHLSCapabilities{
		allowedSegmentExtensions: caps.AllowedSegmentExtensions,
		extensionPicky:           caps.ExtensionPicky,
	}
}

func buildFFmpegHLSInputOptions(caps ffmpegHLSCapabilities) []string {
	return hlsplaylist.FFmpegHLSInputOptions(hlsplaylist.FFmpegHLSCapabilities{
		AllowedSegmentExtensions: caps.allowedSegmentExtensions,
		ExtensionPicky:           caps.extensionPicky,
	})
}
