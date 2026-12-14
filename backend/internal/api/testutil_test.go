package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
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
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/subtitles"
)

func openTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() {
		if err := cat.Close(); err != nil {
			t.Errorf("close catalog: %v", err)
		}
	})
	return cat
}

func seedVideo(t *testing.T, cat *catalog.Catalog, v *catalog.Video) {
	t.Helper()
	now := time.Now()
	if v.DriveID == "" {
		v.DriveID = "drive"
	}
	if v.FileID == "" {
		v.FileID = v.ID
	}
	if v.Title == "" {
		v.Title = v.ID
	}
	if v.PublishedAt.IsZero() {
		v.PublishedAt = now
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now
	}
	if v.UpdatedAt.IsZero() {
		v.UpdatedAt = now
	}
	if err := cat.UpsertVideo(context.Background(), v); err != nil {
		t.Fatalf("seed video %s: %v", v.ID, err)
	}
}

func seedUser(t *testing.T, cat *catalog.Catalog, username, role string) int64 {
	t.Helper()
	id, err := cat.CreateUser(context.Background(), username, "unused-password-hash", role)
	if err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

func createSessionUser(t *testing.T, cat *catalog.Catalog) int64 {
	t.Helper()
	return seedUser(t, cat, "session-admin", "admin")
}

func seedSession(t *testing.T, cat *catalog.Catalog, token string, userID int64) *http.Cookie {
	t.Helper()
	if err := cat.CreateSession(context.Background(), token, time.Hour, userID); err != nil {
		t.Fatalf("create session %s: %v", token, err)
	}
	return &http.Cookie{Name: "vs_admin", Value: token}
}

func newConfigAPIForTest(t *testing.T, source string) (*AdminServer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(source), 0o640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	manager, err := config.NewManager(path)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}
	return &AdminServer{ConfigManager: manager}, path
}

func requestWithRouteParam(method, target, key, value string, body *strings.Reader) *http.Request {
	var r io.Reader
	if body != nil {
		r = body
	}
	req := httptest.NewRequest(method, target, r)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(key, value)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func requestWithVideoID(method, target, videoID string, body *strings.Reader) *http.Request {
	return requestWithRouteParam(method, target, "id", videoID, body)
}

func withUser(req *http.Request, userID int64) *http.Request {
	if userID <= 0 {
		return req
	}
	return req.WithContext(auth.WithUserID(req.Context(), userID))
}

func doReq(h http.Handler, method, target, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func doHandler(fn http.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	fn(rr, req)
	return rr
}

func mustDecode[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %T: %v; body=%s", out, err, rr.Body.String())
	}
	return out
}

func multipartUploadRequest(t *testing.T, fields map[string]string, fileName, fileContent string) *http.Request {
	t.Helper()
	return multipartFileRequest(t, "/admin/api/upload", fields, "file", fileName, fileContent)
}

func multipartFileRequest(t *testing.T, target string, fields map[string]string, fieldName, fileName, content string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile(fieldName, fileName)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func newConsumeShareRequest(token string) *http.Request {
	body, _ := json.Marshal(consumeVideoShareRequest{Token: token})
	return httptest.NewRequest(http.MethodPost, "/api/share/consume", bytes.NewReader(body))
}

func responseCookieByName(t *testing.T, rr *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range rr.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("response cookie %q not found", name)
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type apiStreamFakeDrive struct {
	localPath string
	fileID    string
}

func (d *apiStreamFakeDrive) Kind() string               { return "fake" }
func (d *apiStreamFakeDrive) ID() string                 { return "drive-1" }
func (d *apiStreamFakeDrive) Init(context.Context) error { return nil }
func (d *apiStreamFakeDrive) List(context.Context, string) ([]drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *apiStreamFakeDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *apiStreamFakeDrive) StreamURL(_ context.Context, fileID string) (*drives.StreamLink, error) {
	d.fileID = fileID
	return &drives.StreamLink{URL: d.localPath, Expires: time.Now().Add(time.Minute)}, nil
}
func (d *apiStreamFakeDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *apiStreamFakeDrive) EnsureDir(context.Context, string) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *apiStreamFakeDrive) RootID() string { return "root" }

type apiFakeSubtitleClient struct {
	subtitles     []subtitles.Subtitle
	subtitleReq   subtitles.Request
	subtitleErr   error
	subtitleCalls int
	subtitleFunc  func(int, subtitles.Request) ([]subtitles.Subtitle, error)
}

func (c *apiFakeSubtitleClient) Subtitles(_ context.Context, req subtitles.Request) ([]subtitles.Subtitle, error) {
	c.subtitleReq = req
	c.subtitleCalls++
	if c.subtitleFunc != nil {
		return c.subtitleFunc(c.subtitleCalls, req)
	}
	if c.subtitleErr != nil {
		return nil, c.subtitleErr
	}
	return c.subtitles, nil
}

type adminTestDriveConfigLease struct {
	busyReason     string
	deferred       bool
	scope          DriveConfigUpdateScope
	committedScope DriveConfigUpdateScope
	pendingApply   []func() error
	released       bool
}

func (lease *adminTestDriveConfigLease) Authorize(scope DriveConfigUpdateScope) string {
	lease.scope = scope
	return lease.busyReason
}

func (lease *adminTestDriveConfigLease) Commit(scope DriveConfigUpdateScope, apply func() error) (bool, error) {
	lease.committedScope |= scope
	if lease.deferred {
		if apply != nil {
			lease.pendingApply = append(lease.pendingApply, apply)
		}
		return true, nil
	}
	if apply == nil {
		return false, nil
	}
	return false, apply()
}

func (lease *adminTestDriveConfigLease) Release() { lease.released = true }
