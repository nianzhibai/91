package recommend

import (
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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
	if stats.normalized {
		return stats
	}
	if len(stats.DocFreq) == 0 {
		return TagStats{TotalVideos: stats.TotalVideos, normalized: true}
	}
	alreadyNormalized := true
	for label, count := range stats.DocFreq {
		if count <= 0 || !isNormalizedKey(label) {
			alreadyNormalized = false
			break
		}
	}
	if alreadyNormalized {
		return TagStats{
			TotalVideos: stats.TotalVideos,
			DocFreq:     stats.DocFreq,
			normalized:  true,
		}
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
		normalized:  true,
	}
}

func tagIDFNormalized(key string, stats TagStats) float64 {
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

// TagIDF returns a smooth inverse document frequency weight for tag. Rare tags
// receive higher weight than ubiquitous tags; missing stats fall back to 1.0.
func TagIDF(tag string, stats TagStats) float64 {
	key := normalizeKey(tag)
	if key == "" {
		return 0
	}
	return tagIDFNormalized(key, stats)
}

// TagSimilarity computes IDF-weighted cosine similarity in [0, 1] between two
// tag sets. Matching multiple rare tags outranks matching a single broad tag.
func TagSimilarity(anchorTags, candidateTags []string, stats TagStats) float64 {
	if len(anchorTags) == 0 || len(candidateTags) == 0 {
		return 0
	}
	if len(anchorTags) <= 8 && len(candidateTags) <= 8 {
		var aBuf, bBuf [8]string
		aKeys := appendUniqueNormalizedTags(aBuf[:0], anchorTags)
		if len(aKeys) == 0 {
			return 0
		}
		bKeys := appendUniqueNormalizedTags(bBuf[:0], candidateTags)
		if len(bKeys) == 0 {
			return 0
		}
		var dot, normA, normB float64
		var bMatched [8]bool
		for _, ta := range aKeys {
			hit := -1
			for bi, tb := range bKeys {
				if ta == tb {
					hit = bi
					break
				}
			}
			w := tagIDFNormalized(ta, stats)
			w2 := w * w
			normA += w2
			if hit >= 0 {
				dot += w2
				normB += w2
				bMatched[hit] = true
			}
		}
		if dot == 0 || normA == 0 {
			return 0
		}
		for bi, tb := range bKeys {
			if bMatched[bi] {
				continue
			}
			w := tagIDFNormalized(tb, stats)
			normB += w * w
		}
		if normB == 0 {
			return 0
		}
		return dot / (math.Sqrt(normA) * math.Sqrt(normB))
	}
	a := normalizedUniqueTags(anchorTags)
	b := normalizedUniqueTags(candidateTags)
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for tag := range a {
		w := tagIDFNormalized(tag, stats)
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
		w := tagIDFNormalized(tag, stats)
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
	if equalLowerNonEmpty(anchor.Author, cand.Author) {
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
	if equalUpperNonEmpty(anchor.SeriesPrefix, cand.SeriesPrefix) {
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

type dirKey struct {
	driveID  string
	parentID string
}

func makeDirKey(cand Candidate) dirKey {
	if cand.DriveID == "" || cand.ParentID == "" {
		return dirKey{}
	}
	return dirKey{driveID: cand.DriveID, parentID: cand.ParentID}
}

func (k dirKey) valid() bool {
	return k.driveID != ""
}

type anchorTagWeight struct {
	key string
	w2  float64
}

// anchorContext precomputes all anchor-side normalized keys, directory
// components, and tag IDF weights once per request.
type anchorContext struct {
	driveID     string
	parentID    string
	authorKey   string
	authorASCII bool
	seriesUpper string
	seriesASCII bool
	cleanDir    string
	parentDir   string
	topDir      string
	tags        []anchorTagWeight
	tagMap      map[string]float64
	sqrtNormA   float64
	stats       TagStats
}

func newAnchorContext(anchor Candidate, stats TagStats) anchorContext {
	authorKey := normalizeKey(anchor.Author)
	seriesUpper := normalizeUpper(anchor.SeriesPrefix)
	cleanDir := cleanDirPath(anchor.DirPath)
	ctx := anchorContext{
		driveID:     anchor.DriveID,
		parentID:    anchor.ParentID,
		authorKey:   authorKey,
		authorASCII: isASCII(authorKey),
		seriesUpper: seriesUpper,
		seriesASCII: isASCII(seriesUpper),
		cleanDir:    cleanDir,
		parentDir:   parentDirPath(cleanDir),
		topDir:      topDirSegment(cleanDir),
		stats:       stats,
	}
	if len(anchor.Tags) > 0 {
		var normA float64
		if len(anchor.Tags) <= 8 {
			var buf [8]string
			uniq := appendUniqueNormalizedTags(buf[:0], anchor.Tags)
			if len(uniq) > 0 {
				ctx.tags = make([]anchorTagWeight, len(uniq))
				for i, key := range uniq {
					w := tagIDFNormalized(key, stats)
					w2 := w * w
					ctx.tags[i] = anchorTagWeight{key: key, w2: w2}
					normA += w2
				}
			}
		} else {
			uniq := normalizedUniqueTags(anchor.Tags)
			if len(uniq) > 0 {
				ctx.tagMap = make(map[string]float64, len(uniq))
				for key := range uniq {
					w := tagIDFNormalized(key, stats)
					w2 := w * w
					ctx.tagMap[key] = w2
					normA += w2
				}
			}
		}
		if normA > 0 {
			ctx.sqrtNormA = math.Sqrt(normA)
		}
	}
	return ctx
}

func (c *anchorContext) sameParent(cand Candidate) bool {
	return c.driveID != "" && c.parentID != "" && c.driveID == cand.DriveID && c.parentID == cand.ParentID
}

func (c *anchorContext) lookupAnchorTagW2(key string) (float64, bool) {
	if c.tagMap != nil {
		w2, ok := c.tagMap[key]
		return w2, ok
	}
	for i := range c.tags {
		if c.tags[i].key == key {
			return c.tags[i].w2, true
		}
	}
	return 0, false
}

func (c *anchorContext) tagSimilarity(candTags []string) float64 {
	if c.sqrtNormA == 0 || len(candTags) == 0 {
		return 0
	}
	if len(candTags) <= 8 {
		var keys [8]string
		var matchedW2 [8]float64
		n := 0
		var dot float64
		for _, raw := range candTags {
			key := normalizeKey(raw)
			if key == "" {
				continue
			}
			dup := false
			for i := 0; i < n; i++ {
				if keys[i] == key {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			keys[n] = key
			if w2, ok := c.lookupAnchorTagW2(key); ok {
				dot += w2
				matchedW2[n] = w2
			} else {
				matchedW2[n] = -1
			}
			n++
		}
		if dot == 0 {
			return 0
		}
		var normB float64
		for i := 0; i < n; i++ {
			if matchedW2[i] >= 0 {
				normB += matchedW2[i]
			} else {
				w := tagIDFNormalized(keys[i], c.stats)
				normB += w * w
			}
		}
		if normB == 0 {
			return 0
		}
		return dot / (c.sqrtNormA * math.Sqrt(normB))
	}

	b := normalizedUniqueTags(candTags)
	if len(b) == 0 {
		return 0
	}
	var dot float64
	if c.tagMap != nil {
		for tag := range b {
			if w2, ok := c.tagMap[tag]; ok {
				dot += w2
			}
		}
	} else {
		for i := range c.tags {
			if _, ok := b[c.tags[i].key]; ok {
				dot += c.tags[i].w2
			}
		}
	}
	if dot == 0 {
		return 0
	}
	var normB float64
	for tag := range b {
		w := tagIDFNormalized(tag, c.stats)
		normB += w * w
	}
	if normB == 0 {
		return 0
	}
	return dot / (c.sqrtNormA * math.Sqrt(normB))
}

func (c *anchorContext) directoryRelation(cand Candidate) float64 {
	if c.driveID == "" || c.driveID != cand.DriveID || c.cleanDir == "" {
		return 0
	}
	if c.parentID != "" && c.parentID == cand.ParentID {
		return 0
	}
	bPath := cleanDirPath(cand.DirPath)
	if bPath == "" || bPath == c.cleanDir {
		return 0
	}
	if c.parentDir != "" && c.parentDir == parentDirPath(bPath) {
		return 1.0
	}
	if c.topDir != "" && c.topDir == topDirSegment(bPath) {
		return 0.45
	}
	return 0
}

func (c *anchorContext) contentRelevance(cand Candidate) (total, tagScore, authorScore, dirScore, seriesScore float64) {
	tagScore = c.tagSimilarity(cand.Tags)
	if c.authorKey != "" && equalLowerNormalized(c.authorKey, c.authorASCII, cand.Author) {
		authorScore = 1
	}
	dirScore = c.directoryRelation(cand)
	if c.seriesUpper != "" && equalUpperNormalized(c.seriesUpper, c.seriesASCII, cand.SeriesPrefix) {
		seriesScore = 1
	}
	total = weightTagSim*tagScore +
		weightAuthor*authorScore +
		weightDir*dirScore +
		weightSeries*seriesScore
	return total, tagScore, authorScore, dirScore, seriesScore
}

func trimSpaceFast(s string) string {
	n := len(s)
	if n == 0 {
		return ""
	}
	if s[0] > ' ' && s[0] < utf8.RuneSelf && s[n-1] > ' ' && s[n-1] < utf8.RuneSelf {
		return s
	}
	return strings.TrimSpace(s)
}

func cleanDirPath(dirPath string) string {
	dirPath = trimSpaceFast(dirPath)
	if len(dirPath) > 0 && (dirPath[0] == '/' || dirPath[len(dirPath)-1] == '/') {
		dirPath = strings.Trim(dirPath, "/")
	}
	return dirPath
}

func parentDirPath(clean string) string {
	idx := strings.LastIndexByte(clean, '/')
	if idx <= 0 {
		return ""
	}
	return clean[:idx]
}

func topDirSegment(clean string) string {
	if clean == "" {
		return ""
	}
	if idx := strings.IndexByte(clean, '/'); idx > 0 {
		return clean[:idx]
	}
	return clean
}

func appendUniqueNormalizedTags(dst []string, tags []string) []string {
	for _, raw := range tags {
		key := normalizeKey(raw)
		if key == "" {
			continue
		}
		dup := false
		for _, existing := range dst {
			if existing == key {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, key)
		}
	}
	return dst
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

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// isNormalizedKey reports whether s is non-empty and already equal to
// strings.ToLower(strings.TrimSpace(s)) without allocating.
func isNormalizedKey(s string) bool {
	if len(s) == 0 {
		return false
	}
	first := s[0]
	last := s[len(s)-1]
	if first <= ' ' || last <= ' ' {
		return false
	}
	if first >= utf8.RuneSelf {
		r, _ := utf8.DecodeRuneInString(s)
		if unicode.IsSpace(r) {
			return false
		}
	}
	if last >= utf8.RuneSelf {
		r, _ := utf8.DecodeLastRuneInString(s)
		if unicode.IsSpace(r) {
			return false
		}
	}
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.ToLower(r) != r {
			return false
		}
		i += size
	}
	return true
}

func normalizeKey(value string) string {
	value = trimSpaceFast(value)
	if value == "" {
		return ""
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= utf8.RuneSelf || uint8(b-'A') <= 25 {
			return strings.ToLower(value)
		}
	}
	return value
}

func normalizeUpper(value string) string {
	value = trimSpaceFast(value)
	if value == "" {
		return ""
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= utf8.RuneSelf || uint8(b-'a') <= 25 {
			return strings.ToUpper(value)
		}
	}
	return value
}

func equalLowerNormalized(normA string, normASCII bool, rawB string) bool {
	b := trimSpaceFast(rawB)
	if b == "" {
		return false
	}
	if normASCII {
		if len(normA) != len(b) {
			if isASCII(b) {
				return false
			}
			return normA == strings.ToLower(b)
		}
		for i := 0; i < len(b); i++ {
			c := b[i]
			if c >= utf8.RuneSelf {
				return normA == strings.ToLower(b)
			}
			if uint8(c-'A') <= 25 {
				c += 'a' - 'A'
			}
			if c != normA[i] {
				return false
			}
		}
		return true
	}
	return normA == strings.ToLower(b)
}

func equalUpperNormalized(upperA string, upperASCII bool, rawB string) bool {
	b := trimSpaceFast(rawB)
	if b == "" {
		return false
	}
	if upperASCII {
		if len(upperA) != len(b) {
			if isASCII(b) {
				return false
			}
			return upperA == strings.ToUpper(b)
		}
		for i := 0; i < len(b); i++ {
			c := b[i]
			if c >= utf8.RuneSelf {
				return upperA == strings.ToUpper(b)
			}
			if uint8(c-'a') <= 25 {
				c -= 'a' - 'A'
			}
			if c != upperA[i] {
				return false
			}
		}
		return true
	}
	return upperA == strings.ToUpper(b)
}

func equalLowerNonEmpty(rawA, rawB string) bool {
	a := trimSpaceFast(rawA)
	b := trimSpaceFast(rawB)
	if a == "" || b == "" {
		return false
	}
	if len(a) != len(b) {
		if isASCII(a) && isASCII(b) {
			return false
		}
		return strings.ToLower(a) == strings.ToLower(b)
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return strings.ToLower(a) == strings.ToLower(b)
		}
		if uint8(ca-'A') <= 25 {
			ca += 'a' - 'A'
		}
		if uint8(cb-'A') <= 25 {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func equalUpperNonEmpty(rawA, rawB string) bool {
	a := trimSpaceFast(rawA)
	b := trimSpaceFast(rawB)
	if a == "" || b == "" {
		return false
	}
	if len(a) != len(b) {
		if isASCII(a) && isASCII(b) {
			return false
		}
		return strings.ToUpper(a) == strings.ToUpper(b)
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return strings.ToUpper(a) == strings.ToUpper(b)
		}
		if uint8(ca-'a') <= 25 {
			ca -= 'a' - 'A'
		}
		if uint8(cb-'a') <= 25 {
			cb -= 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
