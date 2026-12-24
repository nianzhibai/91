package api

import (
	"context"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/recommend"
	"github.com/nianzhibai/91/backend/internal/tagging"
)

const (
	relatedRareTagCount       = 2
	relatedTagRecentLimit     = 24
	relatedTagSampleLimit     = 24
	relatedAuthorLimit        = 20
	relatedSiblingDirLimit    = 16
	relatedExploreSampleLimit = 24
)

// pickRelatedVideos selects up to total related videos for a detail page using
// multi-channel indexed recall (rare tags, all tags, same author, sibling
// directory, and full-catalog rowid-sampled exploration) scored and reranked by
// internal/recommend.
func (s *Server) pickRelatedVideos(ctx context.Context, current *catalog.Video, total int) ([]*catalog.VideoSummary, error) {
	if total <= 0 || current == nil || s.Catalog == nil {
		return nil, nil
	}

	tagStats, err := s.cachedRecommendationTagStats(ctx)
	if err != nil {
		return nil, err
	}

	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	anchor := recommendCandidateFromVideo(current)

	candidates, explore, summaryByID, err := s.recallRelatedTier(ctx, anchor, tagStats, true, rng)
	if err != nil {
		return nil, err
	}
	if len(summaryByID) < total {
		pendingCandidates, pendingExplore, pendingSummaries, err := s.recallRelatedTier(ctx, anchor, tagStats, false, rng)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, pendingCandidates...)
		explore = append(explore, pendingExplore...)
		for id, summary := range pendingSummaries {
			if _, exists := summaryByID[id]; !exists {
				summaryByID[id] = summary
			}
		}
	}

	picked := recommend.PickRelated(recommend.RelatedRequest{
		Anchor:     anchor,
		Candidates: candidates,
		Explore:    explore,
		TagStats:   tagStats,
		Now:        time.Now(),
		Limit:      total,
	}, rng)

	out := make([]*catalog.VideoSummary, 0, len(picked))
	for _, item := range picked {
		if summary := summaryByID[item.Candidate.ID]; summary != nil {
			out = append(out, summary)
		}
	}
	return out, nil
}

func (s *Server) recallRelatedTier(
	ctx context.Context,
	anchor recommend.Candidate,
	tagStats recommend.TagStats,
	readyOnly bool,
	rng *rand.Rand,
) ([]recommend.Candidate, []recommend.Candidate, map[string]*catalog.VideoSummary, error) {
	exclude := []string{anchor.ID}
	candidateItems := make([]*catalog.RecommendationItem, 0, 64)
	candidateSeen := map[string]struct{}{anchor.ID: {}}

	appendCandidateItems := func(items []*catalog.RecommendationItem) {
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

	// 1) Tag recall: drop overly broad tags when narrower tags exist so a
	// ubiquitous tag cannot force full-corpus scans, query rarest tags first
	// when > relatedRareTagCount remain, then query only the remaining tags
	// (avoiding a redundant scan of the rarest tags).
	if len(anchor.Tags) > 0 {
		orderedTags := filterBroadRecallTags(sortTagsByRarity(anchor.Tags, tagStats), tagStats)
		if len(orderedTags) > relatedRareTagCount {
			rareItems, err := s.Catalog.RecallRecommendationsByTags(
				ctx,
				orderedTags[:relatedRareTagCount],
				exclude,
				readyOnly,
				relatedTagRecentLimit,
				relatedTagSampleLimit,
				rng,
				catalog.RecallUserFilter{},
			)
			if err != nil {
				return nil, nil, nil, err
			}
			appendCandidateItems(rareItems)
			orderedTags = orderedTags[relatedRareTagCount:]
		}
		if len(orderedTags) > 0 {
			tagItems, err := s.Catalog.RecallRecommendationsByTags(
				ctx,
				orderedTags,
				exclude,
				readyOnly,
				relatedTagRecentLimit,
				relatedTagSampleLimit,
				rng,
				catalog.RecallUserFilter{},
			)
			if err != nil {
				return nil, nil, nil, err
			}
			appendCandidateItems(tagItems)
		}
	}

	// 2) Author recall.
	if strings.TrimSpace(anchor.Author) != "" {
		authorItems, err := s.Catalog.RecallRecommendationsByAuthor(
			ctx,
			anchor.Author,
			exclude,
			readyOnly,
			relatedAuthorLimit,
			rng,
			catalog.RecallUserFilter{},
		)
		if err != nil {
			return nil, nil, nil, err
		}
		appendCandidateItems(authorItems)
	}

	// 3) Sibling directory recall (same drive & parent prefix, different directory).
	if parentPrefix := recommend.ParentDirPath(anchor.DirPath); parentPrefix != "" && anchor.DriveID != "" {
		siblingItems, err := s.Catalog.RecallRecommendationsBySiblingDirectory(
			ctx,
			anchor.DriveID,
			anchor.ParentID,
			parentPrefix,
			anchor.DirPath,
			exclude,
			readyOnly,
			relatedSiblingDirLimit,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		appendCandidateItems(siblingItems)
	}

	// 4) Full-catalog random exploration across rowids (reaches older back catalog).
	exploreItems, err := s.Catalog.RecallRecommendationsRandom(
		ctx,
		exclude,
		readyOnly,
		relatedExploreSampleLimit,
		rng,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	// Enrich recalled items with projected deduplication tags in one batch query.
	allToHydrate := make([]*catalog.RecommendationItem, 0, len(candidateItems)+len(exploreItems))
	allToHydrate = append(allToHydrate, candidateItems...)
	allToHydrate = append(allToHydrate, exploreItems...)
	if err := s.Catalog.HydrateRecommendationItemTags(ctx, allToHydrate); err != nil {
		return nil, nil, nil, err
	}

	summaryByID := make(map[string]*catalog.VideoSummary, len(allToHydrate))
	candidates := make([]recommend.Candidate, 0, len(candidateItems))
	for _, item := range candidateItems {
		summaryByID[item.Summary.ID] = item.Summary
		candidates = append(candidates, recommendCandidateFromItem(item))
	}

	explore := make([]recommend.Candidate, 0, len(exploreItems))
	for _, item := range exploreItems {
		if item == nil || item.Summary == nil || item.Summary.ID == "" {
			continue
		}
		if _, exists := summaryByID[item.Summary.ID]; !exists {
			summaryByID[item.Summary.ID] = item.Summary
		}
		explore = append(explore, recommendCandidateFromItem(item))
	}

	return candidates, explore, summaryByID, nil
}

// cachedRecommendationTagStats loads and caches corpus-level tag document
// frequencies together with the visible video count as one atomic snapshot in
// recommendCache, independent of the public /api/tags response cache.
func (s *Server) cachedRecommendationTagStats(ctx context.Context) (recommend.TagStats, error) {
	now := s.shortsNow()
	if cached, version, ok := s.recommendCache.getTagStats(now); ok {
		return cached, nil
	} else {
		return s.recommendCache.refreshTagStatsSingleflight(ctx, version, func(loadCtx context.Context) (recommend.TagStats, error) {
			return s.refreshRecommendationTagStats(loadCtx, version, now)
		})
	}
}

func (s *Server) refreshRecommendationTagStats(
	ctx context.Context,
	cacheVersion uint64,
	now time.Time,
) (recommend.TagStats, error) {
	stats, err := s.Catalog.ListTags(ctx)
	if err != nil {
		return recommend.TagStats{}, err
	}
	visibleTotal, err := s.Catalog.CountVisibleVideos(ctx)
	if err != nil {
		return recommend.TagStats{}, err
	}

	docFreq := make(map[string]int, len(stats))
	for _, stat := range stats {
		key := strings.ToLower(strings.TrimSpace(stat.Label))
		if key == "" || stat.Count <= 0 {
			continue
		}
		docFreq[key] = stat.Count
	}
	tagStats := recommend.TagStats{
		TotalVideos: visibleTotal,
		DocFreq:     docFreq,
	}
	s.recommendCache.setTagStatsIfVersion(tagStats, cacheVersion, now)
	return tagStats, nil
}

const (
	broadRecallMinCorpusVideos = 200
	broadRecallMaxDocShare     = 0.40
)

// filterBroadRecallTags drops tags covering more than 40% of a non-trivial
// catalog whenever at least one narrower tag is available, preventing
// ubiquitous tags from triggering large SQL scans during recall. If every tag
// is broad, the rarest one is kept so recall still has a signal.
func filterBroadRecallTags(orderedByRarity []string, stats recommend.TagStats) []string {
	if len(orderedByRarity) <= 1 || stats.TotalVideos < broadRecallMinCorpusVideos {
		return orderedByRarity
	}
	maxDF := int(float64(stats.TotalVideos) * broadRecallMaxDocShare)
	narrow := make([]string, 0, len(orderedByRarity))
	for _, tag := range orderedByRarity {
		df := stats.DocFreq[strings.ToLower(strings.TrimSpace(tag))]
		if df <= maxDF {
			narrow = append(narrow, tag)
		}
	}
	if len(narrow) > 0 {
		return narrow
	}
	return orderedByRarity[:1]
}

func sortTagsByRarity(tags []string, stats recommend.TagStats) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		trimmed := strings.TrimSpace(tag)
		key := strings.ToLower(trimmed)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	sort.SliceStable(out, func(i, j int) bool {
		dfI := stats.DocFreq[strings.ToLower(out[i])]
		dfJ := stats.DocFreq[strings.ToLower(out[j])]
		if dfI <= 0 {
			dfI = 1
		}
		if dfJ <= 0 {
			dfJ = 1
		}
		return dfI < dfJ
	})
	return out
}

func recommendCandidateFromVideo(v *catalog.Video) recommend.Candidate {
	if v == nil {
		return recommend.Candidate{}
	}
	return recommend.Candidate{
		ID:             v.ID,
		Title:          v.Title,
		FileName:       v.FileName,
		Author:         v.Author,
		DriveID:        v.DriveID,
		ParentID:       v.ParentID,
		DirPath:        v.DirPath,
		Tags:           append([]string(nil), v.Tags...),
		SeriesPrefix:   seriesPrefixFor(v.FileName, v.Title),
		ThumbnailReady: strings.TrimSpace(v.ThumbnailURL) != "",
		Likes:          v.Likes,
		Dislikes:       v.Dislikes,
		Views:          v.Views,
		PublishedAt:    v.PublishedAt,
		CreatedAt:      v.CreatedAt,
	}
}

func recommendCandidateFromItem(item *catalog.RecommendationItem) recommend.Candidate {
	if item == nil || item.Summary == nil {
		return recommend.Candidate{}
	}
	s := item.Summary
	return recommend.Candidate{
		ID:             s.ID,
		Title:          s.Title,
		FileName:       item.FileName,
		Author:         s.Author,
		DriveID:        item.DriveID,
		ParentID:       item.ParentID,
		DirPath:        item.DirPath,
		Tags:           append([]string(nil), item.Tags...),
		SeriesPrefix:   seriesPrefixFor(item.FileName, s.Title),
		ThumbnailReady: strings.TrimSpace(s.ThumbnailURL) != "",
		Likes:          s.Likes,
		Dislikes:       s.Dislikes,
		Views:          s.Views,
		PublishedAt:    s.PublishedAt,
		CreatedAt:      item.CreatedAt,
	}
}

func seriesPrefixFor(fileName, title string) string {
	if prefix := tagging.SeriesInText(fileName); prefix != "" {
		return prefix
	}
	return tagging.SeriesInText(title)
}
