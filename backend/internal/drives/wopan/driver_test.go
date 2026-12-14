package wopan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/OpenListTeam/wopan-sdk-go"
	"github.com/nianzhibai/91/backend/internal/drives"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func interceptHTTPS(t *testing.T, fn roundTripFunc) {
	t.Helper()
	prev := http.DefaultTransport
	tr := prev.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.RegisterProtocol("https", fn)
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = prev; tr.CloseIdleConnections() })
}

func jsonResp(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func sdkOK(r *http.Request, data string) *http.Response {
	return jsonResp(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":`+data+`}}`)
}

func decodeSDKReq(r *http.Request) (key, param string, err error) {
	defer r.Body.Close()
	var req struct {
		Header struct{ Key string }   `json:"header"`
		Body   struct{ Param string } `json:"body"`
	}
	err = json.NewDecoder(r.Body).Decode(&req)
	return req.Header.Key, req.Body.Param, err
}

func handleInitKey(r *http.Request, key string) *http.Response {
	switch key {
	case sdk.KeyAppQueryUser:
		return sdkOK(r, `{"userId":"test-user"}`)
	case sdk.KeyClassifyRule:
		return sdkOK(r, `{"fileTypes":{}}`)
	case sdk.KeyGetZoneInfo:
		return sdkOK(r, `{"url":"https://upload.example.invalid"}`)
	}
	return nil
}

func TestSDKRequestsUseBrowserUserAgent(t *testing.T) {
	var calls []string
	interceptHTTPS(t, func(r *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(r.UserAgent(), "Mozilla/5.0 ") {
			return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("blocked")), Request: r}, nil
		}
		key, _, err := decodeSDKReq(r)
		if err != nil {
			return nil, err
		}
		calls = append(calls, key)
		if resp := handleInitKey(r, key); resp != nil {
			return resp, nil
		}
		switch key {
		case sdk.KeyQueryAllFiles:
			return sdkOK(r, `{"files":[{"id":"file-id","fid":"file-fid","name":"clip.mp4","type":1,"size":123}]}`), nil
		case sdk.KeyGetDownloadUrlV2:
			return sdkOK(r, `{"list":[{"fid":"file-fid","downloadUrl":"https://download.example.invalid/clip.mp4"}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected %q", key)
		}
	})

	d := New(Config{ID: "wopan-test", AccessToken: "0123456789abcdef"})
	ctx := context.Background()
	if err := d.Init(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := d.List(ctx, "0")
	link, err2 := d.StreamURL(ctx, entries[0].ID)
	if err != nil || len(entries) != 1 || entries[0].ID != "file-fid" || err2 != nil || link.URL != "https://download.example.invalid/clip.mp4" ||
		!slices.Equal(calls, []string{sdk.KeyAppQueryUser, sdk.KeyClassifyRule, sdk.KeyGetZoneInfo, sdk.KeyQueryAllFiles, sdk.KeyGetDownloadUrlV2}) {
		t.Fatalf("entries=%+v link=%+v calls=%v errs=%v/%v", entries, link, calls, err, err2)
	}
}

func TestEntryMappingDeleteIDAndErrorWrapping(t *testing.T) {
	dir := fileToEntry(&sdk.File{Id: "dir-id", Fid: "0", Type: 0, Name: "col"}, "root")
	file := fileToEntry(&sdk.File{Id: "file-id", Fid: "fid/slash", Type: 1, Name: "clip.mp4", Size: 123}, "dir-id")
	if !dir.IsDir || dir.ID != "dir-id" || file.IsDir || file.ID != "fid/slash" {
		t.Fatalf("entries = %+v / %+v", dir, file)
	}
	f := &sdk.File{Id: "file-obj", Fid: "fid/slash", Type: 1, Name: "clip.mp4", Size: 123}
	for _, tc := range []struct {
		id, want string
		ok       bool
	}{{"fid/slash", "file-obj", true}, {"file-obj", "file-obj", true}, {"other", "", false}} {
		if got, ok := deleteFileIDFromWopanFile(f, drives.SourceFile{FileID: tc.id, Name: "clip.mp4", Size: 123}); ok != tc.ok || got != tc.want {
			t.Errorf("deleteID(%q) = %q, %v", tc.id, got, ok)
		}
	}
	var rl *drives.RateLimitError
	if err := wopanRequestError("list", errors.New("status: 429 Too Many Requests")); !errors.As(err, &rl) || rl.Provider != "wopan" {
		t.Fatalf("429 = %v", err)
	}
	if err := wopanRequestError("dl", errors.New("invalid token")); errors.As(err, &rl) {
		t.Fatalf("non-429 wrapped as rate limit: %v", err)
	}
}

func TestInitRefreshesExpiredAccessTokenOn1001(t *testing.T) {
	const expA, freshA, oldR, newR = "expired012345678", "fresh01234567890", "refresh-old", "refresh-new"
	var calls []string
	interceptHTTPS(t, func(r *http.Request) (*http.Response, error) {
		key, param, err := decodeSDKReq(r)
		if err != nil {
			return nil, err
		}
		calls = append(calls, key)
		if key == sdk.KeyAppQueryUser && r.Header.Get("Accesstoken") == expA {
			return jsonResp(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001"}}`), nil
		}
		if key == sdk.KeyAppRefreshToken {
			dec, _ := sdk.NewCrypto().UserDecrypt(param)
			var p struct{ RefreshToken string }
			if err := json.Unmarshal([]byte(dec), &p); err != nil || p.RefreshToken != oldR {
				return nil, fmt.Errorf("bad refresh param: %q", p.RefreshToken)
			}
			return sdkOK(r, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, freshA, newR)), nil
		}
		if resp := handleInitKey(r, key); resp != nil {
			return resp, nil
		}
		return nil, fmt.Errorf("unexpected %q", key)
	})
	var saved [2]string
	d := New(Config{ID: "wo", AccessToken: expA, RefreshToken: oldR, OnTokenUpdate: func(a, r string) { saved = [2]string{a, r} }})
	if err := d.Init(context.Background()); err != nil || saved != [2]string{freshA, newR} || !slices.Equal(calls, []string{sdk.KeyAppQueryUser, sdk.KeyAppRefreshToken, sdk.KeyAppQueryUser, sdk.KeyClassifyRule, sdk.KeyGetZoneInfo}) {
		t.Fatalf("err=%v saved=%v calls=%v", err, saved, calls)
	}
}

func TestRuntimeRefreshOn1001AndProactivelyBeforeExpiry(t *testing.T) {
	const a1, a2, a3, r1, r2, r3 = "access1_01234567", "access2_01234567", "access3_01234567", "r1", "r2", "r3"
	curA, refN := a1, 0
	var calls []string
	interceptHTTPS(t, func(r *http.Request) (*http.Response, error) {
		key, param, err := decodeSDKReq(r)
		if err != nil {
			return nil, err
		}
		calls = append(calls, key)
		if resp := handleInitKey(r, key); resp != nil {
			return resp, nil
		}
		switch key {
		case sdk.KeyAppRefreshToken:
			refN++
			if refN == 1 {
				curA = a2
				return sdkOK(r, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, a2, r2)), nil
			}
			curA = a3
			return sdkOK(r, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, a3, r3)), nil
		case sdk.KeyGetDownloadUrlV2:
			if r.Header.Get("Accesstoken") != curA {
				return jsonResp(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001"}}`), nil
			}
			c := sdk.NewCrypto()
			_ = c.SetAccessToken(curA)
			if _, err := c.WoHomeDecrypt(param); err != nil {
				return nil, err
			}
			return sdkOK(r, `{"list":[{"fid":"fid-1","downloadUrl":"https://dl.example/clip.mp4"}]}`), nil
		case "VideoDisplayFiles":
			if r.Header.Get("Accesstoken") != curA {
				return jsonResp(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001"}}`), nil
			}
			return sdkOK(r, `[{"fid":"fid-1","m3u8":"https://hls.example/index.m3u8"}]`), nil
		default:
			return nil, fmt.Errorf("unexpected %q", key)
		}
	})

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	var updates [][2]string
	d := New(Config{ID: "wo", AccessToken: a1, RefreshToken: r1, OnTokenUpdate: func(a, r string) { updates = append(updates, [2]string{a, r}) }})
	d.now = func() time.Time { return now }
	ctx := context.Background()
	if err := d.Init(ctx); err != nil {
		t.Fatal(err)
	}
	curA = "revoked"
	if l, err := d.StreamURL(ctx, "fid-1"); err != nil || l.URL != "https://dl.example/clip.mp4" {
		t.Fatalf("StreamURL = %+v, %v", l, err)
	}
	now = now.Add(56 * time.Minute)
	calls = nil
	if s, err := d.PlaybackSources(ctx, "fid-1"); err != nil || len(s) != 1 || s[0].Link.URL != "https://hls.example/index.m3u8" || !slices.Equal(calls, []string{sdk.KeyAppRefreshToken, "VideoDisplayFiles"}) || len(updates) != 2 || updates[1] != [2]string{a3, r3} {
		t.Fatalf("proactive s=%+v calls=%v updates=%v err=%v", s, calls, updates, err)
	}
}

func TestUploadRefreshesTokenAndRewindsTempFileOn1001(t *testing.T) {
	const expA, freshA, oldR, payload = "expired_upload01", "fresh_upload0123", "refresh-old", "video-stream-payload-bytes"
	attempts := 0
	interceptHTTPS(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, sdk.KeyUpload2C) {
			defer r.Body.Close()
			attempts++
			_ = r.ParseMultipartForm(1 << 20)
			f, _, _ := r.FormFile("file")
			body, _ := io.ReadAll(f)
			_ = f.Close()
			if string(body) != payload {
				return nil, fmt.Errorf("attempt %d body=%q", attempts, body)
			}
			if r.FormValue("accessToken") == expA {
				return jsonResp(r, `{"code":"1001"}`), nil
			}
			return jsonResp(r, `{"code":"0000","data":{"fid":"uploaded-fid"}}`), nil
		}
		key, _, err := decodeSDKReq(r)
		if err != nil {
			return nil, err
		}
		if resp := handleInitKey(r, key); resp != nil {
			return resp, nil
		}
		if key == sdk.KeyAppRefreshToken {
			return sdkOK(r, fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, freshA)), nil
		}
		return sdkOK(r, `{"files":[{"id":"obj-1","fid":"uploaded-fid","name":"clip.mp4","type":1,"size":26}]}`), nil
	})
	var saved [2]string
	d := New(Config{ID: "wo", AccessToken: expA, RefreshToken: oldR, UploadTempDir: t.TempDir(), OnTokenUpdate: func(a, r string) { saved = [2]string{a, r} }})
	ctx := context.Background()
	if err := d.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if fid, err := d.Upload(ctx, "0", "clip.mp4", bytes.NewBufferString(payload), int64(len(payload))); err != nil || fid != "uploaded-fid" || attempts != 2 || saved != [2]string{freshA, oldR} {
		t.Fatalf("fid=%q att=%d saved=%v err=%v", fid, attempts, saved, err)
	}
}

func TestPlaybackSourcesAndGenerationCache(t *testing.T) {
	const token = "0123456789abcdef-test"
	crypto := sdk.NewCrypto()
	_ = crypto.SetAccessToken(token)
	d := New(Config{ID: "wo"})
	d.client = sdk.New(sdk.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		key, param, _ := decodeSDKReq(r)
		dec, err := crypto.WoHomeDecrypt(param)
		if err != nil || key != "VideoDisplayFiles" || !strings.Contains(dec, `"fid/one"`) {
			t.Fatalf("bad preview req key=%q dec=%q err=%v", key, dec, err)
		}
		return sdkOK(r, `[{"fid":"fid/one","m3u8":"https://hls.example/index.m3u8"}]`), nil
	})}))
	d.client.SetAccessToken(token)
	d.client.Phone = "user"
	ctx := context.Background()
	links, err := d.PlaybackSources(ctx, "fid/one")
	if err != nil || len(links) != 1 || links[0].Link.URL != "https://hls.example/index.m3u8" || !links[0].Link.ClientRedirectSafe {
		t.Fatalf("links = %+v, %v", links, err)
	}
	first, err := d.GenerationSource(ctx, "fid/one", false)
	if err != nil || first.Protocol != "hls" || first.Relay == nil {
		t.Fatalf("gen = %+v, %v", first, err)
	}
	first.Link.URL = "mutated"
	if cached, err := d.GenerationSource(ctx, "fid/one", false); err != nil || cached.Link.URL != links[0].Link.URL {
		t.Fatalf("cached = %+v, %v", cached, err)
	}
}

func TestQRClientGenerateAndPoll(t *testing.T) {
	polls := []string{
		`{"meta":{"code":"0000"},"result":{"state":1}}`,
		`{"meta":{"code":"0000"},"result":{"state":3,"token":"a1","refreshToken":"r1"}}`,
		`{"meta":{"code":"0000"},"result":{"state":3,"user":{"name":"demo"}}}`,
	}
	idx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.UserAgent(), "Mozilla/5.0 ") {
			http.Error(w, "blocked", 403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/QRCode/generate" {
			_, _ = io.WriteString(w, `{"meta":{"code":"0000"},"result":{"uuid":"u1","image":"iVBORw0KGgo="}}`)
			return
		}
		_, _ = io.WriteString(w, polls[idx])
		idx++
	}))
	defer srv.Close()
	c, ctx := NewQRClient(QRConfig{APIBaseURL: srv.URL + "/QRCode"}), context.Background()
	g, err1 := c.Generate(ctx)
	p1, err2 := c.Poll(ctx, "u1")
	p2, err3 := c.Poll(ctx, "u1")
	_, err4 := c.Poll(ctx, "u1")
	if err1 != nil || g.UUID != "u1" || g.QRImageDataURL != "data:image/png;base64,iVBORw0KGgo=" ||
		err2 != nil || p1.State != 1 || p1.AccessToken != "" ||
		err3 != nil || p2.State != 3 || p2.AccessToken != "a1" || p2.RefreshToken != "r1" ||
		err4 == nil || !strings.Contains(err4.Error(), "missing access_token") {
		t.Fatalf("qr g=%+v p1=%+v p2=%+v errs=%v/%v/%v/%v", g, p1, p2, err1, err2, err3, err4)
	}
}
