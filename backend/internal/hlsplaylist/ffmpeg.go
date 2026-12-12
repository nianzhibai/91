package hlsplaylist

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

const (
	// DefaultFFmpegProbeTimeout bounds capability inspection of an FFmpeg/FFprobe binary.
	DefaultFFmpegProbeTimeout = 5 * time.Second
	maxFFmpegProbeOutputBytes = 256 * 1024
)

// FFmpegHLSCapabilities describes optional HLS demuxer flags. These flags
// cannot be selected by FFmpeg's version number because distributions backport
// them independently, including between patch releases of the same series.
type FFmpegHLSCapabilities struct {
	AllowedSegmentExtensions bool
	ExtensionPicky           bool
}

// ProbeFFmpegHLSCapabilities inspects executable's HLS demuxer help output
// with bounded output capture.
func ProbeFFmpegHLSCapabilities(ctx context.Context, executable string) (FFmpegHLSCapabilities, []byte, error) {
	cmd := exec.CommandContext(ctx, executable, "-hide_banner", "-h", "demuxer=hls")
	out := &cappedBuffer{max: maxFFmpegProbeOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return FFmpegHLSCapabilities{}, out.buf.Bytes(), err
	}
	raw := out.buf.Bytes()
	return ParseFFmpegHLSCapabilities(string(raw)), raw, nil
}

// ParseFFmpegHLSCapabilities parses `-h demuxer=hls` output for optional flags.
func ParseFFmpegHLSCapabilities(help string) FFmpegHLSCapabilities {
	var caps FFmpegHLSCapabilities
	for _, line := range strings.Split(help, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "-allowed_segment_extensions":
			caps.AllowedSegmentExtensions = true
		case "-extension_picky":
			caps.ExtensionPicky = true
		}
	}
	return caps
}

// FFmpegHLSInputOptions returns the common HLS demuxer input flags for caps.
func FFmpegHLSInputOptions(caps FFmpegHLSCapabilities) []string {
	args := []string{
		"-protocol_whitelist", "http,https,tcp,tls,crypto",
		"-allowed_extensions", "ALL",
	}
	if caps.AllowedSegmentExtensions {
		args = append(args, "-allowed_segment_extensions", "ALL")
	}
	if caps.ExtensionPicky {
		args = append(args, "-extension_picky", "0")
	}
	return args
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	remaining := b.max - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}
