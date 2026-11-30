package wopan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/OpenListTeam/wopan-sdk-go"
	"github.com/nianzhibai/91/backend/internal/drives"
)

type sdkRoundTripFunc func(*http.Request) (*http.Response, error)

func (f sdkRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSDKRequestsUseBrowserUserAgent(t *testing.T) {
	responses := map[string]string{
		sdk.KeyAppQueryUser:     `{"userId":"test-user"}`,
		sdk.KeyClassifyRule:     `{"fileTypes":{}}`,
		sdk.KeyGetZoneInfo:      `{"url":"https://upload.example.invalid"}`,
		sdk.KeyQueryAllFiles:    `{"files":[{"id":"file-id","fid":"file-fid","name":"clip.mp4","type":1,"size":123}]}`,
		sdk.KeyGetDownloadUrlV2: `{"list":[{"fid":"file-fid","downloadUrl":"https://download.example.invalid/clip.mp4"}]}`,
	}
	var calls []string
	// The SDK fixes its API host. Intercept HTTPS at the default transport so
	// this exercises the driver's complete Init path without real requests.
	previousTransport := http.DefaultTransport
	transport := previousTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.RegisterProtocol("https", sdkRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if !strings.HasPrefix(r.UserAgent(), "Mozilla/5.0 ") {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("request blocked")),
				Request:    r,
			}, nil
		}
		var request struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		data, ok := responses[request.Header.Key]
		if !ok {
			return nil, fmt.Errorf("unexpected SDK request %q", request.Header.Key)
		}
		calls = append(calls, request.Header.Key)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":` + data + `}}`)),
			Request:    r,
		}, nil
	}))
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	})

	driver := New(Config{ID: "wopan-test", AccessToken: "0123456789abcdef"})
	ctx := context.Background()
	if err := driver.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	entries, err := driver.List(ctx, "0")
	if err != nil || len(entries) != 1 || entries[0].ID != "file-fid" {
		t.Fatalf("List() = %+v, error = %v", entries, err)
	}
	link, err := driver.StreamURL(ctx, entries[0].ID)
	if err != nil || link.URL != "https://download.example.invalid/clip.mp4" {
		t.Fatalf("StreamURL() = %+v, error = %v", link, err)
	}
	wantCalls := []string{sdk.KeyAppQueryUser, sdk.KeyClassifyRule, sdk.KeyGetZoneInfo, sdk.KeyQueryAllFiles, sdk.KeyGetDownloadUrlV2}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("SDK requests = %v, want %v", calls, wantCalls)
	}
}

func TestFileToEntryUsesDirectoryIDAndFileFID(t *testing.T) {
	dir := fileToEntry(&sdk.File{
		Id:   "dir-object-id",
		Fid:  "0",
		Type: 0,
		Name: "collection",
	}, "root")
	if !dir.IsDir {
		t.Fatal("directory entry IsDir = false")
	}
	if dir.ID != "dir-object-id" {
		t.Fatalf("directory id = %q, want object id", dir.ID)
	}

	file := fileToEntry(&sdk.File{
		Id:   "file-object-id",
		Fid:  "fid/with/slash",
		Type: 1,
		Name: "clip.mp4",
		Size: 123,
	}, "dir-object-id")
	if file.IsDir {
		t.Fatal("file entry IsDir = true")
	}
	if file.ID != "fid/with/slash" {
		t.Fatalf("file id = %q, want fid for download", file.ID)
	}
}

func TestDeleteFileIDFromWopanFileUsesObjectIDForFID(t *testing.T) {
	got, ok := deleteFileIDFromWopanFile(&sdk.File{
		Id:   "file-object-id",
		Fid:  "fid/with/slash",
		Type: 1,
		Name: "clip.mp4",
		Size: 123,
	}, drives.SourceFile{
		FileID: "fid/with/slash",
		Name:   "clip.mp4",
		Size:   123,
	})
	if !ok {
		t.Fatal("delete file id not resolved")
	}
	if got != "file-object-id" {
		t.Fatalf("delete file id = %q, want object id", got)
	}
}

func TestDeleteFileIDFromWopanFileAcceptsObjectID(t *testing.T) {
	got, ok := deleteFileIDFromWopanFile(&sdk.File{
		Id:   "file-object-id",
		Fid:  "fid-1",
		Type: 1,
		Name: "clip.mp4",
		Size: 123,
	}, drives.SourceFile{
		FileID: "file-object-id",
		Name:   "clip.mp4",
		Size:   123,
	})
	if !ok {
		t.Fatal("delete file id not resolved")
	}
	if got != "file-object-id" {
		t.Fatalf("delete file id = %q, want object id", got)
	}
}

func TestDeleteFileIDFromWopanFileRejectsIDMismatch(t *testing.T) {
	if _, ok := deleteFileIDFromWopanFile(&sdk.File{
		Id:   "file-object-id",
		Fid:  "fid-1",
		Type: 1,
		Name: "clip.mp4",
		Size: 123,
	}, drives.SourceFile{
		FileID: "other-fid",
		Name:   "clip.mp4",
		Size:   123,
	}); ok {
		t.Fatal("delete file id resolved despite id mismatch")
	}
}

func TestWopanRequestErrorWrapsRateLimit(t *testing.T) {
	err := wopanRequestError("list", errors.New("request failed with status: 429 Too Many Requests"))
	var rateLimit *drives.RateLimitError
	if !errors.As(err, &rateLimit) {
		t.Fatalf("error = %T %[1]v, want RateLimitError", err)
	}
	if rateLimit.Provider != "wopan" {
		t.Fatalf("provider = %q, want wopan", rateLimit.Provider)
	}
}

func TestWopanRequestErrorLeavesNormalErrors(t *testing.T) {
	err := wopanRequestError("download url", errors.New("invalid access token"))
	var rateLimit *drives.RateLimitError
	if errors.As(err, &rateLimit) {
		t.Fatalf("error = %T %[1]v, want non-rate-limit error", err)
	}
}

func interceptDefaultHTTPSTransport(t *testing.T, fn sdkRoundTripFunc) {
	t.Helper()
	previousTransport := http.DefaultTransport
	transport := previousTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.RegisterProtocol("https", fn)
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	})
}

func jsonOKResponse(r *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func TestInitRefreshesExpiredAccessTokenOn1001(t *testing.T) {
	const (
		expiredAccess = "expired012345678"
		freshAccess   = "fresh01234567890"
		oldRefresh    = "refresh-token-old"
		newRefresh    = "refresh-token-new"
	)

	var calls []string
	interceptDefaultHTTPSTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var request struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
			Body struct {
				Param string `json:"param"`
			} `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		calls = append(calls, request.Header.Key)
		switch request.Header.Key {
		case sdk.KeyAppQueryUser:
			if r.Header.Get("Accesstoken") == expiredAccess {
				return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001","RSP_DESC":"无效的令牌！"}}`), nil
			}
			if r.Header.Get("Accesstoken") != freshAccess {
				return nil, fmt.Errorf("unexpected access token %q", r.Header.Get("Accesstoken"))
			}
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"userId":"test-user"}}}`), nil
		case sdk.KeyAppRefreshToken:
			decrypted, err := sdk.NewCrypto().UserDecrypt(request.Body.Param)
			if err != nil {
				return nil, err
			}
			var params struct {
				RefreshToken string `json:"refreshToken"`
			}
			if err := json.Unmarshal([]byte(decrypted), &params); err != nil {
				return nil, err
			}
			if params.RefreshToken != oldRefresh {
				return nil, fmt.Errorf("refreshToken = %q, want %q", params.RefreshToken, oldRefresh)
			}
			return jsonOKResponse(r, fmt.Sprintf(
				`{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"access_token":%q,"refresh_token":%q,"expires_in":3600}}}`,
				freshAccess, newRefresh,
			)), nil
		case sdk.KeyClassifyRule:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"fileTypes":{}}}}`), nil
		case sdk.KeyGetZoneInfo:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"url":"https://upload.example.invalid"}}}`), nil
		default:
			return nil, fmt.Errorf("unexpected SDK request %q", request.Header.Key)
		}
	})

	var persistedAccess, persistedRefresh string
	driver := New(Config{
		ID:           "wopan-init-refresh",
		AccessToken:  expiredAccess,
		RefreshToken: oldRefresh,
		OnTokenUpdate: func(access, refresh string) {
			persistedAccess = access
			persistedRefresh = refresh
		},
	})
	if err := driver.Init(context.Background()); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	if persistedAccess != freshAccess || persistedRefresh != newRefresh {
		t.Fatalf("persisted = (%q, %q), want (%q, %q)", persistedAccess, persistedRefresh, freshAccess, newRefresh)
	}
	wantCalls := []string{
		sdk.KeyAppQueryUser,
		sdk.KeyAppRefreshToken,
		sdk.KeyAppQueryUser,
		sdk.KeyClassifyRule,
		sdk.KeyGetZoneInfo,
	}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("SDK requests = %v, want %v", calls, wantCalls)
	}
}

func TestRuntimeRequestsRefreshOn1001AndProactivelyBeforeExpiry(t *testing.T) {
	const (
		access1  = "access1_01234567"
		access2  = "access2_01234567"
		access3  = "access3_01234567"
		refresh1 = "refresh-1"
		refresh2 = "refresh-2"
		refresh3 = "refresh-3"
	)

	currentAccess := access1
	refreshCount := 0
	var calls []string
	interceptDefaultHTTPSTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var request struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
			Body struct {
				Param string `json:"param"`
			} `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		calls = append(calls, request.Header.Key)
		switch request.Header.Key {
		case sdk.KeyAppQueryUser:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"userId":"test-user"}}}`), nil
		case sdk.KeyClassifyRule:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"fileTypes":{}}}}`), nil
		case sdk.KeyGetZoneInfo:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"url":"https://upload.example.invalid"}}}`), nil
		case sdk.KeyAppRefreshToken:
			refreshCount++
			if refreshCount == 1 {
				currentAccess = access2
				return jsonOKResponse(r, fmt.Sprintf(
					`{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"access_token":%q,"refresh_token":%q,"expires_in":3600}}}`,
					access2, refresh2,
				)), nil
			}
			currentAccess = access3
			return jsonOKResponse(r, fmt.Sprintf(
				`{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"access_token":%q,"refresh_token":%q,"expires_in":3600}}}`,
				access3, refresh3,
			)), nil
		case sdk.KeyGetDownloadUrlV2:
			if r.Header.Get("Accesstoken") != currentAccess {
				return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001","RSP_DESC":"无效的令牌！"}}`), nil
			}
			crypto := sdk.NewCrypto()
			_ = crypto.SetAccessToken(currentAccess)
			if _, err := crypto.WoHomeDecrypt(request.Body.Param); err != nil {
				return nil, fmt.Errorf("decrypt param with %s: %w", currentAccess, err)
			}
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"list":[{"fid":"fid-1","downloadUrl":"https://download.example.invalid/clip.mp4"}]}}}`), nil
		case "VideoDisplayFiles":
			if r.Header.Get("Accesstoken") != currentAccess {
				return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"1001","RSP_DESC":"无效的令牌！"}}`), nil
			}
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":[{"fid":"fid-1","m3u8":"https://hls.example.invalid/index.m3u8"}]}}`), nil
		default:
			return nil, fmt.Errorf("unexpected SDK request %q", request.Header.Key)
		}
	})

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	var updates [][2]string
	driver := New(Config{
		ID:           "wopan-runtime-refresh",
		AccessToken:  access1,
		RefreshToken: refresh1,
		OnTokenUpdate: func(access, refresh string) {
			updates = append(updates, [2]string{access, refresh})
		},
	})
	driver.now = func() time.Time { return now }

	ctx := context.Background()
	if err := driver.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Expire access1 on the upstream side; StreamURL should hit 1001, refresh, and retry.
	currentAccess = "revoked-on-server"
	link, err := driver.StreamURL(ctx, "fid-1")
	if err != nil || link.URL != "https://download.example.invalid/clip.mp4" {
		t.Fatalf("StreamURL() = %+v, error = %v", link, err)
	}
	if len(updates) != 1 || updates[0] != [2]string{access2, refresh2} {
		t.Fatalf("updates after 1001 = %v", updates)
	}

	// Advance clock into the 5-minute proactive refresh window; PlaybackSources
	// should refresh proactively before sending VideoDisplayFiles.
	now = now.Add(56 * time.Minute)
	calls = nil
	sources, err := driver.PlaybackSources(ctx, "fid-1")
	if err != nil || len(sources) != 1 || sources[0].Link.URL != "https://hls.example.invalid/index.m3u8" {
		t.Fatalf("PlaybackSources() = %+v, error = %v", sources, err)
	}
	wantProactiveCalls := []string{sdk.KeyAppRefreshToken, "VideoDisplayFiles"}
	if !slices.Equal(calls, wantProactiveCalls) {
		t.Fatalf("proactive calls = %v, want %v", calls, wantProactiveCalls)
	}
	if len(updates) != 2 || updates[1] != [2]string{access3, refresh3} {
		t.Fatalf("updates after proactive refresh = %v", updates)
	}
}

func TestUploadRefreshesTokenAndRewindsTempFileOn1001(t *testing.T) {
	const (
		expiredAccess = "expired_upload01"
		freshAccess   = "fresh_upload0123"
		oldRefresh    = "refresh-upload-old"
		payload       = "video-stream-payload-bytes"
	)

	uploadAttempts := 0
	interceptDefaultHTTPSTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if strings.Contains(r.URL.Path, sdk.KeyUpload2C) {
			uploadAttempts++
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return nil, err
			}
			file, _, err := r.FormFile("file")
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(file)
			_ = file.Close()
			if err != nil {
				return nil, err
			}
			if string(body) != payload {
				return nil, fmt.Errorf("upload attempt %d body = %q, want %q", uploadAttempts, string(body), payload)
			}
			if r.FormValue("accessToken") == expiredAccess {
				return jsonOKResponse(r, `{"code":"1001","msg":"无效的令牌！"}`), nil
			}
			if r.FormValue("accessToken") != freshAccess {
				return nil, fmt.Errorf("upload accessToken = %q, want %q", r.FormValue("accessToken"), freshAccess)
			}
			return jsonOKResponse(r, `{"code":"0000","data":{"fid":"uploaded-fid"}}`), nil
		}

		var request struct {
			Header struct {
				Key string `json:"key"`
			} `json:"header"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		switch request.Header.Key {
		case sdk.KeyAppQueryUser:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"userId":"test-user"}}}`), nil
		case sdk.KeyClassifyRule:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"fileTypes":{}}}}`), nil
		case sdk.KeyGetZoneInfo:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"url":"https://upload.example.invalid"}}}`), nil
		case sdk.KeyAppRefreshToken:
			// Omit refresh_token to verify the existing refresh token is preserved.
			return jsonOKResponse(r, fmt.Sprintf(
				`{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"access_token":%q,"expires_in":3600}}}`,
				freshAccess,
			)), nil
		case sdk.KeyQueryAllFiles:
			return jsonOKResponse(r, `{"STATUS":"200","RSP":{"RSP_CODE":"0000","DATA":{"files":[{"id":"obj-1","fid":"uploaded-fid","name":"clip.mp4","type":1,"size":26}]}}}`), nil
		default:
			return nil, fmt.Errorf("unexpected SDK request %q", request.Header.Key)
		}
	})

	var persistedAccess, persistedRefresh string
	driver := New(Config{
		ID:            "wopan-upload-refresh",
		AccessToken:   expiredAccess,
		RefreshToken:  oldRefresh,
		UploadTempDir: t.TempDir(),
		OnTokenUpdate: func(access, refresh string) {
			persistedAccess = access
			persistedRefresh = refresh
		},
	})
	ctx := context.Background()
	if err := driver.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	fid, err := driver.Upload(ctx, "0", "clip.mp4", bytes.NewBufferString(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	if fid != "uploaded-fid" {
		t.Fatalf("fid = %q, want uploaded-fid", fid)
	}
	if uploadAttempts != 2 {
		t.Fatalf("uploadAttempts = %d, want 2", uploadAttempts)
	}
	if persistedAccess != freshAccess || persistedRefresh != oldRefresh {
		t.Fatalf("persisted = (%q, %q), want (%q, %q)", persistedAccess, persistedRefresh, freshAccess, oldRefresh)
	}
}
