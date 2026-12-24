package recommend

import (
	"math/rand/v2"
	"slices"
	"time"
)

const (
	weightQuality   = 0.12
	weightFreshness = 0.05
	relatedJitter   = 0.06
)

// PickRelated ranks and assembles detail-page recommendations for req.Anchor.
//
// Design invariants:
//   - Ready thumbnails are strictly prioritized over pending thumbnails.
//   - Content relevance combines IDF-weighted tag similarity, author match,
//     sibling directory kinship, and AV series prefix match.
//   - Same-parent-directory videos (already shown in the detail page collection)
//     are deferred as a fallback behind cross-directory candidates.
//   - A reserved exploration quota prevents echo chambers while yielding any
//     unused slots back to related candidates when exploration is scarce.
//   - Soft diversity caps limit repeated authors and directories in one grid.
func PickRelated(req RelatedRequest, rng *rand.Rand) []ScoredCandidate {
	if req.Limit <= 0 || req.Anchor.ID == "" {
		return nil
	}
	stats := NormalizeTagStats(req.TagStats)
	anchorCtx := newAnchorContext(req.Anchor, stats)

	readyCandidates, pendingCandidates := splitByReadinessIdx(req.Candidates, req.Anchor.ID)
	readyExplore, pendingExplore := splitByReadinessIdx(req.Explore, req.Anchor.ID)

	picked := make([]ScoredCandidate, 0, req.Limit)
	used := make(map[string]struct{}, req.Limit+1)
	used[req.Anchor.ID] = struct{}{}

	picked = fillRelatedTier(
		picked,
		used,
		req,
		&anchorCtx,
		readyCandidates,
		readyExplore,
		rng,
	)
	if len(picked) < req.Limit {
		picked = fillRelatedTier(
			picked,
			used,
			req,
			&anchorCtx,
			pendingCandidates,
			pendingExplore,
			rng,
		)
	}

	return spreadAdjacent(picked)
}

type relatedScored struct {
	candIdx        int32
	score          float64
	relevance      float64
	tagScore       float64
	authorScore    float64
	dirScore       float64
	seriesScore    float64
	qualityScore   float64
	freshnessScore float64
	sameParent     bool
}

type exploreRef struct {
	candIdx    int32
	jitter     float64
	sameParent bool
}

func fillRelatedTier(
	picked []ScoredCandidate,
	used map[string]struct{},
	req RelatedRequest,
	anchorCtx *anchorContext,
	candIndices []int32,
	exploreIndices []int32,
	rng *rand.Rand,
) []ScoredCandidate {
	remaining := req.Limit - len(picked)
	if remaining <= 0 || (len(candIndices) == 0 && len(exploreIndices) == 0) {
		return picked
	}

	scoredPool := make([]relatedScored, 0, len(candIndices))
	crossRelated := make([]int32, 0, len(candIndices))
	var sameParent []int32
	var unmatched []int32

	checkUsed := len(used) > 1
	for _, ci := range candIndices {
		cand := req.Candidates[ci]
		if checkUsed {
			if _, exists := used[cand.ID]; exists {
				continue
			}
		}
		scored := scoreRelatedMeta(anchorCtx, ci, cand, req.Now, rng)
		slot := int32(len(scoredPool))
		scoredPool = append(scoredPool, scored)
		switch {
		case scored.sameParent:
			sameParent = append(sameParent, slot)
		case scored.relevance > 0:
			crossRelated = append(crossRelated, slot)
		default:
			unmatched = append(unmatched, slot)
		}
	}

	sortRelatedOrderDesc(crossRelated, scoredPool, req.Candidates)
	sortRelatedOrderDesc(sameParent, scoredPool, req.Candidates)
	sortRelatedOrderDesc(unmatched, scoredPool, req.Candidates)

	exploreCross := make([]exploreRef, 0, len(exploreIndices))
	var exploreSameParent []exploreRef
	for _, ei := range exploreIndices {
		cand := req.Explore[ei]
		if checkUsed {
			if _, exists := used[cand.ID]; exists {
				continue
			}
		}
		jitter := 0.0
		if rng != nil {
			jitter = rng.Float64() * relatedJitter
		}
		ref := exploreRef{
			candIdx:    ei,
			jitter:     jitter,
			sameParent: anchorCtx.sameParent(cand),
		}
		if ref.sameParent {
			exploreSameParent = append(exploreSameParent, ref)
		} else {
			exploreCross = append(exploreCross, ref)
		}
	}
	if rng != nil {
		shuffleExploreRefs(exploreCross, rng)
		shuffleExploreRefs(exploreSameParent, rng)
	}

	maxPerAuthor := max(2, req.Limit/3)
	maxPerDir := max(2, req.Limit/3)
	authorCounts := make(map[string]int, req.Limit)
	dirCounts := make(map[dirKey]int, req.Limit)
	for _, item := range picked {
		recordDiversity(item.Candidate, authorCounts, dirCounts)
	}

	// Reserve exploration slots only when exploration contains distinct
	// cross-directory candidates outside the related pool.
	exploreQuota := 0
	if remaining >= 4 && hasDistinctExploreRef(exploreCross, req.Explore, crossRelated, scoredPool, req.Candidates, used) {
		exploreQuota = max(1, remaining/3)
	}
	relatedTarget := len(picked) + (remaining - exploreQuota)

	// 1) Cross-directory related candidates with diversity caps.
	picked = appendRelatedWithDiversity(picked, crossRelated, scoredPool, req.Candidates, relatedTarget, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)

	// 2) Cross-directory explore pool fills the reserved exploration slots
	// (and any shortfall from step 1). Prefer items with lower dislike penalty.
	picked = appendExploreWithDiversity(picked, exploreCross, req.Explore, anchorCtx, req.Now, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir, true)

	// 3) If still short, allow remaining cross-directory related candidates
	// (capped first, then unconstrained).
	picked = appendRelatedWithDiversity(picked, crossRelated, scoredPool, req.Candidates, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)
	picked = appendRelatedUnconstrained(picked, crossRelated, scoredPool, req.Candidates, req.Limit, used, authorCounts, dirCounts)

	// 4) Unmatched candidates and any remaining cross-directory explore entries
	// before falling back to same-parent directory videos.
	picked = appendRelatedWithDiversity(picked, unmatched, scoredPool, req.Candidates, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)
	picked = appendExploreUnconstrained(picked, exploreCross, req.Explore, anchorCtx, req.Now, req.Limit, used, authorCounts, dirCounts)
	picked = appendRelatedUnconstrained(picked, unmatched, scoredPool, req.Candidates, req.Limit, used, authorCounts, dirCounts)

	// 5) Same-parent directory videos only as a last resort within this readiness tier.
	picked = appendRelatedUnconstrained(picked, sameParent, scoredPool, req.Candidates, req.Limit, used, authorCounts, dirCounts)
	picked = appendExploreUnconstrained(picked, exploreSameParent, req.Explore, anchorCtx, req.Now, req.Limit, used, authorCounts, dirCounts)

	return picked
}

func scoreRelatedMeta(
	anchorCtx *anchorContext,
	candIdx int32,
	cand Candidate,
	now time.Time,
	rng *rand.Rand,
) relatedScored {
	relevance, tagScore, authorScore, dirScore, seriesScore := anchorCtx.contentRelevance(cand)
	sameParent := anchorCtx.sameParent(cand)

	quality := QualityScore(cand.Likes, cand.Dislikes)
	freshness := FreshnessScore(cand.PublishedAt, now)
	jitter := 0.0
	if rng != nil {
		jitter = rng.Float64() * relatedJitter
	}

	score := relevance + weightQuality*(quality-0.5) + weightFreshness*freshness + jitter
	return relatedScored{
		candIdx:        candIdx,
		score:          score,
		relevance:      relevance,
		tagScore:       tagScore,
		authorScore:    authorScore,
		dirScore:       dirScore,
		seriesScore:    seriesScore,
		qualityScore:   quality,
		freshnessScore: freshness,
		sameParent:     sameParent,
	}
}

func materializeRelated(m relatedScored, cands []Candidate) ScoredCandidate {
	return ScoredCandidate{
		Candidate:      cands[m.candIdx],
		Score:          m.score,
		Relevance:      m.relevance,
		TagScore:       m.tagScore,
		AuthorScore:    m.authorScore,
		DirScore:       m.dirScore,
		SeriesScore:    m.seriesScore,
		QualityScore:   m.qualityScore,
		FreshnessScore: m.freshnessScore,
		SameParent:     m.sameParent,
	}
}

func materializeExplore(anchorCtx *anchorContext, ref exploreRef, explore []Candidate, now time.Time) ScoredCandidate {
	cand := explore[ref.candIdx]
	relevance, tagScore, authorScore, dirScore, seriesScore := anchorCtx.contentRelevance(cand)
	quality := QualityScore(cand.Likes, cand.Dislikes)
	freshness := FreshnessScore(cand.PublishedAt, now)
	score := relevance + weightQuality*(quality-0.5) + weightFreshness*freshness + ref.jitter
	return ScoredCandidate{
		Candidate:      cand,
		Score:          score,
		Relevance:      relevance,
		TagScore:       tagScore,
		AuthorScore:    authorScore,
		DirScore:       dirScore,
		SeriesScore:    seriesScore,
		QualityScore:   quality,
		FreshnessScore: freshness,
		SameParent:     ref.sameParent,
		IsExplore:      true,
	}
}

func splitByReadinessIdx(items []Candidate, anchorID string) (ready, pending []int32) {
	if len(items) == 0 {
		return nil, nil
	}
	readyCap, pendingCap := 0, 0
	for i := range items {
		if items[i].ID == "" || items[i].ID == anchorID {
			continue
		}
		if items[i].ThumbnailReady {
			readyCap++
		} else {
			pendingCap++
		}
	}
	if readyCap > 0 {
		ready = make([]int32, 0, readyCap)
	}
	if pendingCap > 0 {
		pending = make([]int32, 0, pendingCap)
	}
	seen := make(map[string]struct{}, readyCap+pendingCap+1)
	seen[anchorID] = struct{}{}
	for i := range items {
		id := items[i].ID
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if items[i].ThumbnailReady {
			ready = append(ready, int32(i))
		} else {
			pending = append(pending, int32(i))
		}
	}
	return ready, pending
}

func sortRelatedOrderDesc(order []int32, pool []relatedScored, cands []Candidate) {
	if len(order) <= 1 {
		return
	}
	slices.SortStableFunc(order, func(ai, bi int32) int {
		a, b := &pool[ai], &pool[bi]
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		ca, cb := &cands[a.candIdx], &cands[b.candIdx]
		if !ca.PublishedAt.Equal(cb.PublishedAt) {
			if ca.PublishedAt.After(cb.PublishedAt) {
				return -1
			}
			return 1
		}
		if ca.ID < cb.ID {
			return -1
		}
		if ca.ID > cb.ID {
			return 1
		}
		return 0
	})
}

func shuffleExploreRefs(items []exploreRef, rng *rand.Rand) {
	if len(items) <= 1 || rng == nil {
		return
	}
	rng.Shuffle(len(items), func(i, j int) {
		items[i], items[j] = items[j], items[i]
	})
}

func hasDistinctExploreRef(
	explore []exploreRef,
	exploreCands []Candidate,
	crossRelated []int32,
	pool []relatedScored,
	cands []Candidate,
	used map[string]struct{},
) bool {
	if len(explore) == 0 {
		return false
	}
	if len(crossRelated) == 0 {
		for i := range explore {
			if _, alreadyUsed := used[exploreCands[explore[i].candIdx].ID]; !alreadyUsed {
				return true
			}
		}
		return false
	}
	relatedIDs := make(map[string]struct{}, len(crossRelated))
	for _, slot := range crossRelated {
		relatedIDs[cands[pool[slot].candIdx].ID] = struct{}{}
	}
	for i := range explore {
		id := exploreCands[explore[i].candIdx].ID
		if _, alreadyUsed := used[id]; alreadyUsed {
			continue
		}
		if _, inRelated := relatedIDs[id]; !inRelated {
			return true
		}
	}
	return false
}

func appendRelatedWithDiversity(
	picked []ScoredCandidate,
	order []int32,
	pool []relatedScored,
	cands []Candidate,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
	maxPerAuthor int,
	maxPerDir int,
) []ScoredCandidate {
	for _, slot := range order {
		if len(picked) >= target {
			break
		}
		m := pool[slot]
		cand := &cands[m.candIdx]
		if _, exists := used[cand.ID]; exists {
			continue
		}
		authorKey := normalizeKey(cand.Author)
		if authorKey != "" && authorCounts[authorKey] >= maxPerAuthor {
			continue
		}
		dk := makeDirKey(*cand)
		if dk.valid() && dirCounts[dk] >= maxPerDir {
			continue
		}
		used[cand.ID] = struct{}{}
		if authorKey != "" {
			authorCounts[authorKey]++
		}
		if dk.valid() {
			dirCounts[dk]++
		}
		picked = append(picked, materializeRelated(m, cands))
	}
	return picked
}

func appendRelatedUnconstrained(
	picked []ScoredCandidate,
	order []int32,
	pool []relatedScored,
	cands []Candidate,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
) []ScoredCandidate {
	for _, slot := range order {
		if len(picked) >= target {
			break
		}
		m := pool[slot]
		cand := &cands[m.candIdx]
		if _, exists := used[cand.ID]; exists {
			continue
		}
		used[cand.ID] = struct{}{}
		recordDiversity(*cand, authorCounts, dirCounts)
		picked = append(picked, materializeRelated(m, cands))
	}
	return picked
}

func appendExploreWithDiversity(
	picked []ScoredCandidate,
	refs []exploreRef,
	explore []Candidate,
	anchorCtx *anchorContext,
	now time.Time,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
	maxPerAuthor int,
	maxPerDir int,
	onlyAcceptable bool,
) []ScoredCandidate {
	for _, ref := range refs {
		if len(picked) >= target {
			break
		}
		cand := &explore[ref.candIdx]
		if onlyAcceptable && cand.Dislikes > 0 && QualityScore(cand.Likes, cand.Dislikes) < 0.35 {
			continue
		}
		if _, exists := used[cand.ID]; exists {
			continue
		}
		authorKey := normalizeKey(cand.Author)
		if authorKey != "" && authorCounts[authorKey] >= maxPerAuthor {
			continue
		}
		dk := makeDirKey(*cand)
		if dk.valid() && dirCounts[dk] >= maxPerDir {
			continue
		}
		used[cand.ID] = struct{}{}
		if authorKey != "" {
			authorCounts[authorKey]++
		}
		if dk.valid() {
			dirCounts[dk]++
		}
		picked = append(picked, materializeExplore(anchorCtx, ref, explore, now))
	}
	return picked
}

func appendExploreUnconstrained(
	picked []ScoredCandidate,
	refs []exploreRef,
	explore []Candidate,
	anchorCtx *anchorContext,
	now time.Time,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
) []ScoredCandidate {
	for _, ref := range refs {
		if len(picked) >= target {
			break
		}
		cand := &explore[ref.candIdx]
		if _, exists := used[cand.ID]; exists {
			continue
		}
		used[cand.ID] = struct{}{}
		recordDiversity(*cand, authorCounts, dirCounts)
		picked = append(picked, materializeExplore(anchorCtx, ref, explore, now))
	}
	return picked
}

func sortScoredDesc(items []ScoredCandidate) {
	if len(items) <= 1 {
		return
	}
	slices.SortStableFunc(items, func(a, b ScoredCandidate) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		if !a.Candidate.PublishedAt.Equal(b.Candidate.PublishedAt) {
			if a.Candidate.PublishedAt.After(b.Candidate.PublishedAt) {
				return -1
			}
			return 1
		}
		if a.Candidate.ID < b.Candidate.ID {
			return -1
		}
		if a.Candidate.ID > b.Candidate.ID {
			return 1
		}
		return 0
	})
}

func hasDistinctExploreCandidate(
	explore []ScoredCandidate,
	crossRelated []ScoredCandidate,
	used map[string]struct{},
) bool {
	if len(explore) == 0 {
		return false
	}
	if len(crossRelated) == 0 {
		for i := range explore {
			if _, alreadyUsed := used[explore[i].Candidate.ID]; !alreadyUsed {
				return true
			}
		}
		return false
	}
	relatedIDs := make(map[string]struct{}, len(crossRelated))
	for i := range crossRelated {
		relatedIDs[crossRelated[i].Candidate.ID] = struct{}{}
	}
	for i := range explore {
		id := explore[i].Candidate.ID
		if _, alreadyUsed := used[id]; alreadyUsed {
			continue
		}
		if _, inRelated := relatedIDs[id]; !inRelated {
			return true
		}
	}
	return false
}

func appendWithDiversity(
	picked []ScoredCandidate,
	pool []ScoredCandidate,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
	maxPerAuthor int,
	maxPerDir int,
) []ScoredCandidate {
	for _, item := range pool {
		if len(picked) >= target {
			break
		}
		if _, exists := used[item.Candidate.ID]; exists {
			continue
		}
		authorKey := normalizeKey(item.Candidate.Author)
		if authorKey != "" && authorCounts[authorKey] >= maxPerAuthor {
			continue
		}
		dk := makeDirKey(item.Candidate)
		if dk.valid() && dirCounts[dk] >= maxPerDir {
			continue
		}
		used[item.Candidate.ID] = struct{}{}
		if authorKey != "" {
			authorCounts[authorKey]++
		}
		if dk.valid() {
			dirCounts[dk]++
		}
		picked = append(picked, item)
	}
	return picked
}

func appendUnconstrained(
	picked []ScoredCandidate,
	pool []ScoredCandidate,
	target int,
	used map[string]struct{},
	authorCounts map[string]int,
	dirCounts map[dirKey]int,
) []ScoredCandidate {
	for _, item := range pool {
		if len(picked) >= target {
			break
		}
		if _, exists := used[item.Candidate.ID]; exists {
			continue
		}
		used[item.Candidate.ID] = struct{}{}
		recordDiversity(item.Candidate, authorCounts, dirCounts)
		picked = append(picked, item)
	}
	return picked
}

func recordDiversity(cand Candidate, authorCounts map[string]int, dirCounts map[dirKey]int) {
	if authorKey := normalizeKey(cand.Author); authorKey != "" {
		authorCounts[authorKey]++
	}
	if dk := makeDirKey(cand); dk.valid() {
		dirCounts[dk]++
	}
}

func directoryKey(cand Candidate) string {
	if cand.DriveID == "" || cand.ParentID == "" {
		return ""
	}
	return cand.DriveID + "\x00" + cand.ParentID
}

// spreadAdjacent reorders picked items with a single greedy pass to avoid
// placing two cards with the same author or directory right next to each other
// while keeping higher-ranked items near the front.
func spreadAdjacent(items []ScoredCandidate) []ScoredCandidate {
	return spreadAdjacentAfter(items, 0)
}

// spreadAdjacentAfter keeps the first pinnedPrefix items intact in order (used
// for natural multi-episode series continuation) and greedily spreads the
// remaining tail so the item immediately after the prefix and adjacent tail
// items avoid repeating the same directory or author.
func spreadAdjacentAfter(items []ScoredCandidate, pinnedPrefix int) []ScoredCandidate {
	if pinnedPrefix < 0 {
		pinnedPrefix = 0
	}
	if pinnedPrefix >= len(items) {
		return items
	}
	if pinnedPrefix == 0 && len(items) <= 2 {
		return items
	}
	start := pinnedPrefix
	if start == 0 {
		start = 1
	}
	tail := items[start:]
	var usedStack [64]bool
	var used []bool
	if len(tail) <= len(usedStack) {
		used = usedStack[:len(tail)]
	} else {
		used = make([]bool, len(tail))
	}

	out := make([]ScoredCandidate, 0, len(items))
	out = append(out, items[:start]...)
	firstUnused := 0
	for len(out) < len(items) {
		for used[firstUnused] {
			firstUnused++
		}
		prev := out[len(out)-1].Candidate
		chosen := firstUnused
		for i := firstUnused; i < len(tail); i++ {
			if used[i] {
				continue
			}
			if !sameCluster(prev, tail[i].Candidate) {
				chosen = i
				break
			}
		}
		used[chosen] = true
		out = append(out, tail[chosen])
	}
	return out
}

func sameCluster(a, b Candidate) bool {
	if a.DriveID != "" && a.ParentID != "" && a.DriveID == b.DriveID && a.ParentID == b.ParentID {
		return true
	}
	return equalLowerNonEmpty(a.Author, b.Author)
}
