package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/subtitles"
)

func TestOneTimeShareRouteClaimsOnceAndStreamsWithoutLogin(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	uploadDir := t.TempDir()
	const fileName, fileBody = "shared.mp4", "video-bytes"
	if err := os.WriteFile(filepath.Join(uploadDir, fileName), []byte(fileBody), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	seedVideo(t, cat, &catalog.Video{ID: "video-1", DriveID: localUploadDriveID, FileID: fileName, Title: "Shared video", PublishedAt: now})
	login := seedSession(t, cat, "authenticated-session", createSessionUser(t, cat))

	subtitleUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/shared.srt" {
			t.Fatalf("subtitle upstream path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("shared subtitle"))
	}))
	defer subtitleUpstream.Close()

	server := &Server{
		Catalog: cat,
		Proxy:   proxy.New(proxy.NewRegistry()),
		SubtitleClient: &apiFakeSubtitleClient{subtitles: []subtitles.Subtitle{
			{Name: "简体中文", Ext: "srt", Language: "zh-CN", URL: subtitleUpstream.URL + "/shared.srt"},
		}},
		UploadDir: uploadDir,
		shareNow:  func() time.Time { return now },
	}
	router := chi.NewRouter()
	server.RegisterRoutes(router, &auth.Authenticator{Catalog: cat})

	if rr := doReq(router, http.MethodPost, "/api/video/video-1/share", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth create = %d, want 401", rr.Code)
	}

	createRR := doReq(router, http.MethodPost, "/api/video/video-1/share", "", login)
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", createRR.Code, createRR.Body.String())
	}
	created := mustDecode[createVideoShareResponse](t, createRR)
	if !strings.HasPrefix(created.URL, "/share#") {
		t.Fatalf("share URL = %q", created.URL)
	}
	token := strings.TrimPrefix(created.URL, "/share#")

	consumeRR := httptest.NewRecorder()
	router.ServeHTTP(consumeRR, newConsumeShareRequest(token))
	if consumeRR.Code != http.StatusOK {
		t.Fatalf("consume = %d %s", consumeRR.Code, consumeRR.Body.String())
	}
	consumed := mustDecode[consumeVideoShareResponse](t, consumeRR)
	wantStream := "/p/share/" + consumed.ShareID + "/stream"
	if consumed.ShareID == "" || consumed.Video.VideoSrc != wantStream {
		t.Fatalf("consumed = %+v", consumed)
	}
	shareCookie := responseCookieByName(t, consumeRR, videoShareCookieName)
	if !shareCookie.HttpOnly || shareCookie.MaxAge != int(videoShareSessionTTL.Seconds()) {
		t.Fatalf("share cookie = %#v", shareCookie)
	}

	// Playback manifest requires the claimed share cookie.
	if rr := doReq(router, http.MethodGet, consumed.Video.PlaybackURL, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("unclaimed playback = %d", rr.Code)
	}
	if manifest := mustDecode[PlaybackManifestDTO](t, doReq(router, http.MethodGet, consumed.Video.PlaybackURL, "", shareCookie)); len(manifest.Sources) == 0 || manifest.Sources[0].URL != wantStream {
		t.Fatalf("share playback = %+v", manifest)
	}

	// Burn-after-view: second browser and same-browser retries both receive 410 Gone.
	for _, cookie := range []*http.Cookie{nil, shareCookie} {
		req := newConsumeShareRequest(token)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusGone {
			t.Fatalf("repeat consume (cookie=%v) = %d, want 410", cookie != nil, rr.Code)
		}
	}

	// Stream, range, and subtitles require share cookie.
	if rr := doReq(router, http.MethodGet, wantStream, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("stream without cookie = %d", rr.Code)
	}
	if rr := doReq(router, http.MethodGet, wantStream, "", shareCookie); rr.Code != http.StatusOK || rr.Body.String() != fileBody {
		t.Fatalf("shared stream = %d %q", rr.Code, rr.Body.String())
	}
	rangeReq := httptest.NewRequest(http.MethodGet, wantStream, nil)
	rangeReq.AddCookie(shareCookie)
	rangeReq.Header.Set("Range", "bytes=0-4")
	rangeRR := httptest.NewRecorder()
	router.ServeHTTP(rangeRR, rangeReq)
	if rangeRR.Code != http.StatusPartialContent || rangeRR.Body.String() != "video" {
		t.Fatalf("shared range = %d %q", rangeRR.Code, rangeRR.Body.String())
	}

	wantSubURL := "/p/share/" + consumed.ShareID + "/subtitle/0"
	subList := mustDecode[[]SubtitleDTO](t, doReq(router, http.MethodGet, "/api/share/"+consumed.ShareID+"/subtitles", "", shareCookie))
	if len(subList) != 1 || subList[0].URL != wantSubURL {
		t.Fatalf("shared subtitles = %+v", subList)
	}
	if rr := doReq(router, http.MethodGet, wantSubURL, "", shareCookie); rr.Code != http.StatusOK || rr.Body.String() != "shared subtitle" {
		t.Fatalf("shared subtitle proxy = %d %q", rr.Code, rr.Body.String())
	}

	// Expiry revokes share playback.
	now = now.Add(videoShareSessionTTL)
	if rr := doReq(router, http.MethodGet, wantStream, "", shareCookie); rr.Code != http.StatusNotFound {
		t.Fatalf("expired stream = %d, want 404", rr.Code)
	}
}
