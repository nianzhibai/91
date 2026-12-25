package recommend

import (
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const (
	shortsEventHalfLifeDays = 30.0
	shortsShortTermCount    = 10
	shortsShortTermBoost    = 1.6

	shortsLikeWeight     = 5.0
	shortsCompleteWeight = 3.0
	shortsLoopBonus      = 1.5
	shortsMaxLoopBonus   = 3
	shortsPartialWeight  = 1.0
	detailCompleteWeight = 2.0
	detailPartialWeight  = 1.0

	shortsWeightTag       = 0.40
	shortsWeightAuthor    = 0.20
	shortsWeightDir       = 0.20
	shortsWeightQuality   = 0.10
	shortsWeightFreshness = 0.10
	shortsWeightAfterRel  = 0.20
	shortsJitter          = 0.05
)

const (
	WatchEventSourceShorts = "shorts"
	WatchEventSourceDetail = "detail"
)

// WatchEventKind classifies one playback session for recommendation profiling.
type WatchEventKind string

const (
	WatchEventComplete WatchEventKind = "complete"
	WatchEventPartial  WatchEventKind = "partial"
	WatchEventSkip     WatchEventKind = "skip"
)

// WatchEvent is a single pure watch signal for one video.
type WatchEvent struct {
	VideoID   string
	Source    string
	Kind      WatchEventKind
	LoopCount int
	CreatedAt time.Time
}

// ReactionEvent is an account-scoped like or dislike signal.
type ReactionEvent struct {
	VideoID   string
	Liked     bool
	Disliked  bool
	UpdatedAt time.Time
}

// UserSignalSnapshot bundles all inputs needed to build a positive-only user
// recommendation profile.
type UserSignalSnapshot struct {
	Events    []WatchEvent
	Reactions []ReactionEvent
	Videos    map[string]Candidate
}

// UserProfile stores positive-only interest weights plus per-video dislike
// suppressions. Skips and dislikes never penalize tags, authors, or
// directories so quick browsing in a personal library cannot accidentally
// suppress topics.
type UserProfile struct {
	TagWeights    map[string]float64
	AuthorWeights map[string]float64
	DirWeights    map[string]float64
	DislikedIDs   map[string]struct{}
}

// HasPositiveSignals reports whether the user has accumulated any positive
// tag, author, or directory preference weights.
func (p UserProfile) HasPositiveSignals() bool {
	return len(p.TagWeights) > 0 || len(p.AuthorWeights) > 0 || len(p.DirWeights) > 0
}

// TopTags returns up to limit normalized tags ranked by profile weight times
// tag IDF, the same product scoreShortsCandidate sums, so recall spends its
// tag slots on the interests that actually drive scoring instead of broad
// tags that accumulate weight simply by appearing on most watched videos.
func (p UserProfile) TopTags(limit int, stats TagStats) []string {
	if limit <= 0 || len(p.TagWeights) == 0 {
		return nil
	}
	stats = NormalizeTagStats(stats)
	pairs := make([]weightedKey, 0, len(p.TagWeights))
	for tag, weight := range p.TagWeights {
		if weight <= 0 || strings.TrimSpace(tag) == "" {
			continue
		}
		w := weight * TagIDF(tag, stats)
		if w <= 0 {
			continue
		}
		pairs = append(pairs, weightedKey{key: tag, weight: w})
	}
	return selectTopWeightedKeys(pairs, limit)
}

// TopAuthors returns up to limit highest-weight normalized authors in descending order.
func (p UserProfile) TopAuthors(limit int) []string {
	return topWeightedKeys(p.AuthorWeights, limit)
}

// Clone returns an independent deep copy of p so cached profiles can be updated
// via copy-on-write without racing against concurrent readers.
func (p UserProfile) Clone() UserProfile {
	cloneFloat := func(src map[string]float64) map[string]float64 {
		dst := make(map[string]float64, len(src))
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}
	cloneSet := func(src map[string]struct{}) map[string]struct{} {
		dst := make(map[string]struct{}, len(src))
		for k := range src {
			dst[k] = struct{}{}
		}
		return dst
	}
	return UserProfile{
		TagWeights:    cloneFloat(p.TagWeights),
		AuthorWeights: cloneFloat(p.AuthorWeights),
		DirWeights:    cloneFloat(p.DirWeights),
		DislikedIDs:   cloneSet(p.DislikedIDs),
	}
}

func (p *UserProfile) addPositiveCandidate(cand Candidate, weight float64) {
	if weight <= 0 {
		return
	}
	if p.TagWeights == nil {
		p.TagWeights = make(map[string]float64)
	}
	if p.AuthorWeights == nil {
		p.AuthorWeights = make(map[string]float64)
	}
	if p.DirWeights == nil {
		p.DirWeights = make(map[string]float64)
	}
	if len(cand.Tags) <= 8 {
		var buf [8]string
		for _, tag := range appendUniqueNormalizedTags(buf[:0], cand.Tags) {
			p.TagWeights[tag] += weight
		}
	} else {
		for tag := range normalizedUniqueTags(cand.Tags) {
			p.TagWeights[tag] += weight
		}
	}
	if authorKey := normalizeKey(cand.Author); authorKey != "" {
		p.AuthorWeights[authorKey] += weight
	}
	if dirKey := directoryKey(cand); dirKey != "" {
		p.DirWeights[dirKey] += weight
	}
}

func watchEventBaseWeight(ev WatchEvent) float64 {
	if ev.Source == WatchEventSourceDetail {
		switch ev.Kind {
		case WatchEventComplete:
			return detailCompleteWeight
		case WatchEventPartial:
			return detailPartialWeight
		default:
			return 0
		}
	}
	switch ev.Kind {
	case WatchEventComplete:
		loops := min(max(0, ev.LoopCount), shortsMaxLoopBonus)
		return shortsCompleteWeight + float64(loops)*shortsLoopBonus
	case WatchEventPartial:
		return shortsPartialWeight
	case WatchEventSkip:
		// Skips never enter the interest profile or subtract topic affinity.
		return 0
	default:
		return 0
	}
}

// applyWatchEvent folds one watch event into p. It returns true when a shorts
// event contributed positive affinity (used by BuildUserProfile to count
// short-term boosted shorts events; detail events enrich long-term affinity
// without consuming or receiving the shorts session boost).
func (p *UserProfile) applyWatchEvent(
	ev WatchEvent,
	videos map[string]Candidate,
	now time.Time,
	shortTermBoost bool,
) bool {
	if ev.VideoID == "" {
		return false
	}
	base := watchEventBaseWeight(ev)
	if base <= 0 {
		return false
	}
	cand, ok := videos[ev.VideoID]
	if !ok {
		return false
	}
	weight := base * profileTimeDecay(ev.CreatedAt, now)
	isDetail := ev.Source == WatchEventSourceDetail
	if shortTermBoost && !isDetail {
		weight *= shortsShortTermBoost
	}
	p.addPositiveCandidate(cand, weight)
	return !isDetail
}

// ApplyWatchEvents incrementally folds newly reported watch events into p so
// high-frequency telemetry batches do not force full historical profile rebuilds.
//
// It approximates BuildUserProfile: every new shorts event gets the short-term
// boost because it is the newest, while events it pushes out of the newest
// shortsShortTermCount keep theirs. Detail events fold in without the shorts
// short-term boost. Weights therefore run slightly high until the cached
// profile expires and is rebuilt from history.
func (p *UserProfile) ApplyWatchEvents(events []WatchEvent, videos map[string]Candidate, now time.Time) {
	for _, ev := range events {
		p.applyWatchEvent(ev, videos, now, ev.Source != WatchEventSourceDetail)
	}
}

// ApplyReaction incrementally updates p for additive reaction transitions
// (none/dislike -> like, none -> dislike, dislike -> none). Transitions that
// remove a prior like should instead invalidate the cache for a clean rebuild.
func (p *UserProfile) ApplyReaction(videoID string, liked, disliked bool, cand Candidate, hasCand bool) {
	if videoID == "" {
		return
	}
	if p.DislikedIDs == nil {
		p.DislikedIDs = make(map[string]struct{})
	}
	if disliked {
		p.DislikedIDs[videoID] = struct{}{}
		return
	}
	delete(p.DislikedIDs, videoID)
	if liked && hasCand {
		p.addPositiveCandidate(cand, shortsLikeWeight)
	}
}

// BuildUserProfile constructs a positive-only user profile from recent watch
// events and account reactions.
func BuildUserProfile(snapshot UserSignalSnapshot, now time.Time) UserProfile {
	profile := UserProfile{
		TagWeights:    make(map[string]float64),
		AuthorWeights: make(map[string]float64),
		DirWeights:    make(map[string]float64),
		DislikedIDs:   make(map[string]struct{}),
	}

	// Process watch events (assumed newest-first, though decay uses CreatedAt).
	positiveShortsSeen := 0
	for _, ev := range snapshot.Events {
		if profile.applyWatchEvent(ev, snapshot.Videos, now, positiveShortsSeen < shortsShortTermCount) {
			positiveShortsSeen++
		}
	}

	// Process account-scoped reactions.
	for _, react := range snapshot.Reactions {
		if react.VideoID == "" {
			continue
		}
		if react.Disliked {
			// Suppress only this specific video; never penalize its tags/author/dir.
			profile.DislikedIDs[react.VideoID] = struct{}{}
			continue
		}
		if !react.Liked {
			continue
		}
		cand, ok := snapshot.Videos[react.VideoID]
		if !ok {
			continue
		}
		weight := shortsLikeWeight * profileTimeDecay(react.UpdatedAt, now)
		profile.addPositiveCandidate(cand, weight)
	}

	return profile
}

// ShortsBatchRequest carries all pure inputs for assembling one shorts
// recommend batch.
type ShortsBatchRequest struct {
	Profile         UserProfile
	After           *Candidate
	AfterDirProfile DirProfile
	AfterDirPeers   []Candidate
	Candidates      []Candidate
	Explore         []Candidate
	Exclude         map[string]struct{}
	SoftCooldown    map[string]struct{}
	TagStats        TagStats
	Now             time.Time
	Limit           int
}

// PickShortsBatch selects up to req.Limit videos for the shorts recommend feed.
//
// Invariants:
//   - Positive-only profile scoring: skips/dislikes never reduce tag/author/dir scores.
//   - Disliked individual videos and session-excluded videos are skipped.
//   - Cold-start sessions (no positive signals and no after video) degrade cleanly
//     to the SFB1 full-catalog Explore slice.
//   - When After belongs to a semantic directory, same-directory / next-in-series
//     slots are capped hard at max(1, Limit*2/5) across the whole batch.
//   - At least max(1, Limit/5) slot is reserved for full-catalog exploration when
//     distinct explore candidates exist.
func PickShortsBatch(req ShortsBatchRequest, rng *rand.Rand) []ScoredCandidate {
	if req.Limit <= 0 {
		return nil
	}
	stats := NormalizeTagStats(req.TagStats)

	hardExclude := make(map[string]struct{}, len(req.Exclude)+len(req.Profile.DislikedIDs)+1)
	for id := range req.Exclude {
		hardExclude[id] = struct{}{}
	}
	for id := range req.Profile.DislikedIDs {
		hardExclude[id] = struct{}{}
	}
	if req.After != nil && req.After.ID != "" {
		hardExclude[req.After.ID] = struct{}{}
	}

	// Cold-start fast path: no positive signals and no anchor -> preserve pure SFB1 order.
	if !req.Profile.HasPositiveSignals() && req.After == nil && len(req.Explore) > 0 {
		return pickColdStartExplore(req.Explore, hardExclude, req.SoftCooldown, req.Limit)
	}

	scorer := newShortsScorer(req.Profile, req.After, stats)

	// Primary pass respects soft cooldown (e.g. post-cycle-reset boundary tail);
	// if the catalog is small and cooldown drains everything, a fallback pass
	// relaxes SoftCooldown while still respecting hardExclude (session served +
	// disliked + after).
	picked, pinnedSeriesPrefix := assembleShortsBatch(req, &scorer, hardExclude, req.SoftCooldown, rng)
	if len(picked) < req.Limit && len(req.SoftCooldown) > 0 {
		used := make(map[string]struct{}, len(hardExclude)+len(picked))
		for id := range hardExclude {
			used[id] = struct{}{}
		}
		for _, item := range picked {
			used[item.Candidate.ID] = struct{}{}
		}
		fallbackReq := req
		fallbackReq.Limit = req.Limit - len(picked)
		extra, extraPinned := assembleShortsBatch(fallbackReq, &scorer, used, nil, rng)
		if len(picked) == 0 {
			pinnedSeriesPrefix = extraPinned
		}
		picked = append(picked, extra...)
	}

	return spreadAdjacentAfter(picked, pinnedSeriesPrefix)
}

func pickColdStartExplore(
	explore []Candidate,
	hardExclude map[string]struct{},
	recent map[string]struct{},
	limit int,
) []ScoredCandidate {
	out := make([]ScoredCandidate, 0, limit)
	used := make(map[string]struct{}, len(hardExclude)+limit)
	for id := range hardExclude {
		used[id] = struct{}{}
	}
	for _, cand := range explore {
		if len(out) >= limit {
			break
		}
		if cand.ID == "" {
			continue
		}
		if _, skip := used[cand.ID]; skip {
			continue
		}
		if _, cool := recent[cand.ID]; cool {
			continue
		}
		used[cand.ID] = struct{}{}
		out = append(out, ScoredCandidate{Candidate: cand, IsExplore: true})
	}
	if len(out) < limit && len(recent) > 0 {
		for _, cand := range explore {
			if len(out) >= limit {
				break
			}
			if cand.ID == "" {
				continue
			}
			if _, skip := used[cand.ID]; skip {
				continue
			}
			used[cand.ID] = struct{}{}
			out = append(out, ScoredCandidate{Candidate: cand, IsExplore: true})
		}
	}
	return out
}

type shortsScorer struct {
	tagIDF        map[string]float64
	authorWeights map[string]float64
	dirWeights    map[dirKey]float64
	rawDirWeights map[string]float64
	useDirKeyMap  bool
	hasAfter      bool
	afterCtx      anchorContext
}

func newShortsScorer(profile UserProfile, after *Candidate, stats TagStats) shortsScorer {
	s := shortsScorer{
		authorWeights: profile.AuthorWeights,
		rawDirWeights: profile.DirWeights,
	}
	if len(profile.TagWeights) > 0 {
		s.tagIDF = make(map[string]float64, len(profile.TagWeights))
		for tag, w := range profile.TagWeights {
			if w > 0 {
				s.tagIDF[tag] = w * TagIDF(tag, stats)
			}
		}
	}
	if len(profile.DirWeights) > 0 {
		dkMap := make(map[dirKey]float64, len(profile.DirWeights))
		allSimple := true
		for k, w := range profile.DirWeights {
			if w <= 0 {
				continue
			}
			driveID, parentID, ok := strings.Cut(k, "\x00")
			if !ok || driveID == "" || parentID == "" || strings.IndexByte(parentID, 0) >= 0 {
				allSimple = false
				break
			}
			dkMap[dirKey{driveID: driveID, parentID: parentID}] = w
		}
		if allSimple {
			s.dirWeights = dkMap
			s.useDirKeyMap = true
		}
	}
	if after != nil {
		s.hasAfter = true
		s.afterCtx = newAnchorContext(*after, stats)
	}
	return s
}

func assembleShortsBatch(
	req ShortsBatchRequest,
	scorer *shortsScorer,
	hardExclude map[string]struct{},
	recent map[string]struct{},
	rng *rand.Rand,
) ([]ScoredCandidate, int) {
	used := make(map[string]struct{}, len(hardExclude)+req.Limit)
	for id := range hardExclude {
		used[id] = struct{}{}
	}
	isBlocked := func(id string) bool {
		if id == "" {
			return true
		}
		if _, skip := used[id]; skip {
			return true
		}
		if recent != nil {
			if _, cool := recent[id]; cool {
				return true
			}
		}
		return false
	}

	maxSameDir := max(1, (req.Limit*2)/5)
	maxPerAuthor := max(2, req.Limit/2)
	authorCounts := make(map[string]int, req.Limit)
	dirCounts := make(map[dirKey]int, req.Limit)
	picked := make([]ScoredCandidate, 0, req.Limit)
	pinnedSeriesPrefix := 0

	// 1) Semantic directory / next-in-series continuation from After.
	if req.After != nil && req.AfterDirProfile.Semantic && len(req.AfterDirPeers) > 0 {
		dirQuota := min(maxSameDir, req.Limit)
		if req.Limit >= 3 && len(req.Explore) > 0 && dirQuota >= req.Limit {
			dirQuota = req.Limit - 1
		}
		isSeriesDir := req.AfterDirProfile.Series || IsSeries(req.AfterDirPeers)
		var dirChoices []Candidate
		if isSeriesDir {
			excludeWithRecent := make(map[string]struct{}, len(used)+len(recent))
			for id := range used {
				excludeWithRecent[id] = struct{}{}
			}
			for id := range recent {
				excludeWithRecent[id] = struct{}{}
			}
			dirChoices = NextInSeries(*req.After, req.AfterDirPeers, excludeWithRecent, dirQuota)
		} else {
			peers := make([]Candidate, 0, len(req.AfterDirPeers))
			for _, peer := range req.AfterDirPeers {
				if !isBlocked(peer.ID) {
					peers = append(peers, peer)
				}
			}
			if rng != nil && len(peers) > 1 {
				rng.Shuffle(len(peers), func(i, j int) {
					peers[i], peers[j] = peers[j], peers[i]
				})
			}
			if len(peers) > dirQuota {
				peers = peers[:dirQuota]
			}
			dirChoices = peers
		}
		for _, cand := range dirChoices {
			if len(picked) >= dirQuota {
				break
			}
			if isBlocked(cand.ID) {
				continue
			}
			scored := scorer.score(cand, req.Now, rng)
			used[cand.ID] = struct{}{}
			recordDiversity(cand, authorCounts, dirCounts)
			picked = append(picked, scored)
		}
		if isSeriesDir {
			pinnedSeriesPrefix = len(picked)
		}
	}

	// Score multi-channel candidates.
	scoredCandidates := make([]ScoredCandidate, 0, len(req.Candidates))
	candSeen := make(map[string]struct{}, len(req.Candidates))
	for _, cand := range req.Candidates {
		if isBlocked(cand.ID) {
			continue
		}
		if _, dup := candSeen[cand.ID]; dup {
			continue
		}
		candSeen[cand.ID] = struct{}{}
		scoredCandidates = append(scoredCandidates, scorer.score(cand, req.Now, rng))
	}
	sortScoredDesc(scoredCandidates)

	// Prepare explore candidates in SFB1 order.
	exploreScored := make([]ScoredCandidate, 0, len(req.Explore))
	exploreSeen := make(map[string]struct{}, len(req.Explore))
	for _, cand := range req.Explore {
		if isBlocked(cand.ID) {
			continue
		}
		if _, dup := exploreSeen[cand.ID]; dup {
			continue
		}
		exploreSeen[cand.ID] = struct{}{}
		scored := scorer.score(cand, req.Now, rng)
		scored.IsExplore = true
		exploreScored = append(exploreScored, scored)
	}

	// Reserve at least one exploration slot when distinct explore items exist.
	exploreQuota := 0
	remaining := req.Limit - len(picked)
	if req.Limit >= 3 && remaining > 1 && hasDistinctExploreCandidate(exploreScored, scoredCandidates, used) {
		exploreQuota = max(1, req.Limit/5)
	}
	rankedTarget := req.Limit - exploreQuota

	// 2) Fill ranked slots obeying hard directory cap and soft author cap.
	picked = appendWithDiversity(picked, scoredCandidates, rankedTarget, used, authorCounts, dirCounts, maxPerAuthor, maxSameDir)

	// 3) Fill exploration slots from SFB1 full-catalog slice.
	picked = appendWithDiversity(picked, exploreScored, req.Limit, used, authorCounts, dirCounts, maxPerAuthor, maxSameDir)

	// 4) Relax author cap (keep hard dir cap first), then relax all caps as fallback.
	picked = appendWithDiversity(picked, scoredCandidates, req.Limit, used, authorCounts, dirCounts, req.Limit, maxSameDir)
	picked = appendWithDiversity(picked, exploreScored, req.Limit, used, authorCounts, dirCounts, req.Limit, maxSameDir)
	picked = appendUnconstrained(picked, scoredCandidates, req.Limit, used, authorCounts, dirCounts)
	picked = appendUnconstrained(picked, exploreScored, req.Limit, used, authorCounts, dirCounts)

	return picked, pinnedSeriesPrefix
}

func (s *shortsScorer) score(
	cand Candidate,
	now time.Time,
	rng *rand.Rand,
) ScoredCandidate {
	var tagSum float64
	if len(s.tagIDF) > 0 && len(cand.Tags) > 0 {
		if len(cand.Tags) <= 8 {
			var buf [8]string
			for _, tag := range appendUniqueNormalizedTags(buf[:0], cand.Tags) {
				if v := s.tagIDF[tag]; v > 0 {
					tagSum += v
				}
			}
		} else {
			for tag := range normalizedUniqueTags(cand.Tags) {
				if v := s.tagIDF[tag]; v > 0 {
					tagSum += v
				}
			}
		}
	}
	tagAff := 1.0 - math.Exp(-tagSum/6.0)

	authorAff := 0.0
	if len(s.authorWeights) > 0 {
		if authorKey := normalizeKey(cand.Author); authorKey != "" {
			if w := s.authorWeights[authorKey]; w > 0 {
				authorAff = 1.0 - math.Exp(-w/5.0)
			}
		}
	}

	dirAff := 0.0
	if len(s.rawDirWeights) > 0 {
		var w float64
		if s.useDirKeyMap {
			if dk := makeDirKey(cand); dk.valid() {
				w = s.dirWeights[dk]
			}
		} else if dk := directoryKey(cand); dk != "" {
			w = s.rawDirWeights[dk]
		}
		if w > 0 {
			dirAff = 1.0 - math.Exp(-w/4.0)
		}
	}

	quality := QualityScore(cand.Likes, cand.Dislikes)
	freshness := FreshnessScore(cand.PublishedAt, now)

	afterBonus := 0.0
	if s.hasAfter {
		afterRel, _, _, _, _ := s.afterCtx.contentRelevance(cand)
		afterBonus = shortsWeightAfterRel * afterRel
	}

	jitter := 0.0
	if rng != nil {
		jitter = rng.Float64() * shortsJitter
	}

	score := shortsWeightTag*tagAff +
		shortsWeightAuthor*authorAff +
		shortsWeightDir*dirAff +
		shortsWeightQuality*quality +
		shortsWeightFreshness*freshness +
		afterBonus +
		jitter

	return ScoredCandidate{
		Candidate:      cand,
		Score:          score,
		Relevance:      tagAff + authorAff + dirAff + afterBonus,
		TagScore:       tagAff,
		AuthorScore:    authorAff,
		DirScore:       dirAff,
		QualityScore:   quality,
		FreshnessScore: freshness,
	}
}

func profileTimeDecay(eventTime, now time.Time) float64 {
	if eventTime.IsZero() || now.IsZero() {
		return 1.0
	}
	ageDays := now.Sub(eventTime).Hours() / 24.0
	if ageDays <= 0 {
		return 1.0
	}
	return math.Exp(-math.Ln2 * ageDays / shortsEventHalfLifeDays)
}

type weightedKey struct {
	key    string
	weight float64
}

func topWeightedKeys(weights map[string]float64, limit int) []string {
	if limit <= 0 || len(weights) == 0 {
		return nil
	}
	pairs := make([]weightedKey, 0, len(weights))
	for k, w := range weights {
		if w <= 0 || strings.TrimSpace(k) == "" {
			continue
		}
		pairs = append(pairs, weightedKey{key: k, weight: w})
	}
	return selectTopWeightedKeys(pairs, limit)
}

func selectTopWeightedKeys(pairs []weightedKey, limit int) []string {
	if len(pairs) == 0 || limit <= 0 {
		return nil
	}
	slices.SortFunc(pairs, func(a, b weightedKey) int {
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		if a.key < b.key {
			return -1
		}
		if a.key > b.key {
			return 1
		}
		return 0
	})
	if len(pairs) > limit {
		pairs = pairs[:limit]
	}
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.key
	}
	return out
}
