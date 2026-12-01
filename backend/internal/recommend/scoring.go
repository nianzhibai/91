package recommend

import (
	"math"
	"strings"
	"time"
)

const (
	// Content relevance weights shared by detail-page related scoring and
	// shorts "after" anchor continuation scoring.
	weightTagSim = 0.55
	weightAuthor = 0.25
	weightDir    = 0.12
	weightSeries = 0.08

	// QualityPriorLikes and QualityPriorTotal form a symmetric Beta(2, 2)
	// prior centered at 0.5 so videos with zero reactions stay neutral while
	// heavily disliked videos are penalized and well-liked videos get a lift.
	qualityPriorLikes = 2.0
	qualityPriorTotal = 4.0

	// FreshnessHalfLifeDays keeps recency as a gentle tie-breaker rather than
	// suppressing older catalog entries.
	freshnessHalfLifeDays = 60.0
	freshnessFloor        = 0.10
)

// ContentRelevance computes the weighted content similarity between anchor and
// cand along with its individual feature components.
func ContentRelevance(anchor, cand Candidate, stats TagStats) (total, tagScore, authorScore, dirScore, seriesScore float64) {
	tagScore = TagSimilarity(anchor.Tags, cand.Tags, stats)
	authorScore = AuthorMatch(anchor, cand)
	dirScore = DirectoryRelation(anchor, cand)
	seriesScore = SeriesMatch(anchor, cand)
	total = weightTagSim*tagScore +
		weightAuthor*authorScore +
		weightDir*dirScore +
		weightSeries*seriesScore
	return total, tagScore, authorScore, dirScore, seriesScore
}

// NormalizeTagStats builds a lowercase lookup map for TagIDF calculations.
func NormalizeTagStats(stats TagStats) TagStats {
	if len(stats.DocFreq) == 0 {
		return TagStats{TotalVideos: stats.TotalVideos}
	}
	normalized := make(map[string]int, len(stats.DocFreq))
	for label, count := range stats.DocFreq {
		key := normalizeKey(label)
		if key == "" || count <= 0 {
			continue
		}
		normalized[key] += count
	}
	return TagStats{
		TotalVideos: stats.TotalVideos,
		DocFreq:     normalized,
	}
}

// TagIDF returns a smooth inverse document frequency weight for tag. Rare tags
// receive higher weight than ubiquitous tags; missing stats fall back to 1.0.
func TagIDF(tag string, stats TagStats) float64 {
	key := normalizeKey(tag)
	if key == "" {
		return 0
	}
	if stats.TotalVideos <= 0 || len(stats.DocFreq) == 0 {
		return 1
	}
	df := stats.DocFreq[key]
	if df <= 0 {
		// Unseen / brand-new tag is treated as maximally rare within the corpus.
		df = 1
	}
	return math.Log(1.0 + float64(stats.TotalVideos)/float64(df))
}

// TagSimilarity computes IDF-weighted cosine similarity in [0, 1] between two
// tag sets. Matching multiple rare tags outranks matching a single broad tag.
func TagSimilarity(anchorTags, candidateTags []string, stats TagStats) float64 {
	a := normalizedUniqueTags(anchorTags)
	b := normalizedUniqueTags(candidateTags)
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for tag := range a {
		w := TagIDF(tag, stats)
		w2 := w * w
		normA += w2
		if _, ok := b[tag]; ok {
			dot += w2
		}
	}
	if dot == 0 {
		return 0
	}
	for tag := range b {
		w := TagIDF(tag, stats)
		normB += w * w
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

// AuthorMatch returns 1 when both videos have the same non-empty author
// (case-insensitive), else 0.
func AuthorMatch(anchor, cand Candidate) float64 {
	a := normalizeKey(anchor.Author)
	b := normalizeKey(cand.Author)
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1
	}
	return 0
}

// SeriesMatch returns 1 when two videos share a known AV series prefix.
//
// File-name stems are deliberately not compared here: SeriesMatch scores
// videos from any directory, and generic stems such as "ep", "se", "vid" or
// "第集" match unrelated files everywhere. Stems only identify a series among
// the videos of one directory (IsSeries, NextInSeries); related folders such
// as other seasons are scored by DirectoryRelation instead.
func SeriesMatch(anchor, cand Candidate) float64 {
	aPrefix := strings.ToUpper(strings.TrimSpace(anchor.SeriesPrefix))
	bPrefix := strings.ToUpper(strings.TrimSpace(cand.SeriesPrefix))
	if aPrefix != "" && bPrefix != "" && aPrefix == bPrefix {
		return 1
	}
	return 0
}

// SameParentDirectory reports whether two videos sit directly in the same
// non-empty drive directory (already represented by the detail page collection).
func SameParentDirectory(anchor, cand Candidate) bool {
	if anchor.DriveID == "" || anchor.ParentID == "" {
		return false
	}
	return anchor.DriveID == cand.DriveID && anchor.ParentID == cand.ParentID
}

// DirectoryRelation scores non-identical directory kinship on the same drive
// using the scan-root-stripped DirPath chain:
//   - 1.0 for direct sibling directories (e.g. "Anime/Season1" vs "Anime/Season2")
//   - 0.45 for directories sharing the same top-level folder under the scan root
//   - 0.0 for same parent directory (handled by collection UI) or unrelated paths.
func DirectoryRelation(anchor, cand Candidate) float64 {
	if anchor.DriveID == "" || anchor.DriveID != cand.DriveID {
		return 0
	}
	if SameParentDirectory(anchor, cand) {
		return 0
	}
	aPath := cleanDirPath(anchor.DirPath)
	bPath := cleanDirPath(cand.DirPath)
	if aPath == "" || bPath == "" || aPath == bPath {
		return 0
	}
	aParent := parentDirPath(aPath)
	bParent := parentDirPath(bPath)
	if aParent != "" && aParent == bParent {
		return 1.0
	}
	aTop := topDirSegment(aPath)
	bTop := topDirSegment(bPath)
	if aTop != "" && aTop == bTop {
		return 0.45
	}
	return 0
}

// QualityScore returns a Bayesian-smoothed like ratio in (0, 1), centered at
// 0.5 when a video has no reactions.
func QualityScore(likes, dislikes int) float64 {
	if likes < 0 {
		likes = 0
	}
	if dislikes < 0 {
		dislikes = 0
	}
	return (float64(likes) + qualityPriorLikes) / (float64(likes+dislikes) + qualityPriorTotal)
}

// FreshnessScore applies a gentle exponential decay with a positive floor so
// older catalog entries remain competitive when their content relevance is high.
func FreshnessScore(publishedAt, now time.Time) float64 {
	if publishedAt.IsZero() || now.IsZero() {
		return freshnessFloor
	}
	ageDays := now.Sub(publishedAt).Hours() / 24.0
	if ageDays <= 0 {
		return 1.0
	}
	decay := math.Exp(-math.Ln2 * ageDays / freshnessHalfLifeDays)
	if decay < freshnessFloor {
		return freshnessFloor
	}
	return decay
}

// ParentDirPath returns the directory prefix above dirPath (excluding trailing
// slash), or "" if dirPath has no parent below the scan root.
func ParentDirPath(dirPath string) string {
	return parentDirPath(cleanDirPath(dirPath))
}

func cleanDirPath(dirPath string) string {
	dirPath = strings.TrimSpace(dirPath)
	dirPath = strings.Trim(dirPath, "/")
	return dirPath
}

func parentDirPath(clean string) string {
	idx := strings.LastIndex(clean, "/")
	if idx <= 0 {
		return ""
	}
	return clean[:idx]
}

func topDirSegment(clean string) string {
	if clean == "" {
		return ""
	}
	if idx := strings.Index(clean, "/"); idx > 0 {
		return clean[:idx]
	}
	return clean
}

func normalizedUniqueTags(tags []string) map[string]struct{} {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		key := normalizeKey(tag)
		if key == "" {
			continue
		}
		out[key] = struct{}{}
	}
	return out
}

func normalizeKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
