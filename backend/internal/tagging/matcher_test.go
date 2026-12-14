package tagging

import (
	"reflect"
	"testing"
)

func TestMatcherKeywords(t *testing.T) {
	cases := []struct {
		name  string
		rules []TagRule
		text  string
		want  []string
	}{
		{
			name:  "multi-char substring",
			rules: []TagRule{{Label: "臀", Rule: Rule{Keywords: []string{"翘臀", "蜜桃臀", "臀"}}}},
			text:  "白丝女友的翘臀特写",
			want:  []string{"臀"},
		},
		{
			name:  "single-char substring",
			rules: []TagRule{{Label: "臀", Rule: Rule{Keywords: []string{"翘臀", "蜜桃臀", "臀"}}}},
			text:  "健身臀部教程",
			want:  []string{"臀"},
		},
		{
			name:  "short ASCII substring",
			rules: []TagRule{{Label: "AV", Rule: Rule{Keywords: []string{"av"}}}},
			text:  "wave surfing travel",
			want:  []string{"AV"},
		},
		{
			name:  "matches without excludes",
			rules: []TagRule{{Label: "人妻", Rule: Rule{Keywords: []string{"人妻", "老婆", "太太"}}}},
			text:  "老婆饼制作教学",
			want:  []string{"人妻"},
		},
		{
			name:  "compact cross-delimiter",
			rules: []TagRule{{Label: "奶子", Rule: Rule{Keywords: []string{"big boobs"}}}},
			text:  "big-boobs collection",
			want:  []string{"奶子"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewMatcher(tc.rules).MatchLabels(tc.text); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("MatchLabels(%q) = %#v, want %#v", tc.text, got, tc.want)
			}
		})
	}

	m := NewMatcher([]TagRule{{Label: "丝袜", Rule: Rule{Keywords: []string{"黑丝"}}}})
	matches := m.Match(
		Field{Name: "标题", Text: "普通标题"},
		Field{Name: "文件名", Text: "黑丝女友.mp4"},
	)
	if len(matches) != 1 || matches[0].Field != "文件名" || matches[0].Term != "黑丝" {
		t.Fatalf("matches = %#v, want 文件名:黑丝", matches)
	}
}

func TestMatcherAVCode(t *testing.T) {
	m := NewMatcher([]TagRule{{Label: "AV", Rule: Rule{MatchAVCode: true}}})
	for _, c := range []struct{ text, term string }{
		{"FC2PPV-3259498.mp4", "FC2PPV-3259498"},
		{"hhd800.com@FC2-PPV-4745791.mp4", "FC2-PPV-4745791"},
		{"MIMK-284D.mp4", "MIMK-284D"},
		{"SSIS-101.mp4", "SSIS-101"},
		{"BF-101.mp4", "BF-101"},
		{"300MIUM-101.mp4", "300MIUM-101"},
		{"259LUXU-101.mp4", "259LUXU-101"},
	} {
		matches := m.Match(Field{Name: "文件名", Text: c.text})
		if len(matches) != 1 || matches[0].Label != "AV" || matches[0].Term != c.term {
			t.Fatalf("Match(%q) = %#v, want AV/%q", c.text, matches, c.term)
		}
	}
	for _, text := range []string{"没有番号的标题", "[44x.me]IDBD-786 中文字幕.mp4", "Carib-041515-853-FHD.mp4", "cc-1750027.mp4", "390JAC-233.mp4"} {
		if got := m.MatchLabels(text); len(got) != 0 {
			t.Fatalf("MatchLabels(%q) = %#v, want empty", text, got)
		}
	}

	custom := NewMatcher([]TagRule{
		{Label: "AV", Rule: Rule{MatchAVCode: true, AVCodePrefixes: append(DefaultAVCodePrefixes(), "IDBD", "JAC")}},
	})
	for _, text := range []string{"[44x.me]IDBD-786 中文字幕.mp4", "JAC-233.mp4"} {
		if got := custom.MatchLabels(text); !reflect.DeepEqual(got, []string{"AV"}) {
			t.Fatalf("custom MatchLabels(%q) = %#v, want [AV]", text, got)
		}
	}
}

func TestAVCodeHelpers(t *testing.T) {
	for _, c := range []struct {
		text       string
		wantSeries string
		wantAVCode bool
	}{
		{"ABP-123", "ABP", true},
		{"FC2-PPV-1234567", "FC2PPV", true},
		{"FC2PPV-3259498", "FC2PPV", true},
		{"hhd800.com@FC2-PPV-4745791", "FC2PPV", false},
		{"MIMK-284D", "MIMK", true},
		{"300MIUM-873", "300MIUM", true},
		{"259LUXU-1823", "259LUXU", true},
		{"[44x.me]idbd-786", "", false},
		{"390JAC-233", "", false},
		{"Carib-041515-853-FHD", "", false},
		{"cc-1750027", "", false},
		{"ADN-778-FHD", "", false},
		{"av", "", false},
		{"2024-01", "", false},
		{"没有番号", "", false},
	} {
		if got := SeriesInText(c.text); got != c.wantSeries {
			t.Errorf("SeriesInText(%q) = %q, want %q", c.text, got, c.wantSeries)
		}
		if got := IsAVCode(c.text); got != c.wantAVCode {
			t.Errorf("IsAVCode(%q) = %v, want %v", c.text, got, c.wantAVCode)
		}
	}

	for _, tc := range []struct{ text, want string }{
		{"[site] actress - DASS_984.mp4", "DASS-984"},
		{"crawler-prefix-XYZ_123.mp4", "XYZ-123"},
		{"crawler-prefix-IMG_1234.mp4", ""},
		{"holiday-video-2024.mp4", ""},
		{"ordinary title 1080p.mp4", ""},
	} {
		if got := FindSubtitleAVCode(tc.text); got != tc.want {
			t.Errorf("FindSubtitleAVCode(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}
