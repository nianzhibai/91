package mediasig

import (
	"fmt"
	"math/bits"
	"sort"
	"time"
)

// Matching thresholds, calibrated on a real library with cmd/dedupe-dryrun.
const (
	// MaxFrameDistance is the largest hash distance of two frames showing the
	// same picture. Re-encodes and small watermarks stay well below it;
	// unrelated pictures differ in about half of the 64 bits.
	MaxFrameDistance = 10
	// SearchRadius bounds the source-time mismatch tolerated between two
	// frames: rounded durations, seek inaccuracy and slightly trimmed copies.
	SearchRadius = 1500 * time.Millisecond

	// MinComparableFrames is the least evidence a verdict is based on.
	MinComparableFrames = 6
	// A window counts once it has minWindowFrames comparable frames, and
	// matches when at least half of them match.
	minWindowFrames = 2
	// A strong match spans StrongMinWindows windows and most of the frames.
	StrongMinWindows    = 3
	StrongMinFrameRatio = 0.6
	// A probable match spans ProbableMinWindows windows.
	ProbableMinWindows = 2
	// StaticMaxMedianDistance is the stricter frame distance a strong match
	// needs when a signature is static. Different segments of a fixed-camera
	// recording match at about 8 bits; reposts of one video stay within 4.
	StaticMaxMedianDistance = 4

	// MinDuration is the shortest source that is sampled and compared. Below
	// it the teaser plan reads fewer than two windows, too little to tell
	// copies from clips of one recording. Sources shorter than nine seconds
	// get two windows and so reach a probable verdict at most.
	MinDuration = 6 * time.Second
)

// Verdict grades the evidence that two signatures show the same video.
type Verdict int

const (
	// VerdictNone means the signatures do not show the same video, or there
	// is too little evidence to tell.
	VerdictNone Verdict = iota
	// VerdictProbable needs a person to confirm.
	VerdictProbable
	// VerdictStrong is reliable enough to merge automatically.
	VerdictStrong
)

func (v Verdict) String() string {
	switch v {
	case VerdictStrong:
		return "strong"
	case VerdictProbable:
		return "probable"
	default:
		return "none"
	}
}

func (v Verdict) MarshalText() ([]byte, error) { return []byte(v.String()), nil }

func (v *Verdict) UnmarshalText(text []byte) error {
	for _, candidate := range []Verdict{VerdictNone, VerdictProbable, VerdictStrong} {
		if candidate.String() == string(text) {
			*v = candidate
			return nil
		}
	}
	return fmt.Errorf("mediasig: unknown verdict %q", text)
}

// Comparison is the evidence for a pair, taken from the direction with the
// weaker result so that Compare(a, b) equals Compare(b, a).
type Comparison struct {
	Verdict        Verdict `json:"verdict"`
	Windows        int     `json:"windows"`
	MatchedWindows int     `json:"matchedWindows"`
	Frames         int     `json:"frames"`
	MatchedFrames  int     `json:"matchedFrames"`
	MedianDistance int     `json:"medianDistance"`
	// Static reports that a signature's windows look alike, as in a fixed
	// camera recording. Different segments of such a recording match frame by
	// frame, so a strong verdict additionally needs the frames to be the same
	// picture: MedianDistance at most StaticMaxMedianDistance.
	Static bool `json:"static,omitempty"`
}

// FrameRatio is the share of comparable frames that matched.
func (c Comparison) FrameRatio() float64 {
	if c.Frames == 0 {
		return 0
	}
	return float64(c.MatchedFrames) / float64(c.Frames)
}

// PreparedSignature holds a Signature's informative frames in flat arrays
// sorted by timestamp, with its static-scene classification precomputed once.
type PreparedSignature struct {
	At         []time.Duration
	Hashes     []uint64
	Windows    []int32
	NumWindows int
	Duration   time.Duration
	Static     bool

	eligibleWindows   int
	contiguousWindows bool
	windowRanges      [8][2]uint16
	// Inline backing arrays for typical <=24-frame signatures keep At, Hashes,
	// and Windows in one contiguous allocation with zero pointer chasing.
	inlineAt     [24]time.Duration
	inlineHashes [24]uint64
	inlineWin    [24]int32
}

// Prepare builds a reusable PreparedSignature for repeated comparisons.
func Prepare(s *Signature) *PreparedSignature {
	if s == nil {
		return nil
	}
	n := 0
	for i := range s.Frames {
		if s.Frames[i].Informative {
			n++
		}
	}
	p := &PreparedSignature{Duration: s.Duration}
	if n == 0 {
		return p
	}

	var at []time.Duration
	var hashes []uint64
	var windows []int32
	if n <= len(p.inlineAt) {
		at = p.inlineAt[:n]
		hashes = p.inlineHashes[:n]
		windows = p.inlineWin[:n]
	} else {
		at = make([]time.Duration, n)
		hashes = make([]uint64, n)
		windows = make([]int32, n)
	}
	var origWinStack [24]int
	var origWindows []int
	if n <= len(origWinStack) {
		origWindows = origWinStack[:n]
	} else {
		origWindows = make([]int, n)
	}
	idx := 0
	sorted := true
	for i := range s.Frames {
		f := s.Frames[i]
		if !f.Informative {
			continue
		}
		if idx > 0 && f.At < at[idx-1] {
			sorted = false
		}
		at[idx] = f.At
		hashes[idx] = f.Hash
		origWindows[idx] = f.Window
		idx++
	}
	if !sorted {
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool {
			return at[order[i]] < at[order[j]]
		})
		sAt := make([]time.Duration, n)
		sHashes := make([]uint64, n)
		sOrigWin := make([]int, n)
		for i, k := range order {
			sAt[i] = at[k]
			sHashes[i] = hashes[k]
			sOrigWin[i] = origWindows[k]
		}
		copy(at, sAt)
		copy(hashes, sHashes)
		origWindows = sOrigWin
	}

	// Remap distinct window IDs to dense indices 0..NumWindows-1 in order of
	// first appearance (after sorting by At). Comparison and static detection
	// only depend on window identity, never the raw numeric ID.
	var fastIDs [8]int
	var fastCounts [8]int
	var extraIDs map[int]int
	var extraCounts []int
	numWindows := 0
	for i, rawWin := range origWindows {
		dense := -1
		if extraIDs == nil {
			for w := 0; w < numWindows; w++ {
				if fastIDs[w] == rawWin {
					dense = w
					break
				}
			}
			if dense < 0 {
				if numWindows < len(fastIDs) {
					dense = numWindows
					fastIDs[dense] = rawWin
					numWindows++
				} else {
					extraIDs = make(map[int]int, 16)
					extraCounts = make([]int, numWindows+1)
					for w := 0; w < numWindows; w++ {
						extraIDs[fastIDs[w]] = w
						extraCounts[w] = fastCounts[w]
					}
					dense = numWindows
					extraIDs[rawWin] = dense
					numWindows++
				}
			}
		} else {
			if existing, ok := extraIDs[rawWin]; ok {
				dense = existing
			} else {
				dense = numWindows
				extraIDs[rawWin] = dense
				extraCounts = append(extraCounts, 0)
				numWindows++
			}
		}
		if dense < len(fastCounts) && extraIDs == nil {
			fastCounts[dense]++
		} else {
			extraCounts[dense]++
		}
		windows[i] = int32(dense)
	}

	p.At = at
	p.Hashes = hashes
	p.Windows = windows
	p.NumWindows = numWindows

	if extraIDs == nil {
		for w := 0; w < numWindows; w++ {
			if fastCounts[w] >= minWindowFrames {
				p.eligibleWindows++
			}
		}
		if n <= 0xffff {
			contiguous := true
			var seenMask uint8
			prevWin := -1
			for i, w16 := range windows {
				w := int(w16)
				bit := uint8(1 << uint(w))
				if seenMask&bit == 0 {
					seenMask |= bit
					p.windowRanges[w][0] = uint16(i)
					p.windowRanges[w][1] = uint16(i + 1)
				} else if w == prevWin {
					p.windowRanges[w][1] = uint16(i + 1)
				} else {
					contiguous = false
					break
				}
				prevWin = w
			}
			p.contiguousWindows = contiguous
		}
	} else {
		for _, c := range extraCounts {
			if c >= minWindowFrames {
				p.eligibleWindows++
			}
		}
	}

	p.Static = isStaticPrepared(p)
	return p
}

// Compare decides whether a and b show the same video. Each informative frame
// is matched against the other signature's frames near the same relative
// position, so frames from shifted or partially failed windows reduce
// coverage instead of misaligning the rest.
func Compare(a, b *Signature) Comparison {
	if a == nil || b == nil {
		return Comparison{MedianDistance: 64}
	}
	aSorted := framesSortedByAt(a.Frames)
	bSorted := framesSortedByAt(b.Frames)
	out := compareDirected(a, b, aSorted, bSorted)
	if reverse := compareDirected(b, a, bSorted, aSorted); weaker(reverse, out) {
		out = reverse
	}
	if isStatic(a) || isStatic(b) {
		out.Static = true
		if out.Verdict == VerdictStrong && out.MedianDistance > StaticMaxMedianDistance {
			out.Verdict = VerdictProbable
		}
	}
	return out
}

// ComparePrepared compares two PreparedSignatures with exact equivalence to Compare.
func ComparePrepared(a, b *PreparedSignature) Comparison {
	if a == nil || b == nil {
		return Comparison{MedianDistance: 64}
	}
	out := comparePreparedDirected(a, b)
	if reverse := comparePreparedDirected(b, a); weaker(reverse, out) {
		out = reverse
	}
	if a.Static || b.Static {
		out.Static = true
		if out.Verdict == VerdictStrong && out.MedianDistance > StaticMaxMedianDistance {
			out.Verdict = VerdictProbable
		}
	}
	return out
}

// ComparePreparedAtLeast evaluates ComparePrepared(a, b) with early aborts
// when the pair cannot reach minVerdict. When the final verdict is at least
// minVerdict it returns (comparison, true) with the exact same Comparison as
// ComparePrepared; otherwise it returns (Comparison{}, false).
func ComparePreparedAtLeast(a, b *PreparedSignature, minVerdict Verdict) (Comparison, bool) {
	if minVerdict <= VerdictNone {
		return ComparePrepared(a, b), true
	}
	if a == nil || b == nil {
		return Comparison{}, false
	}
	if len(a.Hashes) < MinComparableFrames || len(b.Hashes) < MinComparableFrames {
		return Comparison{}, false
	}
	minWindows := ProbableMinWindows
	if minVerdict >= VerdictStrong {
		minWindows = StrongMinWindows
	}
	if a.eligibleWindows < minWindows || b.eligibleWindows < minWindows {
		return Comparison{}, false
	}
	if a.contiguousWindows && a.NumWindows <= 8 {
		if !couldMatchAtLeast(a, b, minWindows) {
			return Comparison{}, false
		}
	}
	out := comparePreparedDirected(a, b)
	if out.Verdict < minVerdict {
		return Comparison{}, false
	}
	if b.contiguousWindows && b.NumWindows <= 8 {
		if !couldMatchAtLeast(b, a, minWindows) {
			return Comparison{}, false
		}
	}
	reverse := comparePreparedDirected(b, a)
	if reverse.Verdict < minVerdict {
		return Comparison{}, false
	}
	if weaker(reverse, out) {
		out = reverse
	}
	if a.Static || b.Static {
		out.Static = true
		if out.Verdict == VerdictStrong && out.MedianDistance > StaticMaxMedianDistance {
			out.Verdict = VerdictProbable
		}
	}
	if out.Verdict < minVerdict {
		return Comparison{}, false
	}
	return out, true
}

func weaker(left, right Comparison) bool {
	if left.Verdict != right.Verdict {
		return left.Verdict < right.Verdict
	}
	return left.FrameRatio() < right.FrameRatio()
}

type windowTally struct{ comparable, matched int }

func framesSortedByAt(frames []Frame) bool {
	for i := 1; i < len(frames); i++ {
		if frames[i].At < frames[i-1].At {
			return false
		}
	}
	return true
}

func compareDirected(a, b *Signature, aSorted, bSorted bool) Comparison {
	useDirectAt := a.Duration == b.Duration || a.Duration <= 0 || b.Duration <= 0
	if useDirectAt && len(a.Frames) > 0 {
		if aSorted {
			if a.Frames[len(a.Frames)-1].At >= (1<<53) || a.Frames[0].At <= -(1<<53) {
				useDirectAt = false
			}
		} else {
			useDirectAt = false
		}
	}
	scale := 1.0
	if !useDirectAt && a.Duration > 0 && b.Duration > 0 {
		scale = float64(b.Duration) / float64(a.Duration)
	}
	var fastTallies [8]windowTally
	var usedMask uint8
	var extraTallies map[int]*windowTally
	var hist [65]uint32
	out := Comparison{}

	aFrames := a.Frames
	bFrames := b.Frames
	nb := len(bFrames)

	if aSorted && bSorted {
		bLo := 0
		for i := range aFrames {
			frame := aFrames[i]
			if !frame.Informative {
				continue
			}
			expected := frame.At
			if !useDirectAt {
				expected = time.Duration(float64(expected) * scale)
			}
			lo := expected - SearchRadius
			hi := expected + SearchRadius
			for bLo < nb && bFrames[bLo].At < lo {
				bLo++
			}
			best := 65
			fh := frame.Hash
			for k := bLo; k < nb && bFrames[k].At <= hi; k++ {
				if !bFrames[k].Informative {
					continue
				}
				if d := bits.OnesCount64(fh ^ bFrames[k].Hash); d < best {
					best = d
				}
			}
			if best == 65 {
				continue
			}
			w := frame.Window
			if uint(w) < 8 {
				usedMask |= 1 << uint(w)
				t := &fastTallies[w]
				t.comparable++
				if best <= MaxFrameDistance {
					t.matched++
					out.MatchedFrames++
				}
				out.Frames++
				hist[best]++
			} else {
				recordFrameMatch(w, best, &fastTallies, &usedMask, &extraTallies, &hist, &out)
			}
		}
	} else {
		for i := range aFrames {
			frame := aFrames[i]
			if !frame.Informative {
				continue
			}
			expected := time.Duration(float64(frame.At) * scale)
			best := 65
			fh := frame.Hash
			for k := range bFrames {
				other := bFrames[k]
				if !other.Informative || absDuration(other.At-expected) > SearchRadius {
					continue
				}
				if d := bits.OnesCount64(fh ^ other.Hash); d < best {
					best = d
				}
			}
			if best == 65 {
				continue
			}
			recordFrameMatch(frame.Window, best, &fastTallies, &usedMask, &extraTallies, &hist, &out)
		}
	}

	return finishComparison(&fastTallies, usedMask, extraTallies, &hist, out)
}

func comparePreparedDirected(a, b *PreparedSignature) Comparison {
	useDirectAt := a.Duration == b.Duration || a.Duration <= 0 || b.Duration <= 0
	if useDirectAt && len(a.At) > 0 && (a.At[len(a.At)-1] >= (1<<53) || a.At[0] <= -(1<<53)) {
		useDirectAt = false
	}
	scale := 1.0
	if !useDirectAt && a.Duration > 0 && b.Duration > 0 {
		scale = float64(b.Duration) / float64(a.Duration)
	}

	var fastTallies [8]windowTally
	var usedMask uint8
	var extraTallies map[int]*windowTally
	var hist [65]uint32
	out := Comparison{}

	aAt, aHashes, aWindows := a.At, a.Hashes, a.Windows
	bAt, bHashes := b.At, b.Hashes
	nb := len(bHashes)
	bLo := 0

	for i := range aHashes {
		expected := aAt[i]
		if !useDirectAt {
			expected = time.Duration(float64(expected) * scale)
		}
		lo := expected - SearchRadius
		hi := expected + SearchRadius
		for bLo < nb && bAt[bLo] < lo {
			bLo++
		}
		best := 65
		fh := aHashes[i]
		for k := bLo; k < nb && bAt[k] <= hi; k++ {
			if d := bits.OnesCount64(fh ^ bHashes[k]); d < best {
				best = d
			}
		}
		if best == 65 {
			continue
		}
		recordFrameMatch(int(aWindows[i]), best, &fastTallies, &usedMask, &extraTallies, &hist, &out)
	}

	return finishComparison(&fastTallies, usedMask, extraTallies, &hist, out)
}

// couldMatchAtLeast checks whether directed comparison a->b can reach at least
// minWindows matched windows, breaking out of each window as soon as its
// outcome is determined and aborting once remaining windows cannot suffice.
// Requires a.contiguousWindows && a.NumWindows <= 8.
func couldMatchAtLeast(a, b *PreparedSignature, minWindows int) bool {
	useDirectAt := a.Duration == b.Duration || a.Duration <= 0 || b.Duration <= 0
	if useDirectAt && len(a.At) > 0 && (a.At[len(a.At)-1] >= (1<<53) || a.At[0] <= -(1<<53)) {
		useDirectAt = false
	}
	scale := 1.0
	if !useDirectAt && a.Duration > 0 && b.Duration > 0 {
		scale = float64(b.Duration) / float64(a.Duration)
	}

	aAt, aHashes := a.At, a.Hashes
	bAt, bHashes := b.At, b.Hashes
	nb := len(bHashes)
	if nb == 0 || len(bAt) != nb {
		return false
	}
	bAt = bAt[:nb:nb]
	bHashes = bHashes[:nb:nb]
	bLo := 0

	matchedWindows := 0
	possibleWindows := a.eligibleWindows
	numWin := a.NumWindows

	for w := 0; w < numWin; w++ {
		r := a.windowRanges[w]
		start, end := int(r[0]), int(r[1])
		if end-start < minWindowFrames {
			continue
		}
		comp, matched := 0, 0
		winMatched := false
		for idx := start; idx < end; idx++ {
			expected := aAt[idx]
			if !useDirectAt {
				expected = time.Duration(float64(expected) * scale)
			}
			lo := expected - SearchRadius
			hi := expected + SearchRadius
			for bLo < nb && bAt[bLo] < lo {
				bLo++
			}
			if bLo < nb && bAt[bLo] <= hi {
				comp++
				fh := aHashes[idx]
				for k := bLo; k < nb && bAt[k] <= hi; k++ {
					if bits.OnesCount64(fh^bHashes[k]) <= MaxFrameDistance {
						matched++
						break
					}
				}
			}
			rem := end - 1 - idx
			if comp+rem < minWindowFrames || 2*matched-comp+rem < 0 {
				break
			}
			if comp >= minWindowFrames && 2*matched >= comp+rem {
				winMatched = true
				break
			}
		}
		if !winMatched && comp >= minWindowFrames && 2*matched >= comp {
			winMatched = true
		}
		if winMatched {
			matchedWindows++
			if matchedWindows >= minWindows {
				return true
			}
		} else {
			possibleWindows--
			if possibleWindows < minWindows {
				return false
			}
		}
	}
	return matchedWindows >= minWindows
}

func recordFrameMatch(
	window int,
	best int,
	fastTallies *[8]windowTally,
	usedMask *uint8,
	extraTallies *map[int]*windowTally,
	hist *[65]uint32,
	out *Comparison,
) {
	if uint(window) < 8 {
		*usedMask |= 1 << uint(window)
		t := &fastTallies[window]
		t.comparable++
		if best <= MaxFrameDistance {
			t.matched++
			out.MatchedFrames++
		}
	} else {
		if *extraTallies == nil {
			*extraTallies = make(map[int]*windowTally)
		}
		t := (*extraTallies)[window]
		if t == nil {
			t = &windowTally{}
			(*extraTallies)[window] = t
		}
		t.comparable++
		if best <= MaxFrameDistance {
			t.matched++
			out.MatchedFrames++
		}
	}
	out.Frames++
	hist[best]++
}

func finishComparison(
	fastTallies *[8]windowTally,
	usedMask uint8,
	extraTallies map[int]*windowTally,
	hist *[65]uint32,
	out Comparison,
) Comparison {
	for mask := usedMask; mask != 0; mask &= mask - 1 {
		w := bits.TrailingZeros8(mask)
		tally := fastTallies[w]
		if tally.comparable < minWindowFrames {
			continue
		}
		out.Windows++
		if 2*tally.matched >= tally.comparable {
			out.MatchedWindows++
		}
	}
	for _, tally := range extraTallies {
		if tally.comparable < minWindowFrames {
			continue
		}
		out.Windows++
		if 2*tally.matched >= tally.comparable {
			out.MatchedWindows++
		}
	}
	out.MedianDistance = medianFromHistogram(hist, out.Frames)
	switch {
	case out.Frames < MinComparableFrames:
		out.Verdict = VerdictNone
	case out.MatchedWindows >= StrongMinWindows && out.FrameRatio() >= StrongMinFrameRatio:
		out.Verdict = VerdictStrong
	case out.MatchedWindows >= ProbableMinWindows:
		out.Verdict = VerdictProbable
	}
	return out
}

func medianFromHistogram(hist *[65]uint32, total int) int {
	if total == 0 {
		return 64
	}
	target := uint32(total / 2)
	var cum uint32
	for d := 0; d <= 64; d++ {
		cum += hist[d]
		if cum > target {
			return d
		}
	}
	return 64
}

// isStatic reports whether most pairs of windows contain a matching frame.
func isStatic(s *Signature) bool {
	var windowIDs [8]int
	var winHashes [8][16]uint64
	var winLen [8]uint8
	numWin := 0
	lastSlot := -1
	lastID := 0

	for i := range s.Frames {
		frame := s.Frames[i]
		if !frame.Informative {
			continue
		}
		slot := -1
		if lastSlot >= 0 && frame.Window == lastID {
			slot = lastSlot
		} else {
			for w := 0; w < numWin; w++ {
				if windowIDs[w] == frame.Window {
					slot = w
					break
				}
			}
			if slot < 0 {
				if numWin == len(windowIDs) {
					return isStaticSlow(s)
				}
				slot = numWin
				windowIDs[slot] = frame.Window
				numWin++
			}
			lastSlot = slot
			lastID = frame.Window
		}
		l := winLen[slot]
		if int(l) == len(winHashes[slot]) {
			return isStaticSlow(s)
		}
		winHashes[slot][l] = frame.Hash
		winLen[slot] = l + 1
	}

	pairs := numWin * (numWin - 1) / 2
	if pairs == 0 {
		return false
	}
	alike := 0
	remaining := pairs
	for i := 0; i < numWin; i++ {
		left := winHashes[i][:winLen[i]]
		for j := i + 1; j < numWin; j++ {
			remaining--
			if windowsAlike(left, winHashes[j][:winLen[j]]) {
				alike++
				if 2*alike > pairs {
					return true
				}
			} else if 2*(alike+remaining) <= pairs {
				return false
			}
		}
	}
	return 2*alike > pairs
}

func isStaticSlow(s *Signature) bool {
	byWindow := make(map[int][]uint64)
	for _, frame := range s.Frames {
		if frame.Informative {
			byWindow[frame.Window] = append(byWindow[frame.Window], frame.Hash)
		}
	}
	windows := make([][]uint64, 0, len(byWindow))
	for _, hashes := range byWindow {
		windows = append(windows, hashes)
	}
	pairs := len(windows) * (len(windows) - 1) / 2
	if pairs == 0 {
		return false
	}
	alike := 0
	remaining := pairs
	for i := range windows {
		for j := i + 1; j < len(windows); j++ {
			remaining--
			if windowsAlike(windows[i], windows[j]) {
				alike++
				if 2*alike > pairs {
					return true
				}
			} else if 2*(alike+remaining) <= pairs {
				return false
			}
		}
	}
	return 2*alike > pairs
}

func isStaticPrepared(p *PreparedSignature) bool {
	numWin := p.NumWindows
	pairs := numWin * (numWin - 1) / 2
	if pairs == 0 {
		return false
	}
	if p.contiguousWindows && numWin <= 8 {
		alike := 0
		remaining := pairs
		for i := 0; i < numWin; i++ {
			ri := p.windowRanges[i]
			left := p.Hashes[ri[0]:ri[1]]
			for j := i + 1; j < numWin; j++ {
				rj := p.windowRanges[j]
				remaining--
				if windowsAlike(left, p.Hashes[rj[0]:rj[1]]) {
					alike++
					if 2*alike > pairs {
						return true
					}
				} else if 2*(alike+remaining) <= pairs {
					return false
				}
			}
		}
		return 2*alike > pairs
	}
	windows := make([][]uint64, numWin)
	for i, w := range p.Windows {
		windows[w] = append(windows[w], p.Hashes[i])
	}
	alike := 0
	remaining := pairs
	for i := 0; i < numWin; i++ {
		for j := i + 1; j < numWin; j++ {
			remaining--
			if windowsAlike(windows[i], windows[j]) {
				alike++
				if 2*alike > pairs {
					return true
				}
			} else if 2*(alike+remaining) <= pairs {
				return false
			}
		}
	}
	return 2*alike > pairs
}

func windowsAlike(left, right []uint64) bool {
	for _, l := range left {
		for _, r := range right {
			if bits.OnesCount64(l^r) <= MaxFrameDistance {
				return true
			}
		}
	}
	return false
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
