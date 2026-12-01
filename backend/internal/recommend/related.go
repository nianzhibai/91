package recommend

import (
	"math/rand/v2"
	"sort"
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

	readyCandidates, pendingCandidates := splitByReadiness(req.Candidates, req.Anchor.ID)
	readyExplore, pendingExplore := splitByReadiness(req.Explore, req.Anchor.ID)

	picked := make([]ScoredCandidate, 0, req.Limit)
	used := map[string]struct{}{req.Anchor.ID: {}}

	picked = fillRelatedTier(
		picked,
		used,
		req,
		stats,
		readyCandidates,
		readyExplore,
		rng,
	)
	if len(picked) < req.Limit {
		picked = fillRelatedTier(
			picked,
			used,
			req,
			stats,
			pendingCandidates,
			pendingExplore,
			rng,
		)
	}

	return spreadAdjacent(picked)
}

func fillRelatedTier(
	picked []ScoredCandidate,
	used map[string]struct{},
	req RelatedRequest,
	stats TagStats,
	candidates []Candidate,
	explore []Candidate,
	rng *rand.Rand,
) []ScoredCandidate {
	remaining := req.Limit - len(picked)
	if remaining <= 0 || (len(candidates) == 0 && len(explore) == 0) {
		return picked
	}

	crossRelated := make([]ScoredCandidate, 0, len(candidates))
	sameParent := make([]ScoredCandidate, 0)
	unmatched := make([]ScoredCandidate, 0)

	for _, cand := range candidates {
		if _, exists := used[cand.ID]; exists {
			continue
		}
		scored := scoreRelatedCandidate(req.Anchor, cand, stats, req.Now, rng)
		switch {
		case scored.SameParent:
			sameParent = append(sameParent, scored)
		case scored.Relevance > 0:
			crossRelated = append(crossRelated, scored)
		default:
			unmatched = append(unmatched, scored)
		}
	}

	sortScoredDesc(crossRelated)
	sortScoredDesc(sameParent)
	sortScoredDesc(unmatched)

	exploreCross := make([]ScoredCandidate, 0, len(explore))
	exploreSameParent := make([]ScoredCandidate, 0)
	for _, cand := range explore {
		if _, exists := used[cand.ID]; exists {
			continue
		}
		scored := scoreRelatedCandidate(req.Anchor, cand, stats, req.Now, rng)
		scored.IsExplore = true
		if scored.SameParent {
			exploreSameParent = append(exploreSameParent, scored)
		} else {
			exploreCross = append(exploreCross, scored)
		}
	}
	if rng != nil {
		shuffleScored(exploreCross, rng)
		shuffleScored(exploreSameParent, rng)
	}

	maxPerAuthor := max(2, req.Limit/3)
	maxPerDir := max(2, req.Limit/3)
	authorCounts := make(map[string]int, req.Limit)
	dirCounts := make(map[string]int, req.Limit)
	for _, item := range picked {
		recordDiversity(item.Candidate, authorCounts, dirCounts)
	}

	// Reserve exploration slots only when exploration contains distinct
	// cross-directory candidates outside the related pool.
	exploreQuota := 0
	if remaining >= 4 && hasDistinctExploreCandidate(exploreCross, crossRelated, used) {
		exploreQuota = max(1, remaining/3)
	}
	relatedTarget := len(picked) + (remaining - exploreQuota)

	// 1) Cross-directory related candidates with diversity caps.
	picked = appendWithDiversity(picked, crossRelated, relatedTarget, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)

	// 2) Cross-directory explore pool fills the reserved exploration slots
	// (and any shortfall from step 1). Prefer items with lower dislike penalty.
	picked = appendWithDiversity(picked, filterAcceptableExplore(exploreCross), req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)

	// 3) If still short, allow remaining cross-directory related candidates
	// (capped first, then unconstrained).
	picked = appendWithDiversity(picked, crossRelated, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)
	picked = appendUnconstrained(picked, crossRelated, req.Limit, used, authorCounts, dirCounts)

	// 4) Unmatched candidates and any remaining cross-directory explore entries
	// before falling back to same-parent directory videos.
	picked = appendWithDiversity(picked, unmatched, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxPerDir)
	picked = appendUnconstrained(picked, exploreCross, req.Limit, used, authorCounts, dirCounts)
	picked = appendUnconstrained(picked, unmatched, req.Limit, used, authorCounts, dirCounts)

	// 5) Same-parent directory videos only as a last resort within this readiness tier.
	picked = appendUnconstrained(picked, sameParent, req.Limit, used, authorCounts, dirCounts)
	picked = appendUnconstrained(picked, exploreSameParent, req.Limit, used, authorCounts, dirCounts)

	return picked
}

func scoreRelatedCandidate(
	anchor Candidate,
	cand Candidate,
	stats TagStats,
	now time.Time,
	rng *rand.Rand,
) ScoredCandidate {
	relevance, tagScore, authorScore, dirScore, seriesScore := ContentRelevance(anchor, cand, stats)
	sameParent := SameParentDirectory(anchor, cand)

	quality := QualityScore(cand.Likes, cand.Dislikes)
	freshness := FreshnessScore(cand.PublishedAt, now)
	jitter := 0.0
	if rng != nil {
		jitter = rng.Float64() * relatedJitter
	}

	score := relevance + weightQuality*(quality-0.5) + weightFreshness*freshness + jitter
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
		SameParent:     sameParent,
	}
}

// filterAcceptableExplore avoids surfacing heavily disliked videos in the
// primary exploration pass (they remain eligible in the final fallback).
func filterAcceptableExplore(items []ScoredCandidate) []ScoredCandidate {
	if len(items) == 0 {
		return nil
	}
	out := make([]ScoredCandidate, 0, len(items))
	for _, item := range items {
		if item.Candidate.Dislikes > 0 && item.QualityScore < 0.35 {
			continue
		}
		out = append(out, item)
	}
	return out
}

func splitByReadiness(items []Candidate, anchorID string) (ready, pending []Candidate) {
	if len(items) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(items)+1)
	seen[anchorID] = struct{}{}
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		if _, dup := seen[item.ID]; dup {
			continue
		}
		seen[item.ID] = struct{}{}
		if item.ThumbnailReady {
			ready = append(ready, item)
		} else {
			pending = append(pending, item)
		}
	}
	return ready, pending
}

func sortScoredDesc(items []ScoredCandidate) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score > items[j].Score
		}
		if !items[i].Candidate.PublishedAt.Equal(items[j].Candidate.PublishedAt) {
			return items[i].Candidate.PublishedAt.After(items[j].Candidate.PublishedAt)
		}
		return items[i].Candidate.ID < items[j].Candidate.ID
	})
}

func shuffleScored(items []ScoredCandidate, rng *rand.Rand) {
	if len(items) <= 1 || rng == nil {
		return
	}
	rng.Shuffle(len(items), func(i, j int) {
		items[i], items[j] = items[j], items[i]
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
	relatedIDs := make(map[string]struct{}, len(crossRelated))
	for _, item := range crossRelated {
		relatedIDs[item.Candidate.ID] = struct{}{}
	}
	for _, item := range explore {
		if _, alreadyUsed := used[item.Candidate.ID]; alreadyUsed {
			continue
		}
		if _, inRelated := relatedIDs[item.Candidate.ID]; !inRelated {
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
	dirCounts map[string]int,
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
		dirKey := directoryKey(item.Candidate)
		if dirKey != "" && dirCounts[dirKey] >= maxPerDir {
			continue
		}
		used[item.Candidate.ID] = struct{}{}
		recordDiversity(item.Candidate, authorCounts, dirCounts)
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
	dirCounts map[string]int,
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

func recordDiversity(cand Candidate, authorCounts, dirCounts map[string]int) {
	if authorKey := normalizeKey(cand.Author); authorKey != "" {
		authorCounts[authorKey]++
	}
	if dirKey := directoryKey(cand); dirKey != "" {
		dirCounts[dirKey]++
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
	out := make([]ScoredCandidate, 0, len(items))
	out = append(out, items[:start]...)
	remaining := append([]ScoredCandidate(nil), items[start:]...)

	for len(remaining) > 0 {
		prev := out[len(out)-1].Candidate
		chosen := 0
		for i, cand := range remaining {
			if !sameCluster(prev, cand.Candidate) {
				chosen = i
				break
			}
		}
		out = append(out, remaining[chosen])
		remaining = append(remaining[:chosen], remaining[chosen+1:]...)
	}
	return out
}

func sameCluster(a, b Candidate) bool {
	if dirA := directoryKey(a); dirA != "" && dirA == directoryKey(b) {
		return true
	}
	if authorA := normalizeKey(a.Author); authorA != "" && authorA == normalizeKey(b.Author) {
		return true
	}
	return false
}
