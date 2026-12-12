package mediaasset

import (
	"math"
	"strconv"
	"strings"
)

const (
	// DurationSanityMinFileSize is the minimum file size before applying the
	// permissive minimum-bitrate duration sanity bound.
	DurationSanityMinFileSize = int64(1 << 20)
	// MinimumMediaBytesPerSecond rejects gross unit/corruption mistakes (such as
	// a 24 MB file recorded as several million seconds) without judging quality.
	MinimumMediaBytesPerSecond = 16.0
	// MaximumAcceptedMediaDurationSec caps accepted durations at 10 years.
	MaximumAcceptedMediaDurationSec = 10 * 365 * 24 * 60 * 60
)

// ProbeStream captures the subset of ffprobe stream metadata used for duration
// selection and validation.
type ProbeStream struct {
	CodecType string `json:"codec_type"`
	Duration  string `json:"duration"`
}

// ProbeFormat captures the subset of ffprobe container format metadata used for
// duration selection and validation.
type ProbeFormat struct {
	Duration  string `json:"duration"`
	StartTime string `json:"start_time"`
}

// MediaProbe is the shared ffprobe payload structure used by both crawler
// ingress probing and preview generation.
type MediaProbe struct {
	Streams []ProbeStream `json:"streams"`
	Format  ProbeFormat   `json:"format"`
}

// ParseProbeDuration parses a numeric ffprobe duration string in seconds,
// returning 0 for missing, "N/A", NaN, or infinite values.
func ParseProbeDuration(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "N/A" {
		return 0
	}
	d, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) {
		return 0
	}
	return d
}

// PreferredSourceDuration avoids trusting a container timeline stretched by an
// auxiliary stream (e.g. a longer audio track). It selects the longest positive
// video stream duration first and falls back to container format duration.
func PreferredSourceDuration(probe MediaProbe) float64 {
	var videoDuration float64
	for _, stream := range probe.Streams {
		if !strings.EqualFold(stream.CodecType, "video") {
			continue
		}
		if duration := ParseProbeDuration(stream.Duration); duration > videoDuration {
			videoDuration = duration
		}
	}
	if videoDuration > 0 {
		return videoDuration
	}
	formatDuration := ParseProbeDuration(probe.Format.Duration)
	if formatDuration > 0 {
		return formatDuration
	}
	return 0
}

// PlausibleMediaDuration reports whether duration (in seconds) is valid and
// plausible for a media file of the given byte size.
func PlausibleMediaDuration(size int64, duration float64) bool {
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || duration > MaximumAcceptedMediaDurationSec {
		return false
	}
	if size < DurationSanityMinFileSize {
		return true
	}
	return float64(size)/duration >= MinimumMediaBytesPerSecond
}

// StoredDurationSeconds converts a probed floating-point duration into the
// persisted integer seconds value using the same plausibility and truncation
// rules across crawler ingress and preview probing.
func StoredDurationSeconds(size int64, duration float64) (int, bool) {
	if !PlausibleMediaDuration(size, duration) {
		return 0, false
	}
	return max(1, int(duration)), true
}
