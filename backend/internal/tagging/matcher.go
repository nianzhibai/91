package tagging

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Rule 是单个标签的匹配规则，持久化在 tags.match_rules JSON 列。
//
//   - Keywords：子串匹配。只要标题/文件名/作者/目录名包含该词就算命中。
//   - MatchAVCode：识别文本中的番号（如 ABP-123、FC2-PPV-1234567）。通常由 AV
//     归并标签开启；其它标签一般不需要。
//   - AVCodePrefixes：MatchAVCode 开启时使用的车牌前缀列表；为空时使用内置列表。
type Rule struct {
	Keywords       []string `json:"keywords,omitempty"`
	MatchAVCode    bool     `json:"matchAvCode,omitempty"`
	AVCodePrefixes []string `json:"avCodePrefixes,omitempty"`
}

// IsEmpty 表示该规则没有任何显式配置。
func (r Rule) IsEmpty() bool {
	return len(r.Keywords) == 0 && len(r.AVCodePrefixes) == 0 && !r.MatchAVCode
}

// TagRule 是编译输入：一个标签名及其规则。
type TagRule struct {
	Label string
	Rule  Rule
}

// Field 是一段带名字的待匹配文本（如 标题/文件名/作者/目录）。
type Field struct {
	Name string
	Text string
}

// Match 是一次命中：Label 命中的标签，Field/Term 记录证据（在哪个字段命中了哪个词）。
type Match struct {
	Label string
	Field string
	Term  string
}

// Evidence 返回可读的命中证据，如 "文件名:翘臀"。
func (m Match) Evidence() string {
	if m.Field == "" {
		return m.Term
	}
	return m.Field + ":" + m.Term
}

type compiledTerm struct {
	raw     string // 原词（用于证据展示）
	compact string
}

type compiledRule struct {
	label       string
	keywords    []compiledTerm // 子串匹配
	matchAVCode bool
	avCodes     *AVCodeMatcher
}

type avRuleEntry struct {
	ruleIdx int32
	avSlot  int32
}

// Matcher 是把全部标签规则一次性编译后的匹配器。构建一次可对任意多段文本
// 复用，避免旧实现里"每个文件查一遍全量标签"的开销。
type Matcher struct {
	rules       []compiledRule
	avCodeRules []avRuleEntry
	ac          *acAutomaton
}

// NewMatcher 编译标签规则。空规则的标签会被跳过。
func NewMatcher(tagRules []TagRule) *Matcher {
	m := &Matcher{rules: make([]compiledRule, 0, len(tagRules))}
	seen := map[string]struct{}{}
	hasKeywords := false
	for _, tr := range tagRules {
		label := strings.TrimSpace(tr.Label)
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		cr := compiledRule{label: label, matchAVCode: tr.Rule.MatchAVCode}
		if cr.matchAVCode {
			if len(tr.Rule.AVCodePrefixes) == 0 {
				cr.avCodes = defaultAVCodeMatcher
			} else {
				cr.avCodes = NewAVCodeMatcher(tr.Rule.AVCodePrefixes)
			}
		}
		for _, kw := range tr.Rule.Keywords {
			term, ok := compileTerm(kw)
			if !ok {
				continue
			}
			cr.keywords = append(cr.keywords, term)
		}
		if len(cr.keywords) == 0 && !cr.matchAVCode {
			continue
		}
		ruleIdx := int32(len(m.rules))
		if cr.matchAVCode {
			m.avCodeRules = append(m.avCodeRules, avRuleEntry{
				ruleIdx: ruleIdx,
				avSlot:  int32(len(m.avCodeRules)),
			})
		}
		if len(cr.keywords) > 0 {
			hasKeywords = true
		}
		m.rules = append(m.rules, cr)
	}
	if hasKeywords {
		m.ac = buildACAutomaton(m.rules)
	}
	return m
}

// Labels 返回编译进匹配器的全部标签名（按规则顺序）。
func (m *Matcher) Labels() []string {
	out := make([]string, 0, len(m.rules))
	for _, r := range m.rules {
		out = append(out, r.label)
	}
	return out
}

// Match 依次在各字段上运行全部规则，返回去重后的命中列表（每个标签只保留
// 第一处证据）。字段顺序即证据优先级，调用方应把"标题"放在最前。
func (m *Matcher) Match(fields ...Field) []Match {
	if m == nil || len(m.rules) == 0 || len(fields) == 0 {
		return nil
	}
	numRules := len(m.rules)

	// Per-rule winning state:
	//   winField[r] == 0 => not matched yet
	//   winField[r] > 0  => matched on field winField[r]-1
	//   winKw[r] >= 0    => matched keyword index winKw[r]
	//   winKw[r] < 0     => matched AV code stored at avTerms[-(winKw[r]+1)]
	var winFieldStack [128]int32
	var winKwStack [128]int32
	var winField, winKw []int32
	if numRules <= len(winFieldStack) {
		winField = winFieldStack[:numRules]
		winKw = winKwStack[:numRules]
	} else {
		winField = make([]int32, numRules)
		winKw = make([]int32, numRules)
	}

	var avTermsStack [8]string
	var avTerms []string
	if len(m.avCodeRules) <= len(avTermsStack) {
		avTerms = avTermsStack[:len(m.avCodeRules)]
	} else {
		avTerms = make([]string, len(m.avCodeRules))
	}

	var compactBuf [256]byte
	remaining := numRules

	for fieldIdx, f := range fields {
		if remaining == 0 {
			break
		}
		text := f.Text
		if len(text) == 0 {
			continue
		}
		if (text[0] <= ' ' || text[0] >= utf8.RuneSelf) && isBlankString(text) {
			continue
		}
		curField := int32(fieldIdx + 1)

		// On the same field, matchAVCode takes precedence over keywords.
		for _, entry := range m.avCodeRules {
			r := entry.ruleIdx
			if winField[r] > 0 {
				continue
			}
			if code := m.rules[r].avCodes.Find(text); code != "" {
				winField[r] = curField
				winKw[r] = -(entry.avSlot + 1)
				avTerms[entry.avSlot] = code
				remaining--
			}
		}

		if m.ac != nil && remaining > 0 {
			compact := appendCompactLower(compactBuf[:0], text)
			if len(compact) > 0 {
				remaining = m.ac.scan(compact, curField, winField, winKw, remaining)
			}
		}
	}

	matchedCount := numRules - remaining
	if matchedCount == 0 {
		return nil
	}
	out := make([]Match, 0, matchedCount)
	for r := 0; r < numRules; r++ {
		wf := winField[r]
		if wf == 0 {
			continue
		}
		var term string
		if kw := winKw[r]; kw < 0 {
			term = avTerms[-(kw + 1)]
		} else {
			term = m.rules[r].keywords[kw].raw
		}
		out = append(out, Match{
			Label: m.rules[r].label,
			Field: fields[wf-1].Name,
			Term:  term,
		})
	}
	return out
}

// MatchLabels 是 Match 的便捷包装：单段匿名文本，只要标签名列表。
func (m *Matcher) MatchLabels(text string) []string {
	matches := m.Match(Field{Text: text})
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		out = append(out, match.Label)
	}
	return out
}

// ---------- Aho-Corasick 自动机 ----------

type acOutput struct {
	ruleIdx int32
	kwIdx   int32
}

type acEdge struct {
	b    byte
	next int32
}

type acNode struct {
	fail      int32
	outLink   int32
	denseIdx  int32
	edgeStart uint32
	edgeLen   uint16
	outStart  uint32
	outLen    uint16
}

type acAutomaton struct {
	rootNext [256]int32
	dense    [][256]int32
	nodes    []acNode
	edges    []acEdge
	outputs  []acOutput
}

func buildACAutomaton(rules []compiledRule) *acAutomaton {
	type buildNode struct {
		edges   []acEdge
		outputs []acOutput
	}
	trie := make([]buildNode, 1, 64)

	for rIdx, rule := range rules {
		r32 := int32(rIdx)
		for kwIdx, kw := range rule.keywords {
			pat := kw.compact
			cur := int32(0)
			for i := 0; i < len(pat); i++ {
				b := pat[i]
				next := int32(0)
				for _, e := range trie[cur].edges {
					if e.b == b {
						next = e.next
						break
					}
				}
				if next == 0 {
					next = int32(len(trie))
					trie = append(trie, buildNode{})
					trie[cur].edges = append(trie[cur].edges, acEdge{b: b, next: next})
				}
				cur = next
			}
			// Within one rule, only the earliest keyword index for a given
			// compact pattern can ever win.
			outs := trie[cur].outputs
			if len(outs) == 0 || outs[len(outs)-1].ruleIdx != r32 {
				trie[cur].outputs = append(outs, acOutput{ruleIdx: r32, kwIdx: int32(kwIdx)})
			}
		}
	}

	ac := &acAutomaton{
		nodes: make([]acNode, len(trie)),
	}
	totalEdges := 0
	totalOutputs := 0
	for i := range trie {
		if i > 0 && len(trie[i].edges) < 16 {
			totalEdges += len(trie[i].edges)
		}
		totalOutputs += len(trie[i].outputs)
	}
	ac.edges = make([]acEdge, 0, totalEdges)
	ac.outputs = make([]acOutput, 0, totalOutputs)

	for i := range trie {
		ac.nodes[i].denseIdx = -1
		if i == 0 {
			for _, e := range trie[0].edges {
				ac.rootNext[e.b] = e.next
			}
		} else if len(trie[i].edges) >= 16 {
			denseIdx := int32(len(ac.dense))
			ac.dense = append(ac.dense, [256]int32{})
			tbl := &ac.dense[denseIdx]
			for _, e := range trie[i].edges {
				tbl[e.b] = e.next
			}
			ac.nodes[i].denseIdx = denseIdx
		} else if len(trie[i].edges) > 0 {
			slices.SortFunc(trie[i].edges, func(a, b acEdge) int {
				if a.b < b.b {
					return -1
				}
				if a.b > b.b {
					return 1
				}
				return 0
			})
			ac.nodes[i].edgeStart = uint32(len(ac.edges))
			ac.nodes[i].edgeLen = uint16(len(trie[i].edges))
			ac.edges = append(ac.edges, trie[i].edges...)
		}
		if len(trie[i].outputs) > 0 {
			ac.nodes[i].outStart = uint32(len(ac.outputs))
			ac.nodes[i].outLen = uint16(len(trie[i].outputs))
			ac.outputs = append(ac.outputs, trie[i].outputs...)
		}
	}

	// Build failure and dictionary-suffix links via BFS.
	queue := make([]int32, 0, len(trie))
	for _, e := range trie[0].edges {
		ac.nodes[e.next].fail = 0
		ac.nodes[e.next].outLink = 0
		queue = append(queue, e.next)
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		for _, e := range trie[u].edges {
			v := e.next
			f := ac.nodes[u].fail
			for f != 0 {
				if next := ac.gotoNonRoot(f, e.b); next != 0 {
					f = next
					break
				}
				f = ac.nodes[f].fail
			}
			if f == 0 {
				f = ac.rootNext[e.b]
			}
			ac.nodes[v].fail = f
			if ac.nodes[f].outLen > 0 {
				ac.nodes[v].outLink = f
			} else {
				ac.nodes[v].outLink = ac.nodes[f].outLink
			}
			queue = append(queue, v)
		}
	}
	return ac
}

func (ac *acAutomaton) gotoNonRoot(state int32, b byte) int32 {
	n := ac.nodes[state]
	if n.denseIdx >= 0 {
		return ac.dense[n.denseIdx][b]
	}
	end := n.edgeStart + uint32(n.edgeLen)
	for i := n.edgeStart; i < end; i++ {
		if ac.edges[i].b == b {
			return ac.edges[i].next
		}
	}
	return 0
}

func (ac *acAutomaton) scan(data []byte, curField int32, winField, winKw []int32, remaining int) int {
	state := int32(0)
	nodes := ac.nodes
	outputs := ac.outputs
	for _, b := range data {
		if state == 0 {
			state = ac.rootNext[b]
		} else {
			for {
				if next := ac.gotoNonRoot(state, b); next != 0 {
					state = next
					break
				}
				state = nodes[state].fail
				if state == 0 {
					state = ac.rootNext[b]
					break
				}
			}
		}
		if state == 0 {
			continue
		}
		if nodes[state].outLen == 0 && nodes[state].outLink == 0 {
			continue
		}
		for s := state; s != 0; s = nodes[s].outLink {
			n := nodes[s]
			if n.outLen == 0 {
				continue
			}
			end := n.outStart + uint32(n.outLen)
			for oi := n.outStart; oi < end; oi++ {
				o := outputs[oi]
				r := o.ruleIdx
				wf := winField[r]
				if wf == 0 {
					winField[r] = curField
					winKw[r] = o.kwIdx
					remaining--
				} else if wf == curField && winKw[r] >= 0 && o.kwIdx < winKw[r] {
					winKw[r] = o.kwIdx
				}
			}
		}
	}
	return remaining
}

// ---------- 文本归一化 ----------

func isBlankString(s string) bool {
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			return false
		}
		i += size
	}
	return true
}

func appendCompactLower(dst []byte, s string) []byte {
	n := len(s)
	for i := 0; i < n; {
		b := s[i]
		if b < utf8.RuneSelf {
			switch {
			case b >= 'a' && b <= 'z', b >= '0' && b <= '9':
				dst = append(dst, b)
			case b >= 'A' && b <= 'Z':
				dst = append(dst, b+('a'-'A'))
			}
			i++
			continue
		}
		// Fast path for CJK Unified Ideographs U+4E00..U+9FFF (UTF-8 0xE4 0xB8 0x80
		// through 0xE9 0xBF 0xBF): every rune in this block is a Unicode letter
		// invariant under unicode.ToLower, so copy the 3 bytes directly.
		if i+2 < n {
			b1, b2 := s[i+1], s[i+2]
			if (b1&0xC0) == 0x80 && (b2&0xC0) == 0x80 && ((b >= 0xE5 && b <= 0xE9) || (b == 0xE4 && b1 >= 0xB8)) {
				dst = append(dst, b, b1, b2)
				i += 3
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			dst = utf8.AppendRune(dst, r)
		}
	}
	return dst
}

func compileTerm(s string) (compiledTerm, bool) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return compiledTerm{}, false
	}
	var buf [64]byte
	compactBytes := appendCompactLower(buf[:0], raw)
	if len(compactBytes) == 0 {
		return compiledTerm{}, false
	}
	return compiledTerm{raw: raw, compact: string(compactBytes)}, true
}
