package dedupe

import (
	"context"
	"fmt"
	"math/bits"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nianzhibai/91/backend/internal/mediasig"
)

type Options struct {
	Channels Channels
	// Distinct reports pairs a person judged not to be duplicates. The
	// signature channel neither merges nor reviews them.
	Distinct func(leftID, rightID string) bool
}

type plannerState struct {
	candidates        map[string]Candidate
	alive             map[string]bool
	redirects         map[string]string
	distinct          func(leftID, rightID string) bool
	hasCustomDistinct bool
	reviews           []Match
	plan              Plan
}

// Build runs the selected channels in production order. A channel only sees
// survivors from earlier channels, but no database or filesystem mutation is
// performed until the returned plan is applied by a caller.
func Build(ctx context.Context, candidates []Candidate, options Options) (Plan, error) {
	if options.Channels == 0 {
		options.Channels = AllChannels
	}
	hasCustomDistinct := options.Distinct != nil
	if !hasCustomDistinct {
		options.Distinct = func(string, string) bool { return false }
	}
	state := plannerState{
		candidates:        make(map[string]Candidate, len(candidates)),
		alive:             make(map[string]bool, len(candidates)),
		redirects:         make(map[string]string),
		distinct:          options.Distinct,
		hasCustomDistinct: hasCustomDistinct,
		plan: Plan{
			Redirects: make(map[string]string),
			Stats:     Stats{Videos: len(candidates)},
		},
	}
	ordered := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		candidate.ID = strings.TrimSpace(candidate.ID)
		if candidate.ID == "" {
			continue
		}
		if _, exists := state.candidates[candidate.ID]; exists {
			return Plan{}, fmt.Errorf("dedupe: duplicate candidate ID %q", candidate.ID)
		}
		state.candidates[candidate.ID] = candidate
		state.alive[candidate.ID] = true
		ordered = append(ordered, candidate)
	}
	state.plan.Stats.Videos = len(ordered)

	if options.Channels.includes(ChannelExact) {
		if err := state.planExact(ctx, ordered); err != nil {
			return Plan{}, err
		}
	}
	if options.Channels.includes(ChannelSignature) {
		if err := state.planSignature(ctx, ordered); err != nil {
			return Plan{}, err
		}
	}
	if err := state.finalize(); err != nil {
		return Plan{}, err
	}
	if err := state.plan.Validate(); err != nil {
		return Plan{}, err
	}
	return state.plan, nil
}

// planExact connects candidates sharing any exact identity key. Each recorded
// edge names the key that matched, so evidence never claims a signal that a
// transitively connected pair does not share.
func (s *plannerState) planExact(ctx context.Context, candidates []Candidate) error {
	exact := make([]Candidate, 0, len(candidates))
	buckets := make(map[ExactKey][]int)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.alive[candidate.ID] {
			continue
		}
		keys := ExactKeys(candidate)
		if len(keys) == 0 {
			continue
		}
		index := len(exact)
		exact = append(exact, candidate)
		for _, key := range keys {
			buckets[key] = append(buckets[key], index)
		}
	}
	s.plan.Stats.Exact.Candidates = len(exact)
	keys := make([]ExactKey, 0, len(buckets))
	for key, members := range buckets {
		if len(members) > 1 {
			keys = append(keys, key)
		}
	}
	// content_hash sorts before sampled_sha256, so a pair sharing both keys
	// records the stronger provider hash.
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Reason != keys[j].Reason {
			return keys[i].Reason < keys[j].Reason
		}
		return keys[i].Value < keys[j].Value
	})
	sets := newDisjointSet(len(exact))
	linked := make(map[uint64]struct{})
	for _, key := range keys {
		members := buckets[key]
		first := members[0]
		for _, member := range members[1:] {
			pair := pairKey(first, member)
			if _, exists := linked[pair]; exists {
				continue
			}
			linked[pair] = struct{}{}
			sets.union(first, member)
			s.plan.Matches = append(s.plan.Matches, Match{
				Stage: StageExact, Reason: key.Reason, LeftID: exact[member].ID, RightID: exact[first].ID,
			})
		}
	}
	for _, group := range groupedCandidates(exact, sets) {
		canonical := selectCanonical(group, betterExactCanonical)
		if canonical.ID == "" {
			continue
		}
		s.plan.Stats.Exact.Groups++
		s.plan.Stats.Exact.Deleted += s.markGroup(StageExact, group, canonical)
	}
	return nil
}

const mihWindowThreshold = 1200

// mih16Masks enumerates all 16-bit XOR masks of Hamming weight <= 2
// (1 + 16 + 120 = 137). With 4 disjoint 16-bit chunks covering a 64-bit hash,
// any pair within Hamming distance <= MaxFrameDistance (10) must agree within
// <= 2 bits in at least one chunk (4 * 3 = 12 > 10), guaranteeing zero false
// negatives.
var mih16Masks = func() [137]uint16 {
	var masks [137]uint16
	idx := 0
	masks[idx] = 0
	idx++
	for b1 := uint(0); b1 < 16; b1++ {
		masks[idx] = 1 << b1
		idx++
	}
	for b1 := uint(0); b1 < 16; b1++ {
		for b2 := b1 + 1; b2 < 16; b2++ {
			masks[idx] = (1 << b1) | (1 << b2)
			idx++
		}
	}
	return masks
}()

type mihEntry struct {
	hash    uint64
	candIdx int32
}

type mihTable struct {
	offsets [65537]uint32
	entries []mihEntry
}

type mihIndex struct {
	tables [4]mihTable
}

func buildMIHIndex(prepared []*mediasig.PreparedSignature) *mihIndex {
	totalFrames := 0
	for _, p := range prepared {
		if p != nil && len(p.Hashes) >= mediasig.MinComparableFrames && p.NumWindows >= mediasig.ProbableMinWindows {
			totalFrames += len(p.Hashes)
		}
	}
	if totalFrames == 0 {
		return nil
	}
	idx := &mihIndex{}
	var wg sync.WaitGroup
	for t := 0; t < 4; t++ {
		wg.Add(1)
		go func(tableIdx int) {
			defer wg.Done()
			shift := uint(tableIdx * 16)
			tbl := &idx.tables[tableIdx]
			var counts [65536]uint32
			for _, p := range prepared {
				if p == nil || len(p.Hashes) < mediasig.MinComparableFrames || p.NumWindows < mediasig.ProbableMinWindows {
					continue
				}
				for _, h := range p.Hashes {
					counts[uint16(h>>shift)]++
				}
			}
			var sum uint32
			for b := 0; b < 65536; b++ {
				tbl.offsets[b] = sum
				sum += counts[b]
			}
			tbl.offsets[65536] = sum
			tbl.entries = make([]mihEntry, sum)
			// Reuse counts as write cursors; iterating c in ascending order
			// keeps every bucket sorted by candIdx ascending.
			copy(counts[:], tbl.offsets[:65536])
			for c, p := range prepared {
				if p == nil || len(p.Hashes) < mediasig.MinComparableFrames || p.NumWindows < mediasig.ProbableMinWindows {
					continue
				}
				ci := int32(c)
				for _, h := range p.Hashes {
					b := uint16(h >> shift)
					pos := counts[b]
					counts[b] = pos + 1
					tbl.entries[pos] = mihEntry{hash: h, candIdx: ci}
				}
			}
		}(t)
	}
	wg.Wait()
	return idx
}

func (idx *mihIndex) queryCandidate(
	i int,
	lo int,
	prepared []*mediasig.PreparedSignature,
	dismissed map[uint64]struct{},
	seenStamp []uint32,
	stamp uint32,
	candBuf []int32,
	hits []sigHit,
) ([]int32, []sigHit) {
	pi := prepared[i]
	if pi == nil || len(pi.Hashes) < mediasig.MinComparableFrames || pi.NumWindows < mediasig.ProbableMinWindows {
		return candBuf, hits
	}
	candBuf = candBuf[:0]
	lo32 := int32(lo)
	i32 := int32(i)
	// Reaching ProbableMinWindows (2) requires at least two distinct windows of
	// i to match, so at least one matching frame must lie outside lastWin.
	skipWin := int32(pi.NumWindows - 1)
	hashes := pi.Hashes
	windows := pi.Windows

	for fIdx, fh := range hashes {
		if windows[fIdx] == skipWin {
			continue
		}
		for t := 0; t < 4; t++ {
			tbl := &idx.tables[t]
			base := uint16(fh >> uint(t*16))
			entries := tbl.entries
			for _, mask := range mih16Masks {
				b := uint32(base ^ mask)
				start := tbl.offsets[b]
				end := tbl.offsets[b+1]
				if start == end {
					continue
				}
				if entries[end-1].candIdx < lo32 || entries[start].candIdx >= i32 {
					continue
				}
				// Find first entry with candIdx >= lo32.
				k := start
				if end-start > 16 {
					l, r := start, end
					for l < r {
						mid := l + (r-l)/2
						if entries[mid].candIdx < lo32 {
							l = mid + 1
						} else {
							r = mid
						}
					}
					k = l
				} else {
					for k < end && entries[k].candIdx < lo32 {
						k++
					}
				}
				for ; k < end; k++ {
					e := entries[k]
					if e.candIdx >= i32 {
						break
					}
					if seenStamp[e.candIdx] == stamp {
						continue
					}
					if bits.OnesCount64(fh^e.hash) <= mediasig.MaxFrameDistance {
						seenStamp[e.candIdx] = stamp
						candBuf = append(candBuf, e.candIdx)
					}
				}
			}
		}
	}

	if len(candBuf) > 1 {
		slices.Sort(candBuf)
	}
	for _, j32 := range candBuf {
		j := int(j32)
		if len(dismissed) > 0 {
			if _, skip := dismissed[pairKey(i, j)]; skip {
				continue
			}
		}
		if comp, ok := mediasig.ComparePreparedAtLeast(prepared[j], pi, mediasig.VerdictProbable); ok {
			hits = append(hits, sigHit{i: i, j: j, comp: comp})
		}
	}
	return candBuf, hits
}

type sigHit struct {
	i    int
	j    int
	comp mediasig.Comparison
}

// planSignature merges strong pairs only, and only into a canonical the member
// matched directly. Transitive closure would let a chain of similar videos
// merge two that never matched each other; such pairs and probable pairs are
// left for review instead.
func (s *plannerState) planSignature(ctx context.Context, candidates []Candidate) error {
	signed := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if s.alive[candidate.ID] && SignatureEligible(candidate) &&
			candidate.Signature.InformativeFrames() >= mediasig.MinComparableFrames {
			signed = append(signed, candidate)
		}
	}
	sort.Slice(signed, func(i, j int) bool {
		if signed[i].DurationSeconds != signed[j].DurationSeconds {
			return signed[i].DurationSeconds < signed[j].DurationSeconds
		}
		return earlier(signed[i], signed[j])
	})
	stats := &s.plan.Stats.Signature
	stats.Candidates = len(signed)
	if len(signed) <= 1 {
		return ctx.Err()
	}

	winStart := make([]int, len(signed))
	windowStart := 0
	maxWindow := 0
	totalPairs := 0
	for i := range signed {
		if err := ctx.Err(); err != nil {
			return err
		}
		for windowStart < i && signed[i].DurationSeconds-signed[windowStart].DurationSeconds > DurationToleranceSeconds {
			windowStart++
		}
		winStart[i] = windowStart
		w := i - windowStart
		if w > maxWindow {
			maxWindow = w
		}
		totalPairs += w
	}

	var dismissed map[uint64]struct{}
	if s.hasCustomDistinct {
		for i := range signed {
			if err := ctx.Err(); err != nil {
				return err
			}
			for j := winStart[i]; j < i; j++ {
				if s.distinct(signed[j].ID, signed[i].ID) {
					if dismissed == nil {
						dismissed = make(map[uint64]struct{})
					}
					dismissed[pairKey(i, j)] = struct{}{}
				} else {
					stats.Comparisons++
				}
			}
		}
	} else {
		stats.Comparisons += totalPairs
	}

	if stats.Comparisons == 0 {
		return nil
	}

	prepared := make([]*mediasig.PreparedSignature, len(signed))
	workers := runtime.GOMAXPROCS(0)
	if workers > len(signed) {
		workers = len(signed)
	}
	if workers > 1 && len(signed) >= 512 {
		var wg sync.WaitGroup
		chunk := (len(signed) + workers - 1) / workers
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= len(signed) {
				break
			}
			end := min(start+chunk, len(signed))
			wg.Add(1)
			go func(lo, hi int) {
				defer wg.Done()
				for k := lo; k < hi; k++ {
					prepared[k] = mediasig.Prepare(signed[k].Signature)
				}
			}(start, end)
		}
		wg.Wait()
	} else {
		for i := range signed {
			prepared[i] = mediasig.Prepare(signed[i].Signature)
		}
	}

	var mih *mihIndex
	if maxWindow >= mihWindowThreshold {
		mih = buildMIHIndex(prepared)
	}

	var allHits []sigHit
	if workers <= 1 || totalPairs < 256 {
		var seenStamp []uint32
		var stamp uint32
		var candBuf []int32
		if mih != nil {
			seenStamp = make([]uint32, len(signed))
		}
		for i := range signed {
			if err := ctx.Err(); err != nil {
				return err
			}
			lo := winStart[i]
			if mih != nil && i-lo >= mihWindowThreshold {
				stamp++
				if stamp == 0 {
					clear(seenStamp)
					stamp = 1
				}
				candBuf, allHits = mih.queryCandidate(i, lo, prepared, dismissed, seenStamp, stamp, candBuf, allHits)
				continue
			}
			pi := prepared[i]
			for j := lo; j < i; j++ {
				if len(dismissed) > 0 {
					if _, skip := dismissed[pairKey(i, j)]; skip {
						continue
					}
				}
				if comp, ok := mediasig.ComparePreparedAtLeast(prepared[j], pi, mediasig.VerdictProbable); ok {
					allHits = append(allHits, sigHit{i: i, j: j, comp: comp})
				}
			}
		}
	} else {
		workerHits := make([][]sigHit, workers)
		var nextIdx atomic.Int64
		chunkSize := int64(max(1, min(16, len(signed)/(workers*4))))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				var localHits []sigHit
				var seenStamp []uint32
				var stamp uint32
				var candBuf []int32
				if mih != nil {
					seenStamp = make([]uint32, len(signed))
				}
				n := int64(len(signed))
				for {
					if ctx.Err() != nil {
						return
					}
					start := nextIdx.Add(chunkSize) - chunkSize
					if start >= n {
						break
					}
					end := start + chunkSize
					if end > n {
						end = n
					}
					for i := int(start); i < int(end); i++ {
						lo := winStart[i]
						if lo >= i {
							continue
						}
						if mih != nil && i-lo >= mihWindowThreshold {
							stamp++
							if stamp == 0 {
								clear(seenStamp)
								stamp = 1
							}
							candBuf, localHits = mih.queryCandidate(i, lo, prepared, dismissed, seenStamp, stamp, candBuf, localHits)
							continue
						}
						pi := prepared[i]
						for j := lo; j < i; j++ {
							if len(dismissed) > 0 {
								if _, skip := dismissed[pairKey(i, j)]; skip {
									continue
								}
							}
							if comp, ok := mediasig.ComparePreparedAtLeast(prepared[j], pi, mediasig.VerdictProbable); ok {
								localHits = append(localHits, sigHit{i: i, j: j, comp: comp})
							}
						}
					}
				}
				workerHits[workerID] = localHits
			}(w)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return err
		}
		totalHits := 0
		for _, wh := range workerHits {
			totalHits += len(wh)
		}
		if totalHits > 0 {
			allHits = make([]sigHit, 0, totalHits)
			for _, wh := range workerHits {
				allHits = append(allHits, wh...)
			}
			slices.SortFunc(allHits, func(a, b sigHit) int {
				if a.i != b.i {
					if a.i < b.i {
						return -1
					}
					return 1
				}
				if a.j < b.j {
					return -1
				}
				if a.j > b.j {
					return 1
				}
				return 0
			})
		}
	}

	strong := make(map[uint64]Match, len(allHits))
	var strongKeys []uint64
	sets := newDisjointSet(len(signed))
	for _, hit := range allHits {
		comp := hit.comp
		match := Match{
			Stage: StageSignature, Reason: ReasonSignature,
			LeftID: signed[hit.j].ID, RightID: signed[hit.i].ID,
			Score: comp.FrameRatio(), Comparisons: comp.Frames, Signature: &comp,
		}
		switch comp.Verdict {
		case mediasig.VerdictStrong:
			key := pairKey(hit.i, hit.j)
			strong[key] = match
			strongKeys = append(strongKeys, key)
			sets.union(hit.i, hit.j)
		case mediasig.VerdictProbable:
			s.reviews = append(s.reviews, match)
		}
	}

	// survivor records the canonical each merged candidate joined. A strong
	// pair is settled when both sides end up with the same survivor.
	survivor := make(map[int]int)
	for _, remaining := range groupIndices(len(signed), sets) {
		for len(remaining) > 1 {
			canonical := remaining[0]
			for _, k := range remaining[1:] {
				if betterPerceptualCanonical(signed[k], signed[canonical]) {
					canonical = k
				}
			}
			star := []Candidate{signed[canonical]}
			rest := make([]int, 0, len(remaining))
			for _, k := range remaining {
				if k == canonical {
					continue
				}
				match, direct := strong[pairKey(k, canonical)]
				if !direct {
					rest = append(rest, k)
					continue
				}
				survivor[k] = canonical
				s.plan.Matches = append(s.plan.Matches, match)
				star = append(star, signed[k])
			}
			if len(star) > 1 {
				survivor[canonical] = canonical
				stats.Groups++
				stats.Deleted += s.markGroup(StageSignature, star, signed[canonical])
			}
			remaining = rest
		}
	}
	for _, key := range strongKeys {
		left, right := int(key>>32), int(uint32(key))
		leftSurvivor, leftMerged := survivor[left]
		rightSurvivor, rightMerged := survivor[right]
		if !leftMerged || !rightMerged || leftSurvivor != rightSurvivor {
			s.reviews = append(s.reviews, strong[key])
		}
	}
	return nil
}

func (s *plannerState) markGroup(stage Stage, group []Candidate, canonical Candidate) int {
	members := make([]string, 0, len(group))
	for _, candidate := range group {
		if candidate.ID != "" && s.alive[candidate.ID] {
			members = append(members, candidate.ID)
		}
	}
	if len(members) > 1 {
		s.plan.Groups = append(s.plan.Groups, Group{
			Stage: stage, CanonicalVideoID: canonical.ID, MemberIDs: members,
		})
	}
	deleted := 0
	for _, candidate := range group {
		if candidate.ID == canonical.ID || !s.alive[candidate.ID] {
			continue
		}
		s.alive[candidate.ID] = false
		s.redirects[candidate.ID] = canonical.ID
		s.plan.Actions = append(s.plan.Actions, DeleteAction{
			Stage: stage, VideoID: candidate.ID, CanonicalVideoID: canonical.ID,
			ExpectedRevision: candidate.Revision,
			Evidence:         NewEvidence(ReasonUnknown, "", canonical.ID, canonicalSelectionReason(stage, canonical, candidate)),
		})
		deleted++
	}
	return deleted
}

func (s *plannerState) finalize() error {
	resolved := make(map[string]string, len(s.redirects))
	path := make([]string, 0, 8)
	resolve := func(id string) (string, error) {
		if canon, ok := resolved[id]; ok {
			return canon, nil
		}
		next, redirected := s.redirects[id]
		if !redirected {
			if !s.alive[id] {
				return "", fmt.Errorf("dedupe: canonical %q is not a survivor", id)
			}
			return id, nil
		}
		path = path[:0]
		path = append(path, id)
		cur := next
		var seen map[string]struct{}
		for {
			if canon, ok := resolved[cur]; ok {
				for _, p := range path {
					resolved[p] = canon
				}
				return canon, nil
			}
			if seen != nil {
				if _, dup := seen[cur]; dup {
					return "", fmt.Errorf("dedupe: canonical redirect cycle at %q", cur)
				}
				seen[cur] = struct{}{}
			} else {
				for _, p := range path {
					if p == cur {
						return "", fmt.Errorf("dedupe: canonical redirect cycle at %q", cur)
					}
				}
				if len(path) >= 16 {
					seen = make(map[string]struct{}, len(path)+1)
					for _, p := range path {
						seen[p] = struct{}{}
					}
					seen[cur] = struct{}{}
				}
			}
			nextCur, redirected := s.redirects[cur]
			if !redirected {
				if !s.alive[cur] {
					return "", fmt.Errorf("dedupe: canonical %q is not a survivor", cur)
				}
				for _, p := range path {
					resolved[p] = cur
				}
				return cur, nil
			}
			path = append(path, cur)
			cur = nextCur
		}
	}
	for i := range s.plan.Actions {
		canonical, err := resolve(s.plan.Actions[i].CanonicalVideoID)
		if err != nil {
			return err
		}
		s.plan.Actions[i].CanonicalVideoID = canonical
		s.plan.Actions[i].CanonicalExpectedRevision = s.candidates[canonical].Revision
	}
	for i := range s.plan.Groups {
		canonical, err := resolve(s.plan.Groups[i].CanonicalVideoID)
		if err != nil {
			return err
		}
		s.plan.Groups[i].CanonicalVideoID = canonical
	}
	for duplicate := range s.redirects {
		canonical, err := resolve(duplicate)
		if err != nil {
			return err
		}
		s.plan.Redirects[duplicate] = canonical
	}
	if err := s.finalizeReviews(resolve); err != nil {
		return err
	}
	return s.attachEvidence()
}

// finalizeReviews points every review at the surviving videos and keeps the
// strongest evidence per pair. Pairs that collapse into one video, or that a
// person already judged distinct, are dropped.
func (s *plannerState) finalizeReviews(resolve func(string) (string, error)) error {
	index := make(map[[2]string]int)
	for _, match := range s.reviews {
		left, err := resolve(match.LeftID)
		if err != nil {
			return err
		}
		right, err := resolve(match.RightID)
		if err != nil {
			return err
		}
		if left == right || s.distinct(left, right) {
			continue
		}
		if left > right {
			left, right = right, left
		}
		key := [2]string{left, right}
		if i, exists := index[key]; exists {
			if reviewVerdict(match) > reviewVerdict(s.plan.Reviews[i].Match) {
				s.plan.Reviews[i].Match = match
			}
			continue
		}
		index[key] = len(s.plan.Reviews)
		s.plan.Reviews = append(s.plan.Reviews, Review{LeftID: left, RightID: right, Match: match})
	}
	return nil
}

func reviewVerdict(match Match) mediasig.Verdict {
	if match.Signature == nil {
		return mediasig.VerdictNone
	}
	return match.Signature.Verdict
}

func groupedCandidates(candidates []Candidate, sets *disjointSet) [][]Candidate {
	return groupedBy(candidates, sets)
}

func groupedBy[T any](items []T, sets *disjointSet) [][]T {
	indices := groupIndices(len(items), sets)
	groups := make([][]T, 0, len(indices))
	for _, members := range indices {
		group := make([]T, len(members))
		for i, member := range members {
			group[i] = items[member]
		}
		groups = append(groups, group)
	}
	return groups
}

// groupIndices returns the connected components with more than one member,
// ordered by root, each listing its members in index order.
func groupIndices(n int, sets *disjointSet) [][]int {
	byRoot := make(map[int][]int)
	for i := range n {
		root := sets.find(i)
		byRoot[root] = append(byRoot[root], i)
	}
	roots := make([]int, 0, len(byRoot))
	for root, members := range byRoot {
		if len(members) > 1 {
			roots = append(roots, root)
		}
	}
	sort.Ints(roots)
	groups := make([][]int, 0, len(roots))
	for _, root := range roots {
		groups = append(groups, byRoot[root])
	}
	return groups
}

func selectCanonical(group []Candidate, better func(Candidate, Candidate) bool) Candidate {
	var best Candidate
	for _, candidate := range group {
		if candidate.ID == "" {
			continue
		}
		if best.ID == "" || better(candidate, best) {
			best = candidate
		}
	}
	return best
}

func betterExactCanonical(left, right Candidate) bool {
	if left.AssetScore != right.AssetScore {
		return left.AssetScore > right.AssetScore
	}
	return earlier(left, right)
}

func betterPerceptualCanonical(left, right Candidate) bool {
	if left.Size != right.Size {
		return left.Size > right.Size
	}
	if left.AssetScore != right.AssetScore {
		return left.AssetScore > right.AssetScore
	}
	return earlier(left, right)
}

func earlier(left, right Candidate) bool {
	if !left.CreatedAt.Equal(right.CreatedAt) {
		return left.CreatedAt.Before(right.CreatedAt)
	}
	return left.ID < right.ID
}

func pairKey(left, right int) uint64 {
	if left > right {
		left, right = right, left
	}
	return uint64(uint32(left))<<32 | uint64(uint32(right))
}
