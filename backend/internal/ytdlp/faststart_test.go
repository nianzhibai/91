package ytdlp

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

func buildMP4Box(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func TestMP4NeedsFaststartRemux(t *testing.T) {
	dir := t.TempDir()

	writeFile := func(name string, boxes ...[]byte) string {
		t.Helper()
		var data []byte
		for _, b := range boxes {
			data = append(data, b...)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	ftyp := buildMP4Box("ftyp", []byte("isom\x00\x00\x00\x01isomavc1"))
	moov := buildMP4Box("moov", make([]byte, 32))
	free := buildMP4Box("free", make([]byte, 8))
	moof := buildMP4Box("moof", make([]byte, 16))
	mdat := buildMP4Box("mdat", make([]byte, 64))

	cases := []struct {
		name string
		path string
		want bool
	}{
		{
			name: "standard faststart mp4",
			path: writeFile("faststart.mp4", ftyp, moov, free, mdat),
			want: false,
		},
		{
			name: "fragmented fmp4 with moof after moov",
			path: writeFile("fragmented.mp4", ftyp, moov, moof, mdat, moof, mdat),
			want: true,
		},
		{
			name: "moov at tail after mdat",
			path: writeFile("tail-moov.mp4", ftyp, free, mdat, moov),
			want: true,
		},
		{
			name: "non-mp4 extension skipped",
			path: writeFile("clip.mkv", ftyp, mdat, moov),
			want: false,
		},
		{
			name: "non-ftyp payload with mp4 extension skipped",
			path: writeFile("not-mp4.mp4", []byte("not-an-mp4-header-payload")),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mp4NeedsFaststartRemux(tc.path)
			if err != nil {
				t.Fatalf("mp4NeedsFaststartRemux(%s): %v", tc.path, err)
			}
			if got != tc.want {
				t.Fatalf("mp4NeedsFaststartRemux(%s) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestNormalizeMP4FaststartRemuxesFragmentedAndTailMoov(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	cases := []struct {
		name     string
		movflags string
	}{
		{name: "fragmented_fmp4", movflags: "+frag_keyframe+empty_moov"},
		{name: "moov_at_tail", movflags: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			mediaPath := filepath.Join(workDir, "media.mp4")

			args := []string{
				"-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=0.5",
				"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=0.5",
				"-c:v", "libx264", "-pix_fmt", "yuv420p",
				"-c:a", "aac", "-shortest",
			}
			if tc.movflags != "" {
				args = append(args, "-movflags", tc.movflags)
			}
			args = append(args, mediaPath)
			if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("generate test mp4 failed: %v\n%s", err, out)
			}

			needs, err := mp4NeedsFaststartRemux(mediaPath)
			if err != nil || !needs {
				t.Fatalf("expected %s fixture to need faststart remux: needs=%v err=%v", tc.name, needs, err)
			}
			origInfo, err := os.Stat(mediaPath)
			if err != nil {
				t.Fatal(err)
			}

			remuxCalled := false
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			newSize, err := normalizeMP4Faststart(
				ctx, ctx, "ffmpeg", mediaPath, workDir,
				origInfo.Size(), 100<<20, nil,
				func() { remuxCalled = true },
			)
			if err != nil {
				t.Fatalf("normalizeMP4Faststart failed: %v", err)
			}
			if !remuxCalled {
				t.Fatal("expected onRemuxStart callback to be invoked")
			}
			if newSize <= 0 {
				t.Fatalf("unexpected remuxed size: %d", newSize)
			}
			finalInfo, err := os.Stat(mediaPath)
			if err != nil || finalInfo.Size() != newSize {
				t.Fatalf("remuxed file size mismatch: stat=%v want=%d err=%v", finalInfo, newSize, err)
			}
			stillNeeds, err := mp4NeedsFaststartRemux(mediaPath)
			if err != nil || stillNeeds {
				t.Fatalf("expected remuxed mp4 to be clean faststart: stillNeeds=%v err=%v", stillNeeds, err)
			}

			// Re-running on the already-normalized file must be a fast no-op.
			remuxCalledAgain := false
			sameSize, err := normalizeMP4Faststart(
				ctx, ctx, "ffmpeg", mediaPath, workDir,
				newSize, 100<<20, nil,
				func() { remuxCalledAgain = true },
			)
			if err != nil || sameSize != newSize || remuxCalledAgain {
				t.Fatalf("expected no-op on faststart file: size=%d remuxCalled=%v err=%v", sameSize, remuxCalledAgain, err)
			}
		})
	}
}

func TestNormalizeMP4FaststartFallbackAndDiskLow(t *testing.T) {
	workDir := t.TempDir()
	mediaPath := filepath.Join(workDir, "media.mp4")
	ftyp := buildMP4Box("ftyp", []byte("isom\x00\x00\x00\x01isomavc1"))
	moov := buildMP4Box("moov", make([]byte, 16))
	moof := buildMP4Box("moof", make([]byte, 16))
	mdat := buildMP4Box("mdat", make([]byte, 32))
	raw := append(append(append(ftyp, moov...), moof...), mdat...)
	if err := os.WriteFile(mediaPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Disk-low aborts with wait-for-availability SourceError.
	ctx := context.Background()
	_, err := normalizeMP4Faststart(
		ctx, ctx, "ffmpeg", mediaPath, workDir,
		int64(len(raw)), 100<<20,
		func(int64) bool { return true },
		nil,
	)
	var se *mediaimport.SourceError
	if !errors.As(err, &se) || !se.WaitForAvailability {
		t.Fatalf("expected disk-low SourceError, got %v", err)
	}

	// Missing ffmpeg binary falls back gracefully to keeping original file.
	gotSize, err := normalizeMP4Faststart(
		ctx, ctx, filepath.Join(workDir, "missing-ffmpeg"), mediaPath, workDir,
		int64(len(raw)), 100<<20, nil, nil,
	)
	if err != nil || gotSize != int64(len(raw)) {
		t.Fatalf("expected graceful fallback when ffmpeg is missing: size=%d err=%v", gotSize, err)
	}
}
