package tagging

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// 番号（AV code）识别。AV 默认只匹配内置车牌前缀；管理员可以通过
// AV 标签的前缀列表增删匹配用的车牌。
var (
	knownAVSeriesPrefixes = []string{
		"SSNI", "SSIS", "SNIS", "SOE", "IPX", "IPZ", "IPTD",
		"ABP", "ABW", "ONEZ", "MIDE", "MIDV", "MIAA", "MIMK",
		"ATID", "SHKD", "RBD", "FSDSS", "STAR", "MUD", "HND",
		"HMN", "WANZ", "CREAM", "VAGU", "JUL", "JUQ", "JUR",
		"OBA", "NKK", "JUFE", "FC2PPV", "SIRO", "300MIUM",
		"259LUXU", "CAWD", "SABA", "ZIZ", "PPPD", "EBOD",
		"EBWH", "BOBB", "CJOD", "PRED", "VEC", "IBW", "LBJ",
		"IMPA", "DDK", "MVG", "HUNT", "NTRD", "SDDE", "DASS",
		"MKMP", "BF", "BFDM",
	}
	defaultAVCodeMatcher    = NewAVCodeMatcher(knownAVSeriesPrefixes)
	subtitleTailCodePattern = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])([A-Z][A-Z0-9]{1,15})[-_ ]?(\d{2,8})$`)
)

var subtitleCodeNoisePrefixes = map[string]struct{}{
	"EP": {}, "FHD": {}, "HD": {}, "IMG": {}, "MOV": {}, "SAMPLE": {}, "VIDEO": {},
}

// avCharClass maps ASCII bytes to trie alphabet indices:
// 0..25 = A-Z/a-z, 26..35 = 0-9, 36 = separator ('-', '_', ' '), -1 = invalid.
var avCharClass = func() [256]int8 {
	var table [256]int8
	for i := range table {
		table[i] = -1
	}
	for b := 'A'; b <= 'Z'; b++ {
		table[b] = int8(b - 'A')
	}
	for b := 'a'; b <= 'z'; b++ {
		table[b] = int8(b - 'a')
	}
	for b := '0'; b <= '9'; b++ {
		table[b] = int8(26 + (b - '0'))
	}
	table['-'] = 36
	table['_'] = 36
	table[' '] = 36
	return table
}()

type avTrieNode struct {
	children  [37]int32
	prefixIdx int32 // index into sortedPrefixes, or -1
}

// AVCodeMatcher matches AV codes for one explicit prefix set.
type AVCodeMatcher struct {
	prefixes        []string
	sortedPrefixes  []string
	nodes           []avTrieNode
	firstByte       [256]int32
	hasDigitOverlap bool
}

// DefaultAVCodePrefixes returns the built-in AV code prefix list.
func DefaultAVCodePrefixes() []string {
	return append([]string(nil), knownAVSeriesPrefixes...)
}

// NormalizeAVCodePrefix converts a user-entered prefix to the canonical form.
func NormalizeAVCodePrefix(prefix string) string {
	prefix = strings.ToUpper(strings.TrimSpace(prefix))
	if prefix == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || unicode.IsSpace(r):
			continue
		default:
			return ""
		}
	}
	out := b.String()
	if len(out) < 2 || len(out) > 16 {
		return ""
	}
	return out
}

// CleanAVCodePrefixes normalizes, de-duplicates, and preserves input order.
func CleanAVCodePrefixes(prefixes []string) []string {
	out := make([]string, 0, len(prefixes))
	seen := map[string]struct{}{}
	for _, prefix := range prefixes {
		prefix = NormalizeAVCodePrefix(prefix)
		if prefix == "" {
			continue
		}
		if _, ok := seen[prefix]; ok {
			continue
		}
		seen[prefix] = struct{}{}
		out = append(out, prefix)
	}
	return out
}

func NewAVCodeMatcher(prefixes []string) *AVCodeMatcher {
	prefixes = CleanAVCodePrefixes(prefixes)
	m := &AVCodeMatcher{prefixes: prefixes}
	if len(prefixes) == 0 {
		return m
	}
	sorted := make([]string, len(prefixes))
	copy(sorted, prefixes)
	sort.Slice(sorted, func(i, j int) bool {
		if len(sorted[i]) == len(sorted[j]) {
			return sorted[i] < sorted[j]
		}
		return len(sorted[i]) > len(sorted[j])
	})
	m.sortedPrefixes = sorted

	for i, longer := range sorted {
		for j := i + 1; j < len(sorted); j++ {
			shorter := sorted[j]
			if len(longer) > len(shorter) && strings.HasPrefix(longer, shorter) {
				next := longer[len(shorter)]
				if next >= '0' && next <= '9' {
					m.hasDigitOverlap = true
					break
				}
			}
		}
		if m.hasDigitOverlap {
			break
		}
	}

	nodes := make([]avTrieNode, 1, len(sorted)*3+1)
	nodes[0].prefixIdx = -1
	insertPath := func(path string, prefixIdx int32) {
		cur := int32(0)
		for i := 0; i < len(path); i++ {
			cls := avCharClass[path[i]]
			next := nodes[cur].children[cls]
			if next == 0 {
				next = int32(len(nodes))
				nodes = append(nodes, avTrieNode{prefixIdx: -1})
				nodes[cur].children[cls] = next
			}
			cur = next
		}
		if nodes[cur].prefixIdx < 0 {
			nodes[cur].prefixIdx = prefixIdx
		}
	}

	for idx, prefix := range sorted {
		insertPath(prefix, int32(idx))
		if prefix == "FC2PPV" {
			insertPath("FC2-PPV", int32(idx))
		}
	}
	m.nodes = nodes
	for b := 0; b < 256; b++ {
		cls := avCharClass[b]
		if cls >= 0 && cls < 36 {
			m.firstByte[b] = nodes[0].children[cls]
		}
	}
	return m
}

func (m *AVCodeMatcher) Prefixes() []string {
	if m == nil {
		return nil
	}
	return append([]string(nil), m.prefixes...)
}

func (m *AVCodeMatcher) IsCode(label string) bool {
	if m == nil || len(m.nodes) == 0 {
		return false
	}
	_, ok := m.matchExactCode(strings.TrimSpace(label))
	return ok
}

func (m *AVCodeMatcher) Contains(text string) bool {
	if m == nil || len(m.nodes) == 0 {
		return false
	}
	code, _ := m.findWithSeries(text)
	return code != ""
}

func (m *AVCodeMatcher) Find(text string) string {
	if m == nil || len(m.nodes) == 0 {
		return ""
	}
	code, _ := m.findWithSeries(text)
	return code
}

func (m *AVCodeMatcher) SeriesOf(code string) string {
	if m == nil || len(m.nodes) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(code)
	pIdx, ok := m.matchExactCode(trimmed)
	if !ok {
		return ""
	}
	if m.hasDigitOverlap {
		return m.seriesOfNormalized(trimmed)
	}
	return m.sortedPrefixes[pIdx]
}

type avTrieHit struct {
	endPos    int
	prefixIdx int32
}

// matchExactCode matches an already-trimmed standalone code against
// ^<prefix>[-_ ]?\d{2,8}(?:[-_ ]?[A-Z0-9]{1,4}){0,2}$ (case-insensitive).
func (m *AVCodeMatcher) matchExactCode(s string) (int32, bool) {
	if len(s) < 4 {
		return -1, false
	}
	node := m.firstByte[s[0]]
	if node == 0 {
		return -1, false
	}
	nodes := m.nodes
	var hits [16]avTrieHit
	nHits := 0
	if p := nodes[node].prefixIdx; p >= 0 {
		hits[nHits] = avTrieHit{endPos: 1, prefixIdx: p}
		nHits++
	}
	for j := 1; j < len(s); j++ {
		cls := avCharClass[s[j]]
		if cls < 0 {
			break
		}
		next := nodes[node].children[cls]
		if next == 0 {
			break
		}
		node = next
		if p := nodes[node].prefixIdx; p >= 0 && nHits < len(hits) {
			hits[nHits] = avTrieHit{endPos: j + 1, prefixIdx: p}
			nHits++
		}
	}
	for h := nHits - 1; h >= 0; h-- {
		if matchAVSuffix(s, hits[h].endPos, true) >= 0 {
			return hits[h].prefixIdx, true
		}
	}
	return -1, false
}

// findWithSeries locates the first AV code in text and returns both the raw
// matched substring and its canonical uppercase series prefix in a single pass.
func (m *AVCodeMatcher) findWithSeries(text string) (string, string) {
	if m == nil || len(m.nodes) == 0 || len(text) < 4 {
		return "", ""
	}
	nodes := m.nodes
	firstByte := &m.firstByte
	n := len(text)
	atBoundary := true
	for i := 0; i < n; i++ {
		b := text[i]
		if atBoundary {
			if node := firstByte[b]; node != 0 {
				var hits [16]avTrieHit
				nHits := 0
				if p := nodes[node].prefixIdx; p >= 0 {
					hits[nHits] = avTrieHit{endPos: i + 1, prefixIdx: p}
					nHits++
				}
				for j := i + 1; j < n; j++ {
					cls := avCharClass[text[j]]
					if cls < 0 {
						break
					}
					next := nodes[node].children[cls]
					if next == 0 {
						break
					}
					node = next
					if p := nodes[node].prefixIdx; p >= 0 && nHits < len(hits) {
						hits[nHits] = avTrieHit{endPos: j + 1, prefixIdx: p}
						nHits++
					}
				}
				for h := nHits - 1; h >= 0; h-- {
					if mEnd := matchAVSuffix(text, hits[h].endPos, false); mEnd >= 0 {
						code := text[i:mEnd]
						if m.hasDigitOverlap {
							return code, m.seriesOfNormalized(code)
						}
						return code, m.sortedPrefixes[hits[h].prefixIdx]
					}
				}
			}
		}
		atBoundary = !isASCIIAlnum(b)
	}
	return "", ""
}

func matchAVSuffix(s string, pos int, anchorEnd bool) int {
	n := len(s)
	p := pos
	if p < n && isAVSep(s[p]) {
		p++
	}
	dStart := p
	dLimit := dStart + 8
	if dLimit > n {
		dLimit = n
	}
	for p < dLimit && s[p] >= '0' && s[p] <= '9' {
		p++
	}
	if p-dStart < 2 {
		return -1
	}
	return matchAVTailGroups(s, p, 2, anchorEnd)
}

func matchAVTailGroups(s string, p int, groupsLeft int, anchorEnd bool) int {
	if groupsLeft > 0 && p < len(s) {
		g := p
		if isAVSep(s[g]) {
			g++
		}
		aStart := g
		aLimit := aStart + 4
		if aLimit > len(s) {
			aLimit = len(s)
		}
		for g < aLimit && isASCIIAlnum(s[g]) {
			g++
		}
		if g > aStart {
			if end := matchAVTailGroups(s, g, groupsLeft-1, anchorEnd); end >= 0 {
				return end
			}
		}
	}
	if anchorEnd {
		if p == len(s) {
			return p
		}
		return -1
	}
	if p == len(s) || !isASCIIAlnum(s[p]) {
		return p
	}
	return -1
}

func isAVSep(b byte) bool {
	return b == '-' || b == '_' || b == ' '
}

var avAlnumTable = func() [256]bool {
	var table [256]bool
	for b := 'A'; b <= 'Z'; b++ {
		table[b] = true
	}
	for b := 'a'; b <= 'z'; b++ {
		table[b] = true
	}
	for b := '0'; b <= '9'; b++ {
		table[b] = true
	}
	return table
}()

func isASCIIAlnum(b byte) bool {
	return avAlnumTable[b]
}

func (m *AVCodeMatcher) seriesOfNormalized(trimmed string) string {
	var buf [64]byte
	norm := normalizeCodeForPrefixMatchBuf(trimmed, buf[:0])
	for _, prefix := range m.sortedPrefixes {
		if prefix == "FC2PPV" {
			if hasSeriesPrefixBytes(norm, "FC2PPV") || hasSeriesPrefixBytes(norm, "FC2-PPV") {
				return prefix
			}
			continue
		}
		if hasSeriesPrefixBytes(norm, prefix) {
			return prefix
		}
	}
	return ""
}

// IsAVCode 判断一个独立字符串是否是内置车牌番号。
func IsAVCode(label string) bool {
	return defaultAVCodeMatcher.IsCode(label)
}

// ContainsAVCode 判断文本中是否出现内置车牌番号。
func ContainsAVCode(text string) bool {
	return defaultAVCodeMatcher.Contains(text)
}

// FindAVCode 返回文本中出现的第一个内置车牌番号（原样片段），没有则返回空串。
func FindAVCode(text string) string {
	return defaultAVCodeMatcher.Find(text)
}

// FindSubtitleAVCode returns a canonical code suitable for a subtitle search.
// It prefers the conservative built-in matcher, then accepts a generic code
// only when it appears at the end of a file name. The tail restriction keeps
// dates, resolutions and unrelated numbers in long titles out of lookups.
func FindSubtitleAVCode(text string) string {
	if code, series := defaultAVCodeMatcher.findWithSeries(text); code != "" {
		return canonicalSubtitleAVCode(code, series)
	}
	base := strings.TrimSpace(text)
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	matches := subtitleTailCodePattern.FindStringSubmatch(strings.TrimSpace(base))
	if len(matches) != 3 {
		return ""
	}
	prefix := strings.ToUpper(matches[1])
	if _, noisy := subtitleCodeNoisePrefixes[prefix]; noisy {
		return ""
	}
	number := matches[2]
	if len(number) == 4 && (strings.HasPrefix(number, "19") || strings.HasPrefix(number, "20")) {
		return ""
	}
	return prefix + "-" + number
}

func canonicalSubtitleAVCode(code, series string) string {
	code = strings.TrimSpace(code)
	var compactBuf [64]byte
	compact := compactBuf[:0]
	for i := 0; i < len(code); i++ {
		b := code[i]
		if isAVSep(b) {
			continue
		}
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		compact = append(compact, b)
	}
	var prefixBuf [32]byte
	prefix := prefixBuf[:0]
	for i := 0; i < len(series); i++ {
		b := series[i]
		if isAVSep(b) {
			continue
		}
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		prefix = append(prefix, b)
	}
	if len(prefix) > 0 && len(compact) > len(prefix) && hasBytePrefix(compact, prefix) {
		var outBuf [64]byte
		out := append(outBuf[:0], prefix...)
		out = append(out, '-')
		out = append(out, compact[len(prefix):]...)
		return string(out)
	}
	var fallbackBuf [64]byte
	fb := fallbackBuf[:0]
	for i := 0; i < len(code); i++ {
		b := code[i]
		if b == '_' || b == ' ' {
			b = '-'
		} else if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		fb = append(fb, b)
	}
	start, end := 0, len(fb)
	for start < end && fb[start] == '-' {
		start++
	}
	for end > start && fb[end-1] == '-' {
		end--
	}
	return string(fb[start:end])
}

func hasBytePrefix(s, prefix []byte) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := range prefix {
		if s[i] != prefix[i] {
			return false
		}
	}
	return true
}

// SeriesOf 从一个内置车牌番号中提取"车牌前缀"（系列名），统一为大写。
func SeriesOf(code string) string {
	return defaultAVCodeMatcher.SeriesOf(code)
}

// SeriesInText 提取文本中第一个内置车牌番号的系列前缀。
func SeriesInText(text string) string {
	_, series := defaultAVCodeMatcher.findWithSeries(text)
	return series
}

func normalizeCodeForPrefixMatchBuf(trimmed string, dst []byte) []byte {
	prevDash := false
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b == '_' || b == ' ' || b == '-' {
			if !prevDash {
				dst = append(dst, '-')
				prevDash = true
			}
			continue
		}
		prevDash = false
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		dst = append(dst, b)
	}
	return dst
}

func hasSeriesPrefixBytes(code []byte, prefix string) bool {
	if len(code) <= len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if code[i] != prefix[i] {
			return false
		}
	}
	next := code[len(prefix)]
	return next == '-' || (next >= '0' && next <= '9')
}
