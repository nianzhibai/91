package mediasig

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtractMatchesLetterboxedReencodeAndRejectsOtherVideo(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	runFFmpeg := func(args ...string) {
		t.Helper()
		full := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, args...)
		if out, err := exec.Command(ffmpeg, full...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %s: %v\n%s", strings.Join(full, " "), err, out)
		}
	}
	const dur = 60 * time.Second
	makeFractal := func(path string, startX float64) {
		src := fmt.Sprintf("mandelbrot=size=320x240:rate=10:maxiter=200:start_x=%g:end_pts=60", startX)
		runFFmpeg("-f", "lavfi", "-i", src, "-t", "60", "-c:v", "libx264", "-preset", "ultrafast", "-crf", "20", path)
	}

	dir := t.TempDir()
	source, copyPath, other := filepath.Join(dir, "source.mp4"), filepath.Join(dir, "copy.mp4"), filepath.Join(dir, "other.mp4")
	makeFractal(source, -0.743643887037151)
	runFFmpeg("-i", source, "-vf", "scale=320:180,pad=320:240:0:30:black,drawbox=x=8:y=38:w=48:h=10:color=white@0.5:t=fill",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "36", copyPath)
	makeFractal(other, -1.25)

	windows := make([]Window, len(testFractions))
	for i, f := range testFractions {
		windows[i] = Window{Start: time.Duration(f * float64(dur)), Duration: 3 * time.Second}
	}
	extract := func(path string) *Signature {
		t.Helper()
		clips := make([]Clip, len(windows))
		for i, w := range windows {
			clips[i] = Clip{Path: path, Offset: w.Start, Window: w}
		}
		sig, err := Extract(context.Background(), ffmpeg, dur, clips)
		if err != nil {
			t.Fatalf("Extract %s: %v", filepath.Base(path), err)
		}
		return sig
	}

	srcSig := extract(source)
	if len(srcSig.Frames) != 24 {
		t.Fatalf("frames = %d, want 24", len(srcSig.Frames))
	}
	for i, frame := range srcSig.Frames {
		if want := windows[frame.Window].Start + time.Duration(i%6)*SampleInterval; frame.At != want {
			t.Fatalf("frame %d at %v, want %v", i, frame.At, want)
		}
	}
	if got := Compare(srcSig, extract(copyPath)); got.Verdict != VerdictStrong {
		t.Fatalf("re-encoded copy = %+v, want strong", got)
	}
	if got := Compare(srcSig, extract(other)); got.Verdict != VerdictNone {
		t.Fatalf("other video = %+v, want none", got)
	}
}
