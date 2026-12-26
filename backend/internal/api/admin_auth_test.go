package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestSetupPersistsOnlyInDatabaseAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const source = "# unchanged configuration\nserver:\n  listen: ':8080'\n"
	server, configPath := newConfigAPIForTest(t, source)
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	server.Catalog = cat
	server.Auth = &auth.Authenticator{Catalog: cat}

	assertSetupRequired := func(want bool) {
		t.Helper()
		rr := doHandler(server.handleSetupStatus, httptest.NewRequest(http.MethodGet, "/api/auth/setup/status", nil))
		if rr.Code != http.StatusOK || mustDecode[struct{ Required bool }](t, rr).Required != want {
			t.Fatalf("setup status = %d %s, want required=%v", rr.Code, rr.Body.String(), want)
		}
	}

	assertSetupRequired(true)
	res := doHandler(server.handleSetup, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"owner","password":"secret123"}`)))
	if res.Code != http.StatusOK || len(res.Result().Cookies()) != 1 {
		t.Fatalf("setup = %d cookies=%d body=%s", res.Code, len(res.Result().Cookies()), res.Body.String())
	}
	user, err := cat.GetUserByUsername(ctx, "owner")
	if err != nil || user.Role != "admin" || user.Password == "secret123" {
		t.Fatalf("stored admin = %+v err=%v", user, err)
	}
	if valid, uid, err := cat.ValidateSession(ctx, res.Result().Cookies()[0].Value); err != nil || !valid || uid != user.ID {
		t.Fatalf("session valid=%v uid=%d err=%v", valid, uid, err)
	}

	// Reopen DB to simulate restart; login works, repeat setup is 409, config.yaml unchanged.
	_ = cat.Close()
	cat, err = catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	server.Catalog = cat
	server.Auth = &auth.Authenticator{Catalog: cat}
	assertSetupRequired(false)
	if rr := doHandler(server.handleLogin, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"owner","password":"secret123"}`))); rr.Code != http.StatusOK {
		t.Fatalf("restarted login = %d %s", rr.Code, rr.Body.String())
	}
	if rr := doHandler(server.handleSetup, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"other","password":"different"}`))); rr.Code != http.StatusConflict {
		t.Fatalf("repeat setup = %d, want 409", rr.Code)
	}
	if written, _ := os.ReadFile(configPath); string(written) != source {
		t.Fatal("setup or login mutated config.yaml")
	}

	// Deleting the admin account must not reopen initial setup.
	if err := cat.DeleteUser(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	assertSetupRequired(false)
	if rr := doHandler(server.handleSetup, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"other","password":"different"}`))); rr.Code != http.StatusConflict {
		t.Fatalf("setup after admin deletion = %d, want 409", rr.Code)
	}
}

func TestConcurrentSetupRequestsReturnOneSuccess(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	server := &AdminServer{Catalog: cat, Auth: &auth.Authenticator{Catalog: cat}}
	responses := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, username := range []string{"first", "second"} {
		responses[i] = httptest.NewRecorder()
		wg.Add(1)
		go func(res *httptest.ResponseRecorder, name string) {
			defer wg.Done()
			<-start
			server.handleSetup(res, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"`+name+`","password":"secret123"}`)))
		}(responses[i], username)
	}
	close(start)
	wg.Wait()
	statuses := map[int]int{}
	for _, res := range responses {
		statuses[res.Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("concurrent setup statuses = %v", statuses)
	}
}

func TestPasswordValidationOnSetupAndUserCreation(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	server := &AdminServer{Catalog: cat, Auth: &auth.Authenticator{Catalog: cat}}
	for _, password := range []string{"short", "seven77", strings.Repeat("x", 65), strings.Repeat("密", 25)} {
		if rr := doHandler(server.handleSetup, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"owner","password":"`+password+`"}`))); rr.Code != http.StatusBadRequest {
			t.Fatalf("setup password %q = %d, want 400", password, rr.Code)
		}
		if rr := doHandler(server.handleCreateUser, httptest.NewRequest(http.MethodPost, "/admin/api/users", strings.NewReader(`{"username":"viewer","password":"`+password+`"}`))); rr.Code != http.StatusBadRequest {
			t.Fatalf("create user password %q = %d, want 400", password, rr.Code)
		}
	}
	statusRR := doHandler(server.handleSetupStatus, httptest.NewRequest(http.MethodGet, "/api/auth/setup/status", nil))
	if !mustDecode[struct{ Required bool }](t, statusRR).Required {
		t.Fatal("invalid passwords initialized setup")
	}
}

func TestAuthEndpointsFailClosedWhenCatalogUnavailable(t *testing.T) {
	t.Parallel()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()
	server := &AdminServer{Catalog: cat, Auth: &auth.Authenticator{Catalog: cat}}

	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.AddCookie(&http.Cookie{Name: "vs_admin", Value: "token"})
	for _, tc := range []struct {
		name string
		fn   http.HandlerFunc
		req  *http.Request
	}{
		{"setup/status", server.handleSetupStatus, httptest.NewRequest(http.MethodGet, "/api/auth/setup/status", nil)},
		{"setup", server.handleSetup, httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"owner","password":"secret123"}`))},
		{"login", server.handleLogin, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"secret"}`))},
		{"me", server.handleMe, meReq},
	} {
		rr := doHandler(tc.fn, tc.req)
		if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), "database") || strings.Contains(rr.Body.String(), "interrupted") {
			t.Fatalf("%s: status=%d body=%q", tc.name, rr.Code, rr.Body.String())
		}
	}
}

func TestLoginSecurityPreconditionAndIPBanUnban(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	server := &AdminServer{Catalog: cat, Auth: &auth.Authenticator{Catalog: cat}}

	// Login before initial setup returns 428 Precondition Required.
	if rr := doHandler(server.handleLogin, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"admin123"}`))); rr.Code != http.StatusPreconditionRequired {
		t.Fatalf("pre-setup login = %d, want 428", rr.Code)
	}

	createSessionUser(t, cat)
	const ip = "203.0.113.30"
	for range 3 {
		if _, err := cat.RecordLoginAttempt(ctx, ip, false, time.Now(), 30*time.Minute, 3); err != nil {
			t.Fatal(err)
		}
	}
	loginFromIP := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"missing","password":"wrong"}`))
		req.RemoteAddr = ip + ":12345"
		return doHandler(server.handleLogin, req)
	}
	if rr := loginFromIP(); rr.Code != http.StatusForbidden {
		t.Fatalf("banned IP login = %d, want 403", rr.Code)
	}

	// Unban resets failure count so 3 more failures are needed to ban again.
	if rr := doHandler(server.handleUnbanIP, requestWithRouteParam(http.MethodDelete, "/admin/api/banned-ips/"+ip, "ip", ip, nil)); rr.Code != http.StatusOK {
		t.Fatalf("unban = %d %s", rr.Code, rr.Body.String())
	}
	for i := range 3 {
		want := http.StatusBadRequest
		if i == 2 {
			want = http.StatusForbidden
		}
		if rr := loginFromIP(); rr.Code != want {
			t.Fatalf("post-unban attempt %d = %d, want %d", i+1, rr.Code, want)
		}
	}
}

func TestBanUserRevokesSessionsAndProtectsLastAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	adminID := seedUser(t, cat, "owner", "admin")
	viewerID := seedUser(t, cat, "viewer", "user")
	seedSession(t, cat, "viewer-token", viewerID)

	server := &AdminServer{Catalog: cat}
	// Cannot ban last active admin.
	if rr := doHandler(server.handleBanUser, requestWithRouteParam(http.MethodPost, "/admin/api/users/1/ban", "id", strconv.FormatInt(adminID, 10), nil)); rr.Code != http.StatusBadRequest {
		t.Fatalf("ban last admin = %d, want 400", rr.Code)
	}
	// Banning viewer succeeds and deletes active session.
	if rr := doHandler(server.handleBanUser, requestWithRouteParam(http.MethodPost, "/admin/api/users/2/ban", "id", strconv.FormatInt(viewerID, 10), nil)); rr.Code != http.StatusOK {
		t.Fatalf("ban viewer = %d %s", rr.Code, rr.Body.String())
	}
	if ok, _, err := cat.ValidateSession(ctx, "viewer-token"); err != nil || ok {
		t.Fatalf("banned viewer session still valid: ok=%v err=%v", ok, err)
	}
}
