package api

import (
	"context"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/recommend"
)

const (
	userProfileCacheTTL          = 5 * time.Minute
	dirProfileCacheTTL           = 10 * time.Minute
	maxUserProfileCacheEntries   = 256
	maxDirProfileCacheEntries    = 512
	maxShortsRecommendServed     = 400
	maxShortsRecommendBatchCache = 8
	shortsRecommendDirPeersLimit = 64
	shortsRecommendTagRecent     = 20
	shortsRecommendTagSample     = 20
	shortsRecommendAuthorLimit   = 16
	shortsRecommendHotLimit      = 16
	shortsRecommendLatestLimit   = 16
)

type shortsRecommendBatch struct {
	videoIDs   []string
	nextCursor int
}

// shortsFeedEntry pairs one shorts feed snapshot with its per-account
// personalized recommendation states inside feedSessionStore so snapshots and
// recommendation sessions share one TTL and LRU eviction lifecycle.
type shortsFeedEntry struct {
	*catalog.ShortsFeedSnapshot
	mu                 sync.Mutex
	lastPersistedTouch time.Time
	pendingTouch       time.Time
	states             map[int64]*shortsRecommendSession
}

func (e *shortsFeedEntry) shouldTouch(now time.Time, interval time.Duration) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.lastPersistedTouch.IsZero() && now.Sub(e.lastPersistedTouch) < interval {
		if now.After(e.pendingTouch) {
			e.pendingTouch = now
		}
		return false
	}
	e.lastPersistedTouch = now
	e.pendingTouch = time.Time{}
	return true
}

func (e *shortsFeedEntry) takePendingTouch() (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pendingTouch.IsZero() || !e.pendingTouch.After(e.lastPersistedTouch) {
		e.pendingTouch = time.Time{}
		return time.Time{}, false
	}
	ts := e.pendingTouch
	e.lastPersistedTouch = ts
	e.pendingTouch = time.Time{}
	return ts, true
}

func (e *shortsFeedEntry) session(userID int64, create bool) *shortsRecommendSession {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if existing := e.states[userID]; existing != nil {
		return existing
	}
	if !create {
		return nil
	}
	if e.states == nil {
		e.states = make(map[int64]*shortsRecommendSession)
	}
	session := &shortsRecommendSession{
		userID:    userID,
		servedSet: make(map[string]struct{}),
		batches:   make(map[int]shortsRecommendBatch),
	}
	e.states[userID] = session
	return session
}

func (e *shortsFeedEntry) hasPersonalizedSession(userID int64) bool {
	session := e.session(userID, false)
	if session == nil {
		return false
	}
	session.mu.Lock()
	active := session.personalized
	session.mu.Unlock()
	return active
}

func (e *shortsFeedEntry) setRecentTailCooldown(userID int64, videoIDs []string) {
	if e == nil || len(videoIDs) == 0 {
		return
	}
	session := e.session(userID, true)
	session.mu.Lock()
	defer session.mu.Unlock()
	set := make(map[string]struct{}, len(videoIDs))
	for _, id := range videoIDs {
		if id != "" {
			set[id] = struct{}{}
		}
	}
	session.recentTailCooldown = set
}

// recordColdStartBatch tracks videos already delivered during the cold-start
// SFB1 pass so that transitioning mid-session into personalized mode (e.g.
// after liking the first clip) does not immediately serve them again.
func (e *shortsFeedEntry) recordColdStartBatch(userID int64, videos []*catalog.Video, nextCursor int) {
	if e == nil || len(videos) == 0 {
		return
	}
	session := e.session(userID, true)
	session.mu.Lock()
	defer session.mu.Unlock()
	for _, v := range videos {
		if v != nil && v.ID != "" {
			session.recordServed(v.ID)
		}
	}
	if nextCursor > session.exploreCursor {
		session.exploreCursor = nextCursor
	}
}

// shortsRecommendSession guards per-(token, user) shorts state under its own
// mutex so concurrent retries or overlapping prefetches on the same token never
// race on batch replay maps or served sets, and different accounts presenting
// the same token stay strictly isolated.
type shortsRecommendSession struct {
	mu sync.Mutex
	// userID is the account the session was built for (0 when anonymous).
	userID             int64
	personalized       bool
	exploreCursor      int
	recentTailCooldown map[string]struct{}
	servedOrder        []string
	servedSet          map[string]struct{}
	batches            map[int]shortsRecommendBatch
	batchOrder         []int
}

func (s *Server) evictUserShortsFeeds(userID int64, unseenModesOnly bool) {
	if s == nil || userID <= 0 {
		return
	}
	s.shortsFeeds.deleteWhere(func(entry *shortsFeedEntry) bool {
		if entry == nil || entry.ShortsFeedSnapshot == nil {
			return false
		}
		if entry.OwnerUserID != userID {
			return false
		}
		if !unseenModesOnly {
			return true
		}
		return catalog.IsShortsSeenFilteredMode(entry.Mode)
	})
}

func (s *Server) shortsRecommendSession(token string, userID int64, create bool) *shortsRecommendSession {
	entry, ok := s.shortsFeeds.peek(token)
	if !ok || entry == nil {
		return nil
	}
	return entry.session(userID, create)
}

func (s *Server) hasPersonalizedShortsSession(token string, userID int64) bool {
	entry, ok := s.shortsFeeds.peek(token)
	if !ok || entry == nil {
		return false
	}
	return entry.hasPersonalizedSession(userID)
}

type userProfileMutationToken struct {
	baseVersion uint64
	warm        bool
}

// beginUserProfileMutation captures the cached profile's entry version BEFORE
// writing an event or reaction to SQLite so post-write CAS cannot succeed
// against a concurrent rebuild that already read the newly committed row.
func (s *Server) beginUserProfileMutation(userID int64, now time.Time) userProfileMutationToken {
	if s == nil || userID <= 0 {
		return userProfileMutationToken{}
	}
	if now.IsZero() {
		now = s.shortsNow()
	}
	baseVersion, warm := s.recommendCache.userProfiles.snapshotVersion(userID, now)
	return userProfileMutationToken{baseVersion: baseVersion, warm: warm}
}

// applyUserProfileWatchEvents incrementally folds newly persisted watch events
// into a warm cached profile using optimistic CAS against the pre-write entry
// version in mutation. If the cache was cold before the write or a concurrent
// rebuild/mutation changed the entry, the key is invalidated so the next read
// rebuilds cleanly from SQLite without double-counting.
func (s *Server) applyUserProfileWatchEvents(
	ctx context.Context,
	userID int64,
	mutation userProfileMutationToken,
	inputs []catalog.UserVideoEventInput,
	now time.Time,
) {
	if s == nil || userID <= 0 || len(inputs) == 0 || s.Catalog == nil {
		return
	}
	if now.IsZero() {
		now = s.shortsNow()
	}
	positiveIDs := make([]string, 0, len(inputs))
	events := make([]recommend.WatchEvent, 0, len(inputs))
	for _, ev := range inputs {
		if ev.Kind == catalog.UserVideoEventSkip {
			continue
		}
		events = append(events, recommend.WatchEvent{
			VideoID:   ev.VideoID,
			Source:    ev.Source,
			Kind:      recommend.WatchEventKind(ev.Kind),
			LoopCount: ev.LoopCount,
			CreatedAt: ev.CreatedAt,
		})
		positiveIDs = append(positiveIDs, ev.VideoID)
	}
	if len(events) == 0 {
		// Pure-skip batches mark user_video_seen in SQL without affecting the
		// positive-only interest profile, so avoid needless cache churn.
		return
	}
	if !mutation.warm {
		s.InvalidateUserProfile(userID)
		return
	}

	var videos map[string]recommend.Candidate
	if len(positiveIDs) > 0 {
		metaMap, err := s.Catalog.VideoProfileMetaByIDs(ctx, positiveIDs)
		if err != nil {
			s.InvalidateUserProfile(userID)
			return
		}
		videos = make(map[string]recommend.Candidate, len(metaMap))
		for id, meta := range metaMap {
			videos[id] = recommendCandidateFromProfileMeta(meta)
		}
	}

	s.recommendCache.userProfiles.updateCAS(userID, mutation.baseVersion, now, func(existing recommend.UserProfile) recommend.UserProfile {
		updated := existing.Clone()
		updated.ApplyWatchEvents(events, videos, now)
		return updated
	})
}

// applyUserProfileReaction updates a warm cached profile in place for additive
// reaction changes (none/dislike -> like, none -> dislike, dislike -> none)
// using CAS against the pre-write entry version in mutation, falling back to
// invalidation when a prior like is removed, the cache was cold before the
// write, or a concurrent rebuild raced with the write.
func (s *Server) applyUserProfileReaction(
	ctx context.Context,
	userID int64,
	mutation userProfileMutationToken,
	videoID string,
	previous catalog.VideoReaction,
	current catalog.VideoReaction,
) {
	if s == nil || userID <= 0 || previous == current {
		return
	}
	if previous == catalog.VideoReactionLike || !mutation.warm {
		s.InvalidateUserProfile(userID)
		return
	}
	now := s.shortsNow()

	var cand recommend.Candidate
	hasCand := false
	if current == catalog.VideoReactionLike && s.Catalog != nil {
		metaMap, err := s.Catalog.VideoProfileMetaByIDs(ctx, []string{videoID})
		if err != nil {
			s.InvalidateUserProfile(userID)
			return
		}
		if meta := metaMap[videoID]; meta != nil {
			cand = recommendCandidateFromProfileMeta(meta)
			hasCand = true
		}
	}

	s.recommendCache.userProfiles.updateCAS(userID, mutation.baseVersion, now, func(existing recommend.UserProfile) recommend.UserProfile {
		updated := existing.Clone()
		updated.ApplyReaction(
			videoID,
			current == catalog.VideoReactionLike,
			current == catalog.VideoReactionDislike,
			cand,
			hasCand,
		)
		return updated
	})
}

func recommendCandidateFromProfileMeta(meta *catalog.VideoProfileMeta) recommend.Candidate {
	if meta == nil {
		return recommend.Candidate{}
	}
	return recommend.Candidate{
		ID:       meta.ID,
		Author:   meta.Author,
		DriveID:  meta.DriveID,
		ParentID: meta.ParentID,
		Tags:     append([]string(nil), meta.Tags...),
	}
}

func (s *Server) loadUserProfile(ctx context.Context, userID int64) (recommend.UserProfile, error) {
	if userID <= 0 || s.Catalog == nil {
		return recommend.UserProfile{}, nil
	}
	now := s.shortsNow()
	cached, _, cacheVersion, ok := s.recommendCache.userProfiles.get(userID, now)
	if ok {
		return cached, nil
	}

	signals, err := s.Catalog.LoadUserWatchSignals(ctx, userID, now)
	if err != nil {
		return recommend.UserProfile{}, err
	}

	videos := make(map[string]recommend.Candidate, len(signals.Videos))
	for id, meta := range signals.Videos {
		videos[id] = recommendCandidateFromProfileMeta(meta)
	}
	events := make([]recommend.WatchEvent, 0, len(signals.Events))
	for _, ev := range signals.Events {
		events = append(events, recommend.WatchEvent{
			VideoID:   ev.VideoID,
			Source:    ev.Source,
			Kind:      recommend.WatchEventKind(ev.Kind),
			LoopCount: ev.LoopCount,
			CreatedAt: ev.CreatedAt,
		})
	}
	reactions := make([]recommend.ReactionEvent, 0, len(signals.Reactions))
	for _, react := range signals.Reactions {
		reactions = append(reactions, recommend.ReactionEvent{
			VideoID:   react.VideoID,
			Liked:     react.Reaction == catalog.VideoReactionLike,
			Disliked:  react.Reaction == catalog.VideoReactionDislike,
			UpdatedAt: react.UpdatedAt,
		})
	}

	profile := recommend.BuildUserProfile(recommend.UserSignalSnapshot{
		Events:    events,
		Reactions: reactions,
		Videos:    videos,
	}, now)

	s.recommendCache.userProfiles.setIfVersion(
		userID, profile, cacheVersion, now, userProfileCacheTTL, maxUserProfileCacheEntries,
	)
	return profile, nil
}

func (s *Server) loadDirectoryProfile(ctx context.Context, driveID, parentID string) (recommend.DirProfile, error) {
	driveID = strings.TrimSpace(driveID)
	parentID = strings.TrimSpace(parentID)
	if driveID == "" || parentID == "" || s.Catalog == nil {
		return recommend.DirProfile{}, nil
	}
	key := driveID + "\x00" + parentID
	now := s.shortsNow()

	cached, _, cacheVersion, ok := s.recommendCache.dirProfiles.get(key, now)
	if ok {
		return cached, nil
	}

	counts, taggedVideos, err := s.Catalog.DirectoryTagCounts(ctx, driveID, parentID)
	if err != nil {
		return recommend.DirProfile{}, err
	}
	profile := recommend.ClassifyDirectory(counts, taggedVideos)

	s.recommendCache.dirProfiles.setIfVersion(
		key, profile, cacheVersion, now, dirProfileCacheTTL, maxDirProfileCacheEntries,
	)
	return profile, nil
}

// nextShortsRecommendBatch serves one personalized shorts batch while keeping
// the SFB1 full-catalog shuffled rowid sequence as the exploration backbone.
func (s *Server) nextShortsRecommendBatch(
	ctx context.Context,
	feedEntry *shortsFeedEntry,
	userID int64,
	rowIDs *catalog.ShortsRowIDSnapshot,
	profile recommend.UserProfile,
	afterID string,
	cursor int,
	count int,
) ([]*catalog.Video, []int, int, error) {
	if cursor >= rowIDs.Count {
		return nil, nil, rowIDs.Count, nil
	}
	session := feedEntry.session(userID, true)
	if session == nil {
		session = &shortsRecommendSession{
			userID:    userID,
			servedSet: make(map[string]struct{}),
			batches:   make(map[int]shortsRecommendBatch),
		}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	session.personalized = true

	// 1) Idempotent replay for retried/StrictMode requests at the same cursor.
	if cached, ok := session.batches[cursor]; ok {
		videos, err := s.loadOrderedVisibleVideos(ctx, cached.videoIDs)
		if err != nil {
			return nil, nil, cursor, err
		}
		itemCursors := make([]int, len(videos))
		for i := range videos {
			itemCursors[i] = cursor + i + 1
		}
		return videos, itemCursors, cached.nextCursor, nil
	}

	if session.exploreCursor < cursor && len(session.servedOrder) == 0 {
		// Resumed after a restart or LRU eviction: advance exploration cursor to
		// the caller's resume slot so we don't replay from slot 0.
		session.exploreCursor = min(cursor, rowIDs.Count)
	}

	tagStats, err := s.cachedRecommendationTagStats(ctx)
	if err != nil {
		return nil, nil, cursor, err
	}

	userFilter := catalog.RecallUserFilter{
		UserID:              userID,
		ExcludeSeen:         userID > 0,
		ExcludeDisliked:     userID > 0,
		ExcludeSelfLikedHot: userID > 0,
	}

	exclude := make(map[string]struct{}, len(session.servedSet)+len(profile.DislikedIDs)+1)
	for id := range session.servedSet {
		exclude[id] = struct{}{}
	}
	for id := range profile.DislikedIDs {
		exclude[id] = struct{}{}
	}
	if afterID != "" {
		exclude[afterID] = struct{}{}
	}
	// Channels A/B/C already filter dislikes in SQL via userFilter.ExcludeDisliked,
	// so keep their Go-side exclude slice limited to transient session/anchor IDs
	// instead of inflating recommendationScanLimit with historical dislikes.
	var recallExcludeIDs []string
	if userFilter.ExcludeDisliked {
		recallExcludeIDs = make([]string, 0, len(session.servedSet)+1)
		for id := range session.servedSet {
			recallExcludeIDs = append(recallExcludeIDs, id)
		}
		if afterID != "" {
			if _, dup := session.servedSet[afterID]; !dup {
				recallExcludeIDs = append(recallExcludeIDs, afterID)
			}
		}
	} else {
		recallExcludeIDs = make([]string, 0, len(exclude))
		for id := range exclude {
			recallExcludeIDs = append(recallExcludeIDs, id)
		}
	}

	// 2) Resolve optional After video and its semantic directory peers.
	var afterCand *recommend.Candidate
	var afterDirProfile recommend.DirProfile
	var afterDirPeerItems []*catalog.RecommendationItem

	if afterID != "" {
		if v, err := s.Catalog.GetVideo(ctx, afterID); err == nil && v != nil && !v.Hidden {
			c := recommendCandidateFromVideo(v)
			afterCand = &c
			if v.DriveID != "" && v.ParentID != "" {
				if dirProf, dirErr := s.loadDirectoryProfile(ctx, v.DriveID, v.ParentID); dirErr == nil {
					afterDirProfile = dirProf
					if dirProf.Semantic {
						if peers, peerErr := s.Catalog.ListVisibleDirectoryRecommendationItems(
							ctx, v.DriveID, v.ParentID, shortsRecommendDirPeersLimit,
						); peerErr == nil {
							afterDirPeerItems = peers
							// Keep full peers for IsSeries/NextInSeries order detection,
							// while excluding already-seen episodes from selection.
							if userID > 0 && len(peers) > 0 {
								peerIDs := make([]string, 0, len(peers))
								for _, peer := range peers {
									if peer != nil && peer.Summary != nil && peer.Summary.ID != "" {
										peerIDs = append(peerIDs, peer.Summary.ID)
									}
								}
								if seenPeers, seenErr := s.Catalog.UserSeenVideoIDs(ctx, userID, peerIDs); seenErr == nil {
									for id := range seenPeers {
										exclude[id] = struct{}{}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// 3) Multi-channel small-pool indexed recall.
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	candidateItems := make([]*catalog.RecommendationItem, 0, 96)
	candidateSeen := make(map[string]struct{}, 96)
	appendCandidates := func(items []*catalog.RecommendationItem) {
		for _, item := range items {
			if item == nil || item.Summary == nil || item.Summary.ID == "" {
				continue
			}
			if _, dup := candidateSeen[item.Summary.ID]; dup {
				continue
			}
			candidateSeen[item.Summary.ID] = struct{}{}
			candidateItems = append(candidateItems, item)
		}
	}

	// Channel A: Top user tags + After video tags (rarest first, skipping broad
	// tags when narrower interests exist).
	recallTags := profile.TopTags(4, tagStats)
	if afterCand != nil && len(afterCand.Tags) > 0 {
		orderedAfterTags := sortTagsByRarity(afterCand.Tags, tagStats)
		recallTags = append(orderedAfterTags[:min(len(orderedAfterTags), 2)], recallTags...)
	}
	recallTags = filterBroadRecallTags(sortTagsByRarity(recallTags, tagStats), tagStats)
	if len(recallTags) > 0 {
		tagItems, err := s.Catalog.RecallRecommendationsByTags(
			ctx, recallTags, recallExcludeIDs, false, shortsRecommendTagRecent, shortsRecommendTagSample, rng, userFilter,
		)
		if err != nil {
			return nil, nil, cursor, err
		}
		appendCandidates(tagItems)
	}

	// Channel B: Up to 2 distinct authors (After video author first, then top
	// user authors) to keep indexed per-author recall bounded.
	recallAuthors := profile.TopAuthors(2)
	if afterCand != nil && strings.TrimSpace(afterCand.Author) != "" {
		recallAuthors = append([]string{afterCand.Author}, recallAuthors...)
	}
	seenAuthors := make(map[string]struct{}, 2)
	for _, author := range recallAuthors {
		if len(seenAuthors) >= 2 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(author))
		if key == "" {
			continue
		}
		if _, dup := seenAuthors[key]; dup {
			continue
		}
		seenAuthors[key] = struct{}{}
		authorItems, err := s.Catalog.RecallRecommendationsByAuthor(
			ctx, author, recallExcludeIDs, false, shortsRecommendAuthorLimit, rng, userFilter,
		)
		if err != nil {
			return nil, nil, cursor, err
		}
		appendCandidates(authorItems)
	}

	// Channel C: Small hot + latest pool for quality & freshness coverage.
	hotLatest, err := s.Catalog.RecallRecommendationsHotAndLatest(
		ctx, recallExcludeIDs, shortsRecommendHotLimit, shortsRecommendLatestLimit, userFilter,
	)
	if err != nil {
		return nil, nil, cursor, err
	}
	appendCandidates(hotLatest)

	// Channel D: SFB1 full-catalog shuffled slice for exploration & fallback.
	exploreWant := max(count*3, 15)
	exploreEntries, scannedExploreCursor, err := s.pullSFB1ExploreSlice(
		ctx, rowIDs, session.exploreCursor, exploreWant, exclude, userFilter,
	)
	if err != nil {
		return nil, nil, cursor, err
	}
	exploreItems := make([]*catalog.RecommendationItem, 0, len(exploreEntries))
	for _, entry := range exploreEntries {
		exploreItems = append(exploreItems, entry.item)
	}

	// Hydrate projected dedup tags in one batch query.
	allItemsToHydrate := make([]*catalog.RecommendationItem, 0, len(afterDirPeerItems)+len(candidateItems)+len(exploreItems))
	allItemsToHydrate = append(allItemsToHydrate, afterDirPeerItems...)
	allItemsToHydrate = append(allItemsToHydrate, candidateItems...)
	allItemsToHydrate = append(allItemsToHydrate, exploreItems...)
	if err := s.Catalog.HydrateRecommendationItemTags(ctx, allItemsToHydrate); err != nil {
		return nil, nil, cursor, err
	}

	candidates := make([]recommend.Candidate, 0, len(candidateItems))
	for _, item := range candidateItems {
		candidates = append(candidates, recommendCandidateFromItem(item))
	}
	explore := make([]recommend.Candidate, 0, len(exploreItems))
	for _, item := range exploreItems {
		explore = append(explore, recommendCandidateFromItem(item))
	}
	var afterDirPeers []recommend.Candidate
	for _, item := range afterDirPeerItems {
		afterDirPeers = append(afterDirPeers, recommendCandidateFromItem(item))
	}

	picked := recommend.PickShortsBatch(recommend.ShortsBatchRequest{
		Profile:         profile,
		After:           afterCand,
		AfterDirProfile: afterDirProfile,
		AfterDirPeers:   afterDirPeers,
		Candidates:      candidates,
		Explore:         explore,
		Exclude:         exclude,
		SoftCooldown:    session.recentTailCooldown,
		TagStats:        tagStats,
		Now:             s.shortsNow(),
		Limit:           count,
	}, rng)

	pickedIDs := make([]string, 0, len(picked))
	exploreUsed := make(map[string]struct{}, len(picked))
	for _, item := range picked {
		pickedIDs = append(pickedIDs, item.Candidate.ID)
		if item.IsExplore {
			exploreUsed[item.Candidate.ID] = struct{}{}
		}
	}

	videos, err := s.loadOrderedVisibleVideos(ctx, pickedIDs)
	if err != nil {
		return nil, nil, cursor, err
	}

	// Advance exploration cursor only past the furthest explore item actually
	// served in this batch, so unconsumed SFB1 slots remain available to the
	// next batch (fall back to the scanned cursor only when the batch ran short).
	if len(videos) < count {
		session.exploreCursor = scannedExploreCursor
	} else if len(exploreUsed) > 0 {
		for _, entry := range exploreEntries {
			if _, used := exploreUsed[entry.item.Summary.ID]; used {
				session.exploreCursor = entry.nextCursor
			}
		}
	}

	servedIDs := make([]string, 0, len(videos))
	itemCursors := make([]int, len(videos))
	for i, v := range videos {
		servedIDs = append(servedIDs, v.ID)
		itemCursors[i] = cursor + i + 1
		session.recordServed(v.ID)
	}

	nextCursor := cursor + len(videos)
	if len(videos) < count || nextCursor > rowIDs.Count {
		nextCursor = rowIDs.Count
	}

	session.recordBatch(cursor, shortsRecommendBatch{
		videoIDs:   servedIDs,
		nextCursor: nextCursor,
	})

	return videos, itemCursors, nextCursor, nil
}

type sfb1ExploreEntry struct {
	item       *catalog.RecommendationItem
	nextCursor int
}

func (s *Server) pullSFB1ExploreSlice(
	ctx context.Context,
	rowIDs *catalog.ShortsRowIDSnapshot,
	startCursor int,
	want int,
	exclude map[string]struct{},
	filter catalog.RecallUserFilter,
) ([]sfb1ExploreEntry, int, error) {
	if rowIDs == nil || rowIDs.Count == 0 || want <= 0 {
		return nil, startCursor, nil
	}
	cursor := startCursor
	if cursor >= rowIDs.Count {
		cursor = 0
	}
	out := make([]sfb1ExploreEntry, 0, want)
	seen := make(map[string]struct{}, want)
	scanned := 0

	for len(out) < want && scanned < rowIDs.Count {
		remainingInPass := rowIDs.Count - cursor
		chunkSize := min(shortsFeedLookupChunk, remainingInPass, rowIDs.Count-scanned)
		if chunkSize <= 0 {
			break
		}
		chunk := rowIDs.SliceRowIDs(cursor, cursor+chunkSize)
		byRowID, err := s.Catalog.RecommendationItemsByRowIDs(ctx, chunk, filter)
		if err != nil {
			return nil, cursor, err
		}
		for _, rowID := range chunk {
			cursor++
			scanned++
			if cursor >= rowIDs.Count {
				cursor = 0
			}
			item := byRowID[rowID]
			if item == nil || item.Summary == nil {
				continue
			}
			id := item.Summary.ID
			if _, skip := exclude[id]; skip {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, sfb1ExploreEntry{item: item, nextCursor: cursor})
			if len(out) >= want {
				break
			}
		}
	}
	return out, cursor, nil
}

func (s *Server) loadOrderedVisibleVideos(ctx context.Context, ids []string) ([]*catalog.Video, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	visible, err := s.Catalog.VisibleVideosByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*catalog.Video, len(visible))
	for _, v := range visible {
		byID[v.ID] = v
	}
	out := make([]*catalog.Video, 0, len(ids))
	for _, id := range ids {
		if v := byID[id]; v != nil {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *shortsRecommendSession) recordServed(id string) {
	if _, exists := s.servedSet[id]; exists {
		return
	}
	s.servedSet[id] = struct{}{}
	s.servedOrder = append(s.servedOrder, id)
	for len(s.servedOrder) > maxShortsRecommendServed {
		evicted := s.servedOrder[0]
		s.servedOrder = s.servedOrder[1:]
		delete(s.servedSet, evicted)
	}
}

func (s *shortsRecommendSession) recordBatch(cursor int, batch shortsRecommendBatch) {
	if _, exists := s.batches[cursor]; !exists {
		s.batchOrder = append(s.batchOrder, cursor)
	}
	s.batches[cursor] = batch
	for len(s.batchOrder) > maxShortsRecommendBatchCache {
		evicted := s.batchOrder[0]
		s.batchOrder = s.batchOrder[1:]
		delete(s.batches, evicted)
	}
}
