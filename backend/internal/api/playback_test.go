package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

type apiPlaybackDrive struct {
	drives.Drive
	sources []drives.PlaybackSource
	err     error
	calls   int
}

func (d *apiPlaybackDrive) Kind() string { return "wopan" }
func (d *apiPlaybackDrive) PlaybackSources(context.Context, string) ([]drives.PlaybackSource, error) {
	d.calls++
	return d.sources, d.err
}

type apiPreparingPlaybackDrive struct {
	apiPlaybackDrive
	prepares atomic.Int32
}

func (d *apiPreparingPlaybackDrive) PreparePlayback(context.Context, string) ([]drives.PlaybackSource, error) {
	d.prepares.Add(1)
	return d.sources, d.err
}

type apiOriginalOnlyDrive struct{ drives.Drive }

func (*apiOriginalOnlyDrive) Kind() string { return "webdav" }

type apiObservedOriginalDrive struct {
	apiPlaybackDrive
	link        *drives.StreamLink
	resolutions int
}

func (d *apiObservedOriginalDrive) OriginalPlaybackURL(context.Context, string) (*drives.StreamLink, error) {
	d.resolutions++
	return d.link, nil
}

type apiUAFilePlaybackDrive struct{ apiPlaybackDrive }

func (d *apiUAFilePlaybackDrive) PlaybackSourcesWithUserAgent(ctx context.Context, file, userAgent string) ([]drives.PlaybackSource, error) {
	sources, err := d.PlaybackSources(ctx, file)
	if err != nil {
		return nil, err
	}
	result := append([]drives.PlaybackSource(nil), sources...)
	for i := range result {
		if result[i].Link == nil {
			continue
		}
		link := *result[i].Link
		link.Headers = http.Header{"User-Agent": {userAgent}}
		result[i].Link = &link
	}
	return result, nil
}

func createAndClaimShare(t *testing.T, router http.Handler, videoID string, login *http.Cookie) (consumeVideoShareResponse, *http.Cookie) {
	t.Helper()
	createRR := doReq(router, http.MethodPost, "/api/video/"+videoID+"/share", "", login)
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create share = %d %s", createRR.Code, createRR.Body.String())
	}
	created := mustDecode[createVideoShareResponse](t, createRR)
	consumeRR := httptest.NewRecorder()
	router.ServeHTTP(consumeRR, newConsumeShareRequest(strings.TrimPrefix(created.URL, "/share#")))
	if consumeRR.Code != http.StatusOK {
		t.Fatalf("consume share = %d %s", consumeRR.Code, consumeRR.Body.String())
	}
	return mustDecode[consumeVideoShareResponse](t, consumeRR), responseCookieByName(t, consumeRR, videoShareCookieName)
}

func TestPlaybackManifestAndLazyCloudResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "wo", Kind: "wopan", Name: "Wo", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{"ts", "mp4"} {
		seedVideo(t, cat, &catalog.Video{ID: ext, DriveID: "wo", FileID: ext, Ext: ext})
	}
	login := seedSession(t, cat, "login", createSessionUser(t, cat))
	media := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("metadata fetched media bytes") }))
	defer media.Close()

	d := &apiPlaybackDrive{err: errors.New("preview unavailable")}
	registry := proxy.NewRegistry()
	registry.Set("wo", d)
	s := &Server{Catalog: cat, Proxy: proxy.New(registry)}
	router := chi.NewRouter()
	s.RegisterRoutes(router, &auth.Authenticator{Catalog: cat})

	decode := func(path string) PlaybackManifestDTO {
		t.Helper()
		rr := doReq(router, http.MethodGet, path, "", login)
		if rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: status=%d hdr=%v body=%s", path, rr.Code, rr.Header(), rr.Body.String())
		}
		return mustDecode[PlaybackManifestDTO](t, rr)
	}

	for _, path := range []string{"/api/video/ts/playback", "/api/video/ts/playback?source=cloud"} {
		if rr := doReq(router, http.MethodGet, path, ""); rr.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s = %d", path, rr.Code)
		}
	}
	for _, ext := range []string{"ts", "mp4"} {
		manifest := decode("/api/video/" + ext + "/playback")
		if len(manifest.Sources) != 2 || manifest.Sources[0].ID != "original" || manifest.Sources[0].URL != "/p/stream/wo/"+ext ||
			manifest.Sources[1].Status != "unknown" || !strings.HasSuffix(manifest.Sources[1].ResolveURL, "?source=cloud") {
			t.Fatalf("manifest = %+v", manifest)
		}
		decode("/api/video/" + ext + "/playback?source=original&refresh=1")
	}
	if d.calls != 0 {
		t.Fatal("original playback triggered cloud resolution")
	}

	for _, tc := range []struct {
		name, status, want string
		link               *drives.StreamLink
	}{
		{"ready", "ready", "ready", &drives.StreamLink{URL: media.URL + "/index.m3u8", ClientRedirectSafe: true, Expires: now.Add(time.Minute)}},
		{"processing", "processing", "processing", nil},
		{"unavailable", "unavailable", "unavailable", nil},
		{"secret headers", "ready", "unavailable", &drives.StreamLink{URL: media.URL + "/index.m3u8", ClientRedirectSafe: true, Headers: http.Header{"Cookie": {"account-secret"}}}},
		{"unsafe credentials", "ready", "unavailable", &drives.StreamLink{URL: "https://account-secret@example.com/index.m3u8", ClientRedirectSafe: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.err = nil
			d.sources = []drives.PlaybackSource{{ID: "cloud", Label: "兼容播放", Kind: "transcoded", Protocol: "hls", Status: tc.status, Link: tc.link}}
			manifest := decode("/api/video/ts/playback?source=cloud&refresh=1")
			cloud := manifest.Sources[1]
			if len(manifest.Sources) != 2 || cloud.Status != tc.want || (tc.want != "ready" && cloud.URL != "") {
				t.Fatalf("cloud = %+v", cloud)
			}
			if strings.Contains(doReq(router, http.MethodGet, "/api/video/ts/playback", "", login).Body.String(), "account-secret") {
				t.Fatal("account credential leaked")
			}
		})
	}

	d.err = errors.New("request failed with rsp_code: 1001,rep_desc: 无效登录信息")
	if rr := doReq(router, http.MethodGet, "/api/video/ts/playback?source=cloud&refresh=1", "", login); rr.Code != http.StatusFailedDependency || !strings.Contains(rr.Body.String(), "drive_auth_failed") {
		t.Fatalf("provider error = %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(router, http.MethodGet, "/api/video/mp4/playback?source=missing", "", login); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid source = %d", rr.Code)
	}

	registry.Set("wo", &apiOriginalOnlyDrive{})
	if m := decode("/api/video/mp4/playback"); len(m.Sources) != 1 || m.Sources[0].ID != "original" {
		t.Fatalf("original-only = %+v", m)
	}

	preparing := &apiPreparingPlaybackDrive{apiPlaybackDrive: apiPlaybackDrive{sources: []drives.PlaybackSource{{
		ID: "cloud", Label: "兼容播放", Kind: "transcoded", Protocol: "hls", Status: "processing",
	}}}}
	registry.Set("wo", preparing)
	s.Proxy.InvalidateDrive("wo")
	if m := decode("/api/video/ts/playback?source=cloud"); m.Sources[1].PrepareURL != "/api/video/ts/playback/prepare" || preparing.prepares.Load() != 0 {
		t.Fatalf("prepare URL = %+v", m)
	}
	if rr := doReq(router, http.MethodPost, "/api/video/ts/playback/prepare", ""); rr.Code != http.StatusUnauthorized || preparing.prepares.Load() != 0 {
		t.Fatalf("unauth prepare = %d", rr.Code)
	}
	prepRR := doReq(router, http.MethodPost, "/api/video/ts/playback/prepare", "", login)
	if prepRR.Code != http.StatusOK || mustDecode[PlaybackManifestDTO](t, prepRR).Sources[1].ResolveURL != "/api/video/ts/playback?source=cloud" || preparing.prepares.Load() != 1 {
		t.Fatalf("prepare = %d %s calls=%d", prepRR.Code, prepRR.Body.String(), preparing.prepares.Load())
	}
}

func TestPlaybackMetadataPrioritizesDriveInitializationErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"auth", "drive_auth_failed", errors.New("request failed with rsp_code: 1001,rep_desc: 无效的令牌！")},
		{"unavailable", "drive_upstream_unavailable", &drives.ProviderError{Kind: drives.ProviderErrorUnavailable, Err: errors.New("connection failed")}},
		{"throttled", "drive_rate_limited", &drives.RateLimitError{Provider: "wopan", RetryAfter: time.Minute, Err: errors.New("rate limited")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := proxy.NewRegistry()
			p := proxy.New(registry)
			p.SetDriveInitError("wo", "wopan", tc.err)
			s := &Server{Proxy: p}
			video := &catalog.Video{ID: "ts", DriveID: "wo", FileID: "ts", Ext: "ts"}

			for _, req := range []*http.Request{
				httptest.NewRequest(http.MethodGet, "/api/video/ts/playback", nil),
				httptest.NewRequest(http.MethodGet, "/api/video/ts/playback?source=cloud&refresh=1", nil),
				httptest.NewRequest(http.MethodPost, "/api/share/claimed/playback/prepare", nil),
			} {
				w := httptest.NewRecorder()
				s.servePlaybackMetadata(w, req, video, "/p/stream/wo/ts")
				payload := mustDecode[struct{ Code string }](t, w)
				if w.Code != http.StatusFailedDependency || payload.Code != tc.code ||
					strings.Contains(w.Body.String(), `"sources"`) || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("%s %s: status=%d body=%s", req.Method, req.URL, w.Code, w.Body.String())
				}
			}

			// Reattaching clears the mount error and restores lazy metadata.
			p.InvalidateDrive("wo")
			d := &apiPlaybackDrive{}
			registry.Set("wo", d)
			w := httptest.NewRecorder()
			s.servePlaybackMetadata(w, httptest.NewRequest(http.MethodGet, "/api/video/ts/playback", nil), video, "/p/stream/wo/ts")
			if w.Code != http.StatusOK || len(mustDecode[PlaybackManifestDTO](t, w).Sources) != 2 || d.calls != 0 {
				t.Fatalf("recovered = %d %s calls=%d", w.Code, w.Body.String(), d.calls)
			}
		})
	}
}

func TestHLSPlaybackAuthenticatesEveryResourceAndShare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "115", Kind: "p115", Name: "115", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"video", "other"} {
		seedVideo(t, cat, &catalog.Video{ID: id, DriveID: "115", FileID: id, Ext: "mp4"})
	}
	login := seedSession(t, cat, "login", createSessionUser(t, cat))

	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.URL.Path != "/segment" || r.Header.Get("Cookie") != "" || r.UserAgent() != "fixed-ua" {
			t.Errorf("invalid media request: %s %v", r.URL, r.Header)
		}
		_, _ = io.WriteString(w, "video-bytes")
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	d := &apiPlaybackDrive{sources: []drives.PlaybackSource{{
		ID: "cloud", Label: "兼容播放", Kind: "transcoded", Protocol: "hls", Status: "ready",
		Link:  &drives.StreamLink{URL: upstream.URL + "/master", Headers: http.Header{"User-Agent": {"fixed-ua"}}, Expires: now.Add(time.Minute)},
		Relay: &drives.HLSRelay{Playlist: "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment?signature=private\n#EXT-X-ENDLIST\n", AllowedHosts: []string{u.Host}},
	}}}
	registry := proxy.NewRegistry()
	registry.Set("115", d)
	s := &Server{Catalog: cat, Proxy: proxy.New(registry), shareNow: func() time.Time { return now }}
	router := chi.NewRouter()
	s.RegisterRoutes(router, &auth.Authenticator{Catalog: cat})

	firstLine := func(playlist string) string {
		for _, line := range strings.Split(playlist, "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				return line
			}
		}
		return ""
	}

	manifest := mustDecode[PlaybackManifestDTO](t, doReq(router, http.MethodGet, "/api/video/video/playback?source=cloud", "", login))
	root := manifest.Sources[1].URL
	if !strings.HasPrefix(root, "/p/hls/video/") || strings.Contains(root, upstream.URL) {
		t.Fatalf("invalid relay URL %s", root)
	}
	if rr := doReq(router, http.MethodGet, root, ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth master = %d", rr.Code)
	}
	w := doReq(router, http.MethodGet, root, "", login)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "signature=private") || upstreamCalls.Load() != 0 {
		t.Fatalf("master = %d %s", w.Code, w.Body.String())
	}
	segment := firstLine(w.Body.String())
	if rr := doReq(router, http.MethodGet, segment, ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth segment = %d", rr.Code)
	}
	if rr := doReq(router, http.MethodGet, strings.Replace(segment, "/p/hls/video/", "/p/hls/other/", 1), "", login); rr.Code != http.StatusNotFound {
		t.Fatalf("cross-video = %d", rr.Code)
	}
	if rr := doReq(router, http.MethodGet, segment+"?signature=attacker", "", login); rr.Code != http.StatusOK || rr.Body.String() != "video-bytes" {
		t.Fatalf("segment = %d %q", rr.Code, rr.Body.String())
	}

	// Claimed share resolves, prepares, and fetches HLS strictly under its share routes.
	consumed, shareCookie := createAndClaimShare(t, router, "video", login)
	shared := mustDecode[PlaybackManifestDTO](t, doReq(router, http.MethodGet, consumed.Video.PlaybackURL+"?source=cloud", "", shareCookie))
	sharedRoot := shared.Sources[1].URL
	if !strings.HasPrefix(sharedRoot, "/p/share/"+consumed.ShareID+"/hls/") {
		t.Fatalf("share escaped route: %s", sharedRoot)
	}
	if rr := doReq(router, http.MethodGet, sharedRoot, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("unclaimed HLS = %d", rr.Code)
	}
	w = doReq(router, http.MethodGet, sharedRoot, "", shareCookie)
	sharedSeg := firstLine(w.Body.String())
	if w.Code != http.StatusOK || !strings.HasPrefix(sharedSeg, "/p/share/"+consumed.ShareID+"/hls/") {
		t.Fatalf("shared playlist = %d %s", w.Code, w.Body.String())
	}
	if rr := doReq(router, http.MethodGet, sharedSeg, "", shareCookie); rr.Code != http.StatusOK {
		t.Fatalf("shared media = %d", rr.Code)
	}

	preparing := &apiPreparingPlaybackDrive{apiPlaybackDrive: apiPlaybackDrive{sources: []drives.PlaybackSource{{
		ID: "cloud", Label: "兼容播放", Kind: "transcoded", Protocol: "hls", Status: "processing",
	}}}}
	registry.Set("115", preparing)
	s.Proxy.InvalidateDrive("115")
	shared = mustDecode[PlaybackManifestDTO](t, doReq(router, http.MethodGet, consumed.Video.PlaybackURL+"?source=cloud", "", shareCookie))
	preparePath := shared.Sources[1].PrepareURL
	if preparePath != consumed.Video.PlaybackURL+"/prepare" {
		t.Fatalf("shared prepare path = %q", preparePath)
	}
	if rr := doReq(router, http.MethodPost, preparePath, ""); rr.Code != http.StatusNotFound || preparing.prepares.Load() != 0 {
		t.Fatal("unclaimed share prepared media")
	}
	if rr := doReq(router, http.MethodPost, preparePath, "", shareCookie); rr.Code != http.StatusOK || preparing.prepares.Load() != 1 {
		t.Fatalf("shared prepare = %d", rr.Code)
	}

	now = now.Add(videoShareSessionTTL)
	if rr := doReq(router, http.MethodPost, preparePath, "", shareCookie); rr.Code != http.StatusNotFound || preparing.prepares.Load() != 1 {
		t.Fatal("expired share prepared media")
	}
	if rr := doReq(router, http.MethodGet, sharedSeg, "", shareCookie); rr.Code != http.StatusNotFound {
		t.Fatalf("expired share media = %d", rr.Code)
	}
	if err := cat.MarkInvalidSizeSources(ctx, "115", []string{"video"}); err != nil {
		t.Fatal(err)
	}
	if rr := doReq(router, http.MethodGet, root, "", login); rr.Code != http.StatusNotFound {
		t.Fatalf("hidden video master = %d", rr.Code)
	}
}

func TestNamedRenditionsCreateOnlyTheSelectedMediaSession(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("metadata fetched media") }))
	defer upstream.Close()
	host, _ := url.Parse(upstream.URL)
	makeSource := func(id, label string) drives.PlaybackSource {
		return drives.PlaybackSource{
			ID: id, Label: label, Kind: "transcoded", Protocol: "hls", Status: "ready",
			Resolution: strings.TrimPrefix(id, "cloud-"), Width: 540, Height: 960, Bitrate: 1200, Codec: "h264",
			Link:  &drives.StreamLink{URL: upstream.URL + "/" + id + ".m3u8", Expires: time.Now().Add(time.Minute)},
			Relay: &drives.HLSRelay{AllowedHosts: []string{host.Host}, Authorize: func(r *http.Request) { r.Header.Set("Cookie", "account-secret") }},
		}
	}
	drive := &apiPlaybackDrive{sources: []drives.PlaybackSource{makeSource("cloud-high", "高清"), makeSource("cloud-low", "流畅")}}
	registry := proxy.NewRegistry()
	registry.Set("drive", drive)
	server := &Server{Proxy: proxy.New(registry)}

	fetch := func(source string) PlaybackManifestDTO {
		t.Helper()
		w := httptest.NewRecorder()
		server.servePlaybackMetadata(w, httptest.NewRequest(http.MethodGet, "/api/video/video/playback?source="+source, nil),
			&catalog.Video{ID: "video", DriveID: "drive", FileID: "file", Ext: "mp4"}, "/p/stream/drive/file")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "account-secret") || strings.Contains(w.Body.String(), upstream.URL) {
			t.Fatalf("source=%s: %d %s", source, w.Code, w.Body.String())
		}
		return mustDecode[PlaybackManifestDTO](t, w)
	}

	group := fetch("cloud")
	if len(group.Sources) != 3 || group.Sources[1].Status != "ready" || group.Sources[2].Status != "unknown" || group.Sources[2].URL != "" ||
		group.Sources[1].Width != 540 || group.Sources[1].Bitrate != 1200 {
		t.Fatalf("group = %+v", group)
	}
	low := fetch("cloud-low")
	if low.Sources[1].Status != "unknown" || low.Sources[2].Status != "ready" || !strings.HasPrefix(low.Sources[2].URL, "/p/hls/video/") || drive.calls != 1 {
		t.Fatalf("low = %+v calls=%d", low, drive.calls)
	}
}

func TestOriginalSourceInfoReportsActualStreamsWithoutFetchingOrCrossingViewers(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "video") }))
	defer upstream.Close()
	d := &apiObservedOriginalDrive{link: &drives.StreamLink{
		URL: upstream.URL, URLSource: "quark-raw", Headers: http.Header{"Cookie": {"account-secret"}}, Expires: time.Now().Add(time.Minute),
	}}
	reg := proxy.NewRegistry()
	reg.Set("drive", d)
	p := proxy.New(reg)
	s := &Server{Proxy: p}
	v := &catalog.Video{ID: "video", DriveID: "drive", FileID: "file", Ext: "mp4"}

	meta := func(target string) PlaybackSourceDTO {
		t.Helper()
		w := httptest.NewRecorder()
		s.servePlaybackMetadata(w, httptest.NewRequest(http.MethodGet, target, nil), v, "/p/stream/drive/file")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "account-secret") || strings.Contains(w.Body.String(), upstream.URL) {
			t.Fatalf("metadata = %d %s", w.Code, w.Body.String())
		}
		return mustDecode[PlaybackManifestDTO](t, w).Sources[0]
	}

	first, second := meta("/api/video/video/playback"), meta("/api/video/video/playback")
	if first.SourceInfoURL == "" || first.SourceInfoURL == second.SourceInfoURL || first.URLSource != "" || d.resolutions != 0 {
		t.Fatal("metadata resolved a link prematurely")
	}
	stream := func(src PlaybackSourceDTO, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		p.ServeStream(w, httptest.NewRequest(http.MethodGet, src.URL, nil), "drive", "file")
		if w.Code != http.StatusOK || w.Header().Get("X-Playback-Source") != want {
			t.Fatalf("stream = %d %v", w.Code, w.Header())
		}
	}

	stream(first, "quark-raw")
	if meta(first.SourceInfoURL).URLSource != "quark-raw" || meta(second.SourceInfoURL).URLSource != "" {
		t.Fatal("source provenance leaked across viewers")
	}
	d.link = &drives.StreamLink{URL: upstream.URL, URLSource: "quark-download", Expires: time.Now().Add(time.Minute)}
	p.InvalidateDriveLinks("drive")
	stream(second, "quark-download")
	if meta(second.SourceInfoURL).URLSource != "quark-download" || meta(first.SourceInfoURL).URLSource != "quark-raw" || d.resolutions != 2 {
		t.Fatal("later resolution mutated an older viewer's provenance")
	}
	p.InvalidateDrive("drive")
	if meta(first.SourceInfoURL).URLSource != "" {
		t.Fatal("account remount retained source info")
	}
}

func TestPlaybackFileRoutesAuthorizeVideosAndSharesOnEveryRange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "google", Kind: "googledrive", Name: "Google", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	seedVideo(t, cat, &catalog.Video{ID: "video", DriveID: "google", FileID: "file", Ext: "ts"})
	userID := createSessionUser(t, cat)
	login := seedSession(t, cat, "login", userID)
	otherLogin := seedSession(t, cat, "other-login", userID)

	var mediaCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaCalls.Add(1)
		if r.URL.Query().Get("sig") != "private" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("invalid upstream request")
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-2/10")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("mp4"))
		}
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	d := &apiUAFilePlaybackDrive{apiPlaybackDrive: apiPlaybackDrive{sources: []drives.PlaybackSource{{
		ID: "cloud-22", Label: "720p", Kind: "transcoded", Protocol: "file", Status: "ready", MediaType: "video/mp4",
		Link:      &drives.StreamLink{URL: upstream.URL + "/movie?sig=private", Expires: now.Add(time.Hour)},
		FileRelay: &drives.FileRelay{AllowedHosts: []string{u.Host}},
	}}}}
	lower := d.sources[0]
	lower.ID, lower.Label = "cloud-18", "360p"
	d.sources = append(d.sources, lower)

	registry := proxy.NewRegistry()
	registry.Set("google", d)
	s := &Server{Catalog: cat, Proxy: proxy.New(registry), shareNow: func() time.Time { return now }}
	router := chi.NewRouter()
	s.RegisterRoutes(router, &auth.Authenticator{Catalog: cat})

	rangeReq := func(method, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Range", "bytes=0-2")
		r.Header.Set("User-Agent", "site-browser")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	manifestRR := rangeReq(http.MethodGet, "/api/video/video/playback?source=cloud", login)
	if manifestRR.Code != http.StatusOK || strings.Contains(manifestRR.Body.String(), "sig=private") || mediaCalls.Load() != 0 {
		t.Fatalf("manifest = %d %s", manifestRR.Code, manifestRR.Body.String())
	}
	manifest := mustDecode[PlaybackManifestDTO](t, manifestRR)
	mediaURL := manifest.Sources[1].URL
	if len(manifest.Sources) != 3 || mediaURL != "/p/playback/video/cloud-22" || manifest.Sources[1].Protocol != "file" {
		t.Fatalf("manifest = %+v", manifest)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if w := rangeReq(method, mediaURL, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s = %d", method, w.Code)
		}
		if w := rangeReq(method, mediaURL, login); w.Code != http.StatusPartialContent {
			t.Fatalf("auth %s = %d", method, w.Code)
		}
	}
	if w := rangeReq(http.MethodGet, "/p/playback/video/original", login); w.Code != http.StatusNotFound {
		t.Fatalf("original via playback = %d", w.Code)
	}

	consumed, shareCookie := createAndClaimShare(t, router, "video", login)
	shared := mustDecode[PlaybackManifestDTO](t, rangeReq(http.MethodGet, consumed.Video.PlaybackURL+"?source=cloud", shareCookie))
	sharedMedia := shared.Sources[1].URL
	if sharedMedia != "/p/share/"+consumed.ShareID+"/playback/cloud-22" {
		t.Fatalf("shared media = %s", sharedMedia)
	}
	if w := rangeReq(http.MethodGet, sharedMedia, nil); w.Code != http.StatusNotFound {
		t.Fatalf("unclaimed share = %d", w.Code)
	}
	if w := rangeReq(http.MethodGet, sharedMedia, otherLogin); w.Code != http.StatusNotFound {
		t.Fatalf("other user on share = %d", w.Code)
	}
	if w := rangeReq(http.MethodGet, sharedMedia, shareCookie); w.Code != http.StatusPartialContent {
		t.Fatalf("shared media = %d", w.Code)
	}

	// Redirect delivery still enforces auth and avoids proxying bytes.
	d.sources[0].Link.ClientRedirectSafe = true
	s.Proxy.InvalidateDrive("google")
	before := mediaCalls.Load()
	for path, cookie := range map[string]*http.Cookie{mediaURL: login, sharedMedia: shareCookie} {
		w := rangeReq(http.MethodGet, path, cookie)
		if w.Code != http.StatusFound || w.Header().Get("Location") != d.sources[0].Link.URL {
			t.Fatalf("redirect %s = %d %v", path, w.Code, w.Header())
		}
	}
	if mediaCalls.Load() != before {
		t.Fatal("redirect transferred media bytes")
	}

	// Disappeared rendition returns 410 playback_source_expired rather than 401/404.
	d.sources = []drives.PlaybackSource{lower}
	s.Proxy.InvalidateDriveLinks("google")
	for _, tc := range []struct {
		media, meta string
		cookie      *http.Cookie
	}{
		{mediaURL, "/api/video/video/playback", login},
		{sharedMedia, consumed.Video.PlaybackURL, shareCookie},
	} {
		w := rangeReq(http.MethodGet, tc.media, tc.cookie)
		payload := mustDecode[map[string]string](t, w)
		if w.Code != http.StatusGone || payload["code"] != "playback_source_expired" {
			t.Fatalf("stale rendition = %d %s", w.Code, w.Body.String())
		}
		updated := mustDecode[PlaybackManifestDTO](t, rangeReq(http.MethodGet, tc.meta+"?source=cloud-22&refresh=1", tc.cookie))
		if len(updated.Sources) != 2 || updated.Sources[1].ID != lower.ID {
			t.Fatalf("refreshed manifest = %+v", updated)
		}
	}
}
