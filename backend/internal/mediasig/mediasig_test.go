package mediasig

import (
	"encoding/json"
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"
)

var testFractions = []float64{0.15, 0.38, 0.62, 0.85}

func syntheticVideo(seed int64) func(at time.Duration) uint64 {
	return func(at time.Duration) uint64 {
		return rand.New(rand.NewSource(seed*1_000_003 + int64(at/time.Second))).Uint64()
	}
}

func flipBits(hash uint64, count int, seed int64) uint64 {
	rng := rand.New(rand.NewSource(seed))
	for _, bit := range rng.Perm(64)[:count] {
		hash ^= 1 << uint(bit)
	}
	return hash
}

func sample(video func(time.Duration) uint64, duration, shift time.Duration, noise int) *Signature {
	sig := &Signature{Duration: duration}
	for window, fraction := range testFractions {
		start := time.Duration(fraction*float64(duration)) + shift
		for i := range 6 {
			at := start + time.Duration(i)*SampleInterval
			sig.Frames = append(sig.Frames, Frame{At: at, Window: window, Hash: flipBits(video(at), noise, int64(at)), Informative: true})
		}
	}
	return sig
}

func picture(seed int64) func(u, v float64) float64 {
	rng := rand.New(rand.NewSource(seed))
	type wave struct{ fu, fv, phase, amplitude float64 }
	waves := make([]wave, 96)
	for i := range waves {
		fu, fv := rng.Float64()*8, rng.Float64()*8
		waves[i] = wave{fu: fu, fv: fv, phase: rng.Float64() * 2 * math.Pi, amplitude: 24 / (1 + math.Hypot(fu, fv))}
	}
	return func(u, v float64) float64 {
		vsum := 128.0
		for _, w := range waves {
			vsum += w.amplitude * math.Sin(2*math.Pi*(w.fu*u+w.fv*v)+w.phase)
		}
		return vsum
	}
}

func render(img func(u, v float64) float64, top, bottom int) []byte {
	frame := make([]byte, frameBytes)
	for y := top; y < bottom; y++ {
		for x := range GridSize {
			u := (float64(x) + 0.5) / GridSize
			v := (float64(y-top) + 0.5) / float64(bottom-top)
			frame[y*GridSize+x] = byte(math.Max(0, math.Min(255, img(u, v))))
		}
	}
	return frame
}

func addNoise(frame []byte, amplitude int, seed int64) []byte {
	rng := rand.New(rand.NewSource(seed))
	out := make([]byte, len(frame))
	for i, v := range frame {
		out[i] = byte(max(0, min(255, int(v)+rng.Intn(2*amplitude+1)-amplitude)))
	}
	return out
}

func TestHashFrame(t *testing.T) {
	mustHash := func(frame []byte) uint64 {
		t.Helper()
		h, ok := HashFrame(frame)
		if !ok {
			t.Fatal("frame is not informative")
		}
		return h
	}
	original := mustHash(render(picture(1), 0, GridSize))
	if d := Distance(original, mustHash(addNoise(render(picture(1), 0, GridSize), 12, 1))); d > MaxFrameDistance/2 {
		t.Fatalf("noisy copy distance = %d", d)
	}
	if d := Distance(original, mustHash(render(picture(1), 16, GridSize-16))); d > MaxFrameDistance/2 {
		t.Fatalf("letterboxed copy distance = %d", d)
	}
	for _, seed := range []int64{2, 3, 4, 5} {
		if d := Distance(original, mustHash(render(picture(seed), 0, GridSize))); d <= 2*MaxFrameDistance {
			t.Fatalf("seed %d distance = %d, want clearly different", seed, d)
		}
	}
	for name, frame := range map[string][]byte{
		"black": make([]byte, frameBytes),
		"gray":  render(func(u, v float64) float64 { return 140 }, 0, GridSize),
		"fade":  addNoise(make([]byte, frameBytes), 3, 2),
		"short": make([]byte, 10),
	} {
		if _, ok := HashFrame(frame); ok {
			t.Fatalf("%s frame is informative", name)
		}
	}
}

func TestSignatureBinaryAndVerdictCodec(t *testing.T) {
	sig := sample(syntheticVideo(9), 754*time.Second+300*time.Millisecond, 0, 0)
	sig.Frames[3].Informative = false
	data, err := sig.MarshalBinary()
	if err != nil || len(data) > 14*len(sig.Frames)+8 {
		t.Fatalf("MarshalBinary len=%d err=%v", len(data), err)
	}
	var decoded Signature
	if err := decoded.UnmarshalBinary(data); err != nil || !reflect.DeepEqual(&decoded, sig) {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	for name, bad := range map[string][]byte{
		"empty":     nil,
		"version":   append([]byte{SignatureFormat + 1}, data[1:]...),
		"truncated": data[:len(data)-3],
		"trailing":  append(append([]byte(nil), data...), 0),
	} {
		var s Signature
		if err := s.UnmarshalBinary(bad); err == nil {
			t.Fatalf("%s data decoded without error", name)
		}
	}
	var v Verdict
	if err := json.Unmarshal([]byte(`"certain"`), &v); err == nil {
		t.Fatal("unknown verdict decoded")
	}
}

func TestCompareDynamicVideos(t *testing.T) {
	video := syntheticVideo(1)
	original := sample(video, 600*time.Second, 0, 0)
	reencode := sample(video, 601*time.Second, 700*time.Millisecond, 6)
	if got := Compare(original, reencode); got.Verdict != VerdictStrong || Compare(reencode, original) != got {
		t.Fatalf("shifted reencode = %+v", got)
	}
	if got := Compare(original, sample(syntheticVideo(2), 600*time.Second, 0, 0)); got.Verdict != VerdictNone || got.MatchedFrames != 0 {
		t.Fatalf("different videos = %+v", got)
	}

	base := sample(syntheticVideo(3), 900*time.Second, 0, 0)
	displaced := sample(syntheticVideo(3), 900*time.Second, 0, 4)
	for i := range displaced.Frames {
		if displaced.Frames[i].Window == 1 {
			displaced.Frames[i].Hash = syntheticVideo(99)(displaced.Frames[i].At)
		}
	}
	if got := Compare(base, displaced); got.Verdict != VerdictStrong || got.MatchedWindows != 3 {
		t.Fatalf("one displaced window = %+v", got)
	}

	twoMatch := sample(syntheticVideo(4), 900*time.Second, 0, 0)
	twoCopy := sample(syntheticVideo(4), 900*time.Second, 0, 0)
	for i := range twoCopy.Frames {
		if twoCopy.Frames[i].Window >= 2 {
			twoCopy.Frames[i].Hash = syntheticVideo(98)(twoCopy.Frames[i].At)
		}
	}
	if got := Compare(twoMatch, twoCopy); got.Verdict != VerdictProbable {
		t.Fatalf("two matching windows = %+v", got)
	}

	slow := func(at time.Duration) uint64 { return syntheticVideo(5)(at / time.Minute * time.Minute) }
	slowOrig, slowCopy := sample(slow, 600*time.Second, 0, 0), sample(slow, 600*time.Second, 0, 0)
	for i := range slowCopy.Frames {
		slowCopy.Frames[i].Informative = i%6 == 0
	}
	if got := Compare(slowOrig, slowCopy); got.Verdict != VerdictNone || got.Frames >= MinComparableFrames {
		t.Fatalf("uninformative copy = %+v", got)
	}
}

func TestCompareStaticScenes(t *testing.T) {
	fixedCamera := func(at time.Duration) uint64 {
		return flipBits(0x5a5a_1234_9876_f0f0, 4, int64(at/time.Second))
	}
	first := sample(fixedCamera, 600*time.Second, 0, 0)
	later := sample(func(at time.Duration) uint64 { return fixedCamera(at + 37*time.Second) }, 600*time.Second, 0, 0)
	if got := Compare(first, later); !got.Static || got.Verdict != VerdictProbable || got.MedianDistance <= StaticMaxMedianDistance {
		t.Fatalf("static segments = %+v, want static probable", got)
	}
	repost := sample(fixedCamera, 601*time.Second, 0, 2)
	if got := Compare(first, repost); !got.Static || got.Verdict != VerdictStrong {
		t.Fatalf("static repost = %+v, want static strong", got)
	}
}
