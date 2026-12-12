package preview

import (
	"context"
	"os"
	"os/exec"
	"sync"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/hlsplaylist"
)

// Distributions backport HLS extension checks independently of FFmpeg versions.
// Probe each configured executable once, including ffprobe's own demuxer.
var hlsInputCapabilities sync.Map

type hlsInputCapability struct {
	once sync.Once
	caps hlsplaylist.FFmpegHLSCapabilities
}

func mediaInputOptions(ctx context.Context, executable string, link *drives.StreamLink) []string {
	options := ffmpegHTTPInputOptions(link)
	if link == nil || link.Protocol != "hls" {
		return options
	}
	value, _ := hlsInputCapabilities.LoadOrStore(executable, &hlsInputCapability{})
	capability := value.(*hlsInputCapability)
	capability.once.Do(func() {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hlsplaylist.DefaultFFmpegProbeTimeout)
		defer cancel()
		caps, _, err := hlsplaylist.ProbeFFmpegHLSCapabilities(probeCtx, executable)
		if err != nil {
			return
		}
		capability.caps = caps
	})
	options = append(options, "-f", "hls")
	return append(options, hlsplaylist.FFmpegHLSInputOptions(capability.caps)...)
}

func mediaInputCommand(ctx context.Context, executable string, link *drives.StreamLink, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	if link != nil && link.Protocol == "hls" {
		// Go owns upstream transport; ambient proxies must not intercept loopback.
		cmd.Env = append(os.Environ(), "http_proxy=", "https_proxy=", "HTTP_PROXY=", "HTTPS_PROXY=", "all_proxy=", "ALL_PROXY=")
	}
	return cmd
}

// Preserve a relay's upstream error even when the decoder exits successfully
// or reports only a generic 4XX/cancellation error. Call this before recovery.
func mediaInputError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}
