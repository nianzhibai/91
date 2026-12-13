package googledrive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

const testPlaybackUA = "test-browser/1.0"

func testPlaybackTranscode(itag, w, h int) playbackTranscode {
	var tr playbackTranscode
	tr.Itag = itag
	tr.URL = fmt.Sprintf("https://rr1.c.drive.google.com/videoplayback?expire=%d&sig=secret", time.Now().Add(time.Hour).Unix())
	tr.Metadata.MimeType, tr.Metadata.Width, tr.Metadata.Height = "video/mp4", w, h
	tr.Metadata.VideoCodec, tr.Metadata.AudioCodec = "avc1.64001F", "mp4a.40.2"
	return tr
}

func TestPlaybackAuthAndDestinationSecurity(t *testing.T) {
	want := "SAPISIDHASH 1700000000_d976d98190ef7f29cd004a2b30d2211db402e674"
	for _, c := range []string{"SAPISID=sapisid-test; SID=other", "__Secure-3PAPISID=sapisid-test"} {
		if got, err := playbackAuthorization(c, time.Unix(1700000000, 0)); err != nil || got != want {
			t.Fatalf("auth(%q) = %q, %v", c, got, err)
		}
	}
	for _, bad := range []string{"SID=other", "SAPISID=v\r\nX-Leak: 1"} {
		if _, err := playbackAuthorization(bad, time.Now()); err == nil {
			t.Errorf("accepted invalid cookie %q", bad)
		}
	}
	for _, raw := range []string{
		"https://c.drive.google.com.evil.example/videoplayback",
		"http://rr.c.drive.google.com/videoplayback",
		"https://secret@rr.c.drive.google.com/videoplayback",
		"https://rr.c.drive.google.com/other",
	} {
		if u, _ := url.Parse(raw); validPlaybackMediaURL(u) {
			t.Errorf("accepted %s", raw)
		}
	}
	redirected := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			redirected = true
			return
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer api.Close()
	if _, err := New(Config{PlaybackCookie: "SAPISID=s", PlaybackAPIURL: api.URL}).PlaybackSourcesWithUserAgent(context.Background(), "f", testPlaybackUA); err == nil || redirected {
		t.Fatalf("redirected=%v err=%v", redirected, err)
	}
}

func TestPlaybackSourcesFilteringAccountAndUserAgent(t *testing.T) {
	low, high := testPlaybackTranscode(18, 360, 640), testPlaybackTranscode(22, 720, 1280)
	unsafe := testPlaybackTranscode(99, 1920, 1080)
	unsafe.URL = "https://attacker.example/videoplayback"
	audioOnly := testPlaybackTranscode(140, 0, 0)
	audioOnly.Metadata.VideoCodec = ""
	expired := testPlaybackTranscode(100, 1920, 1080)
	expired.URL = "https://rr1.c.drive.google.com/videoplayback?expire=1"

	var uas, authUsers []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uas = append(uas, r.UserAgent())
		authUsers = append(authUsers, r.Header.Get("X-Goog-AuthUser"))
		if r.Header.Get("Cookie") != "SAPISID=web-cookie; SID=web-session" || !strings.HasPrefix(r.Header.Get("Authorization"), "SAPISIDHASH ") || strings.Contains(r.Header.Get("Authorization"), "oauth-secret") {
			t.Errorf("bad playback headers: %v", r.Header)
		}
		var resp playbackResponse
		resp.MediaStreamingData.FormatStreamingData.ProgressiveTranscodes = []playbackTranscode{low, high, high, unsafe, audioOnly, expired}
		writeTestJSON(w, resp)
	}))
	defer api.Close()

	ctx := context.Background()
	d := New(Config{AccessToken: "oauth-secret", PlaybackCookie: "SAPISID=web-cookie; SID=web-session", PlaybackAPIURL: api.URL + "/media"})
	sources, err := d.PlaybackSourcesWithUserAgent(ctx, "file", "Chrome/a")
	if err != nil || len(sources) != 2 || sources[0].ID != "cloud-22" || sources[0].Label != "720p" || sources[1].ID != "cloud-18" || !sources[0].Link.ClientRedirectSafe || sources[0].Link.Headers.Get("User-Agent") != "Chrome/a" {
		t.Fatalf("sources = %+v, err=%v", sources, err)
	}
	d2 := New(Config{PlaybackCookie: "SAPISID=web-cookie; SID=web-session", PlaybackAuthUser: "3", PlaybackAPIURL: api.URL + "/media"})
	if s2, err := d2.PlaybackSourcesWithUserAgent(ctx, "file", "Safari/b"); err != nil || s2[0].Link.Headers.Get("User-Agent") != "Safari/b" {
		t.Fatalf("d2 = %+v, err=%v", s2, err)
	}
	if s3, err := d2.PlaybackSourcesWithUserAgent(ctx, "file", ""); err != nil || s3[0].Status != "unavailable" || len(uas) != 2 || strings.Join(authUsers, ",") != "0,3" {
		t.Fatalf("empty UA = %+v uas=%v authUsers=%v err=%v", s3, uas, authUsers, err)
	}
}

func TestPlaybackInvalidConfigDisablesOnlyCompatibility(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("invalid config contacted Google") }))
	defer api.Close()
	for _, cfg := range []Config{
		{AccessToken: "oauth-secret", PlaybackAPIURL: api.URL},
		{AccessToken: "oauth-secret", PlaybackCookie: "SID=web-secret", PlaybackAPIURL: api.URL},
		{AccessToken: "oauth-secret", PlaybackCookie: "SAPISID=ok", PlaybackAuthUser: "-1", PlaybackAPIURL: api.URL},
	} {
		d := New(cfg)
		if s, err := d.PlaybackSourcesWithUserAgent(context.Background(), "file", testPlaybackUA); err != nil || s[0].Status != "unavailable" || strings.Contains(s[0].Message, "web-secret") || d.tokenSnapshot().access != "oauth-secret" {
			t.Fatalf("cfg %+v -> %+v, %v", cfg, s, err)
		}
	}
}

func TestPlaybackErrorClassificationAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, kind string
	}{
		{401, `{"error":{"message":"web-secret"}}`, "auth"},
		{403, `{"error":{"message":"web-secret","details":[{"reason":"USER_PERMISSION_DENIED"}]}}`, "permission"},
		{403, `{"error":{"code":403,"errors":[{"reason":"downloadQuotaExceeded"}]}}`, "rate"},
		{429, "web-secret", "rate"},
		{503, "web-secret", "unavailable"},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.kind == "rate" {
				w.Header().Set("Retry-After", "120")
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		d := New(Config{PlaybackCookie: "SAPISID=web-secret", PlaybackAPIURL: api.URL})
		sources, err := d.PlaybackSourcesWithUserAgent(context.Background(), "file", testPlaybackUA)
		api.Close()
		if tc.kind == "auth" || tc.kind == "permission" {
			if err != nil || sources[0].Status != "unavailable" || strings.Contains(sources[0].Message, "web-secret") || (tc.kind == "permission" && strings.Contains(sources[0].Message, "Cookie")) {
				t.Errorf("%s -> sources=%+v err=%v", tc.kind, sources, err)
			}
			continue
		}
		if err == nil || strings.Contains(err.Error(), "web-secret") {
			t.Errorf("%s leaked or nil: %v", tc.kind, err)
		} else if tc.kind == "rate" {
			if wait, ok := drives.RateLimitRetryAfter(err); !ok || wait != 2*time.Minute || d.linkCooldownError(time.Now()) != nil {
				t.Errorf("rate = %v", err)
			}
		} else {
			var pe *drives.ProviderError
			if !errors.As(err, &pe) || string(pe.Kind) != tc.kind {
				t.Errorf("provider err = %v", err)
			}
		}
	}
}
