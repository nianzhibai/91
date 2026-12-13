package drives

import (
	"errors"
	"testing"
	"time"
)

func TestCapabilitiesAndGenerationParallelism(t *testing.T) {
	for _, k := range []string{"quark", "p115", "p123", "pikpak", "wopan", "yun139", "guangyapan", "onedrive", "googledrive", "webdav"} {
		if !CapabilitiesForKind(k).Upload {
			t.Errorf("%q should advertise upload", k)
		}
	}
	for _, k := range []string{"localstorage", "local-upload", "scriptcrawler", "unknown"} {
		if CapabilitiesForKind(k).Upload {
			t.Errorf("%q should not advertise upload", k)
		}
	}
	for _, k := range []string{"local-upload", "telegram-local", "localstorage", "scriptcrawler"} {
		if DefaultGenerationParallelism(k) != 0 {
			t.Errorf("%q parallelism != 0", k)
		}
	}
	for _, k := range []string{"p115", "quark", "webdav", "pikpak", "onedrive"} {
		if DefaultGenerationParallelism(k) != 1 {
			t.Errorf("%q parallelism != 1", k)
		}
	}
}

func TestCooldownPolicy(t *testing.T) {
	for _, tc := range []struct {
		kind string
		err  error
		want bool
	}{
		{"pikpak", errors.New("status=503"), true},
		{"PikPak", errors.New("http 502 bad gateway"), true},
		{"guangyapan", errors.New("status=403"), true},
		{"p115", errors.New("status=403"), false},
		{"webdav", errors.New("status=503"), false},
		{"pikpak", nil, false},
	} {
		if got := ShouldCooldown(tc.kind, tc.err); got != tc.want {
			t.Errorf("ShouldCooldown(%q, %v) = %v, want %v", tc.kind, tc.err, got, tc.want)
		}
	}
	for k, want := range map[string]time.Duration{"guangyapan": 10 * time.Minute, "p115": 10 * time.Minute, "pikpak": DefaultCooldown, "webdav": DefaultCooldown} {
		if got := CooldownFor(k); got != want {
			t.Errorf("CooldownFor(%q) = %s, want %s", k, got, want)
		}
	}
}

func TestTextMentionsHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"status: 429 Too Many Requests", true},
		{"http 503 service unavailable", true},
		{"Server returned 403 Forbidden", true},
		{"generated 429 bytes", false},
	} {
		if got := TextMentionsHTTPStatus(tc.text, 403, 429, 503); got != tc.want {
			t.Errorf("TextMentionsHTTPStatus(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
