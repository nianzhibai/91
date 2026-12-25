package recommend

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nianzhibai/91/backend/internal/natural"
)

const (
	// SemanticDirectoryThreshold is the minimum fraction of tagged videos in a
	// directory that must share its dominant tag to treat the directory as
	// thematic rather than a mixed download folder.
	SemanticDirectoryThreshold = 0.40
	// MinSeriesCount is the minimum number of videos sharing a stripped file-name
	// stem within one directory before treating that directory as an ordered series.
	MinSeriesCount = 3
)

// ClassifyDirectory decides whether a directory is thematic based on the
// fraction of tagged videos covered by its dominant tag (maxCount / taggedVideos).
// Using taggedVideos instead of sum(tagCounts) prevents cohesive multi-tag
// folders (e.g. a series where every episode shares 3+ tags) from being
// misclassified as mixed download folders. Directories with no tags at all are
// trusted as semantic by default so curated untagged folders still group well.
func ClassifyDirectory(tagCounts map[string]int, taggedVideos int) DirProfile {
	totalAssignments := 0
	maxCount := 0
	for _, count := range tagCounts {
		if count <= 0 {
			continue
		}
		totalAssignments += count
		if count > maxCount {
			maxCount = count
		}
	}
	if maxCount == 0 {
		return DirProfile{Semantic: true, TopShare: 1}
	}
	denom := taggedVideos
	if denom <= 0 {
		denom = totalAssignments
	} else if denom < maxCount {
		denom = maxCount
	}
	share := float64(maxCount) / float64(denom)
	return DirProfile{
		Semantic: share >= SemanticDirectoryThreshold,
		TopShare: share,
	}
}

// SeriesStem strips the file extension, digits, and separators from fileName
// (falling back to title) to identify episodes that belong to the same series.
// Stems shorter than 2 runes are discarded as too generic.
func SeriesStem(fileName, title string) string {
	raw := strings.TrimSpace(fileName)
	if raw != "" {
		if ext := filepath.Ext(raw); ext != "" && len(ext) <= 6 {
			raw = strings.TrimSuffix(raw, ext)
		}
	} else {
		raw = strings.TrimSpace(title)
	}
	if raw == "" {
		return ""
	}
	var stackBuf [64]byte
	buf := stackBuf[:0]
	if len(raw) > len(stackBuf) {
		buf = make([]byte, 0, len(raw))
	}
	runeCount := 0
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < utf8.RuneSelf {
			switch {
			case b >= 'a' && b <= 'z':
				buf = append(buf, b)
				runeCount++
			case b >= 'A' && b <= 'Z':
				buf = append(buf, b+('a'-'A'))
				runeCount++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		i += size
		r = unicode.ToLower(r)
		if unicode.IsDigit(r) {
			continue
		}
		if unicode.IsLetter(r) {
			buf = utf8.AppendRune(buf, r)
			runeCount++
		}
	}
	if runeCount < 2 {
		return ""
	}
	return string(buf)
}

// IsSeries reports whether items from one directory contain at least
// MinSeriesCount entries sharing the same normalized series stem.
func IsSeries(items []Candidate) bool {
	if len(items) < MinSeriesCount {
		return false
	}
	counts := make(map[string]int, len(items))
	for _, item := range items {
		stem := SeriesStem(item.FileName, item.Title)
		if stem == "" {
			continue
		}
		counts[stem]++
		if counts[stem] >= MinSeriesCount {
			return true
		}
	}
	return false
}

// NextInSeries orders peers (together with anchor) in natural episode order
// and returns up to count subsequent items after anchor, wrapping around to the
// start of the series when reaching the end. Excluded IDs and anchor itself are
// skipped.
func NextInSeries(anchor Candidate, peers []Candidate, exclude map[string]struct{}, count int) []Candidate {
	if count <= 0 || len(peers) == 0 {
		return nil
	}
	type keyed struct {
		cand Candidate
		key  natural.Key
	}
	all := make([]keyed, 0, len(peers)+1)
	seen := make(map[string]struct{}, len(peers)+1)
	if anchor.ID != "" {
		seen[anchor.ID] = struct{}{}
		all = append(all, keyed{
			cand: anchor,
			key:  natural.NewKey(anchor.FileName, anchor.Title, anchor.ID, anchor.CreatedAt),
		})
	}
	for _, peer := range peers {
		if peer.ID == "" {
			continue
		}
		if _, dup := seen[peer.ID]; dup {
			continue
		}
		seen[peer.ID] = struct{}{}
		all = append(all, keyed{
			cand: peer,
			key:  natural.NewKey(peer.FileName, peer.Title, peer.ID, peer.CreatedAt),
		})
	}
	if len(all) <= 1 {
		return nil
	}
	slices.SortFunc(all, func(a, b keyed) int {
		return a.key.Compare(b.key)
	})

	anchorIdx := -1
	for i, item := range all {
		if item.cand.ID == anchor.ID {
			anchorIdx = i
			break
		}
	}
	start := 0
	if anchorIdx >= 0 {
		start = (anchorIdx + 1) % len(all)
	}

	out := make([]Candidate, 0, count)
	for step := 0; step < len(all) && len(out) < count; step++ {
		idx := (start + step) % len(all)
		cand := all[idx].cand
		if cand.ID == anchor.ID {
			continue
		}
		if exclude != nil {
			if _, skip := exclude[cand.ID]; skip {
				continue
			}
		}
		out = append(out, cand)
	}
	return out
}
