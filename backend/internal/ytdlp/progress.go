package ytdlp

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	progressLinePrefix = "91PROG\t"
	fileLinePrefix     = "91FILE\t"
)

// Progress holds parsed structured progress emitted by yt-dlp.
type Progress struct {
	Status          string
	DownloadedBytes int64
	TotalBytes      int64
	SpeedBytesPerS  int64
	FragmentIndex   int64
	FragmentCount   int64
}

func parseProgressLine(line string) (Progress, bool) {
	if !strings.HasPrefix(line, progressLinePrefix) {
		return Progress{}, false
	}
	parts := strings.Split(strings.TrimPrefix(line, progressLinePrefix), "\t")
	if len(parts) < 5 {
		return Progress{}, false
	}
	p := Progress{
		Status:          strings.ToLower(strings.TrimSpace(parts[0])),
		DownloadedBytes: parseOptionalInt64(parts[1]),
		SpeedBytesPerS:  parseOptionalInt64(parts[4]),
	}
	total := parseOptionalInt64(parts[2])
	estimate := parseOptionalInt64(parts[3])
	if total > 0 {
		p.TotalBytes = total
	} else if estimate > 0 {
		p.TotalBytes = estimate
	}
	if len(parts) >= 7 {
		p.FragmentIndex = parseOptionalInt64(parts[5])
		p.FragmentCount = parseOptionalInt64(parts[6])
	}
	// HLS streams (e.g. Pornhub m3u8) often omit total_bytes and report
	// fragment_index / fragment_count instead. Estimate total bytes smoothly
	// so progress bars advance continuously.
	if p.TotalBytes <= 0 && p.FragmentCount > 0 && p.FragmentIndex > 0 && p.DownloadedBytes > 0 {
		if p.FragmentIndex >= p.FragmentCount {
			p.TotalBytes = p.DownloadedBytes
		} else {
			estimated := int64(math.Round(float64(p.DownloadedBytes) * float64(p.FragmentCount) / float64(p.FragmentIndex)))
			if estimated < p.DownloadedBytes {
				estimated = p.DownloadedBytes
			}
			p.TotalBytes = estimated
		}
	}
	return p, true
}

func parseFileLine(line string) (string, bool) {
	if !strings.HasPrefix(line, fileLinePrefix) {
		return "", false
	}
	path := strings.TrimSpace(strings.TrimPrefix(line, fileLinePrefix))
	if path == "" || path == "NA" {
		return "", false
	}
	return path, true
}

func parseOptionalInt64(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "NA") || strings.EqualFold(raw, "None") {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n < 0 {
			return 0
		}
		return n
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
		return int64(math.Round(f))
	}
	return 0
}

type speedSample struct {
	sampledAt      time.Time
	sampledBytes   int64
	lastUpdate     time.Time
	bytesPerSecond int64
}

type speedTracker struct {
	mu      sync.RWMutex
	entries map[string]*speedSample
}

func newSpeedTracker() *speedTracker {
	return &speedTracker{entries: make(map[string]*speedSample)}
}

func (t *speedTracker) start(jobID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries[jobID] = &speedSample{
		sampledAt:      now,
		lastUpdate:     now,
		bytesPerSecond: -1,
	}
}

func (t *speedTracker) update(jobID string, downloaded, reportedSpeed int64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.entries[jobID]
	if !ok {
		s = &speedSample{sampledAt: now, lastUpdate: now, bytesPerSecond: -1}
		t.entries[jobID] = s
	}
	if downloaded > s.sampledBytes || reportedSpeed > 0 {
		s.lastUpdate = now
	}
	if reportedSpeed > 0 {
		s.bytesPerSecond = reportedSpeed
		s.sampledAt = now
		s.sampledBytes = downloaded
		return
	}
	elapsed := now.Sub(s.sampledAt)
	if elapsed < time.Second {
		return
	}
	s.bytesPerSecond = int64(float64(max(downloaded-s.sampledBytes, 0)) / elapsed.Seconds())
	s.sampledAt = now
	s.sampledBytes = downloaded
}

func (t *speedTracker) finish(jobID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, jobID)
}

func (t *speedTracker) speed(jobID string, now time.Time) int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	s, ok := t.entries[jobID]
	if !ok || s.sampledAt.IsZero() {
		return -1
	}
	if now.Sub(s.lastUpdate) >= 4*time.Second {
		return 0
	}
	return s.bytesPerSecond
}
