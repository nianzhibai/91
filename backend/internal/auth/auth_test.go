package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func openTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func createTestUser(t *testing.T, cat *catalog.Catalog, username, password, role string) int64 {
	t.Helper()
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	id, err := cat.CreateUser(context.Background(), username, hash, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func loginRequest(ip string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{}`))
	req.RemoteAddr = ip + ":12345"
	return req
}

func responseCookie(t *testing.T, rr *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range rr.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("response cookie %q not found", name)
	return nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func TestLoginBanPersistsSharesCountsAndResetsOnStartup(t *testing.T) {
	cat := openTestCatalog(t)
	createTestUser(t, cat, "admin", "secret", "admin")
	now := time.Unix(1_700_000_000, 0)
	newAuthr := func() *Authenticator { return &Authenticator{Catalog: cat, Now: func() time.Time { return now }} }

	// Separate Authenticator instances share failure counts and ban at threshold.
	for i := 0; i < loginFailThreshold; i++ {
		role, err := newAuthr().UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.10"), "admin", "wrong")
		if role != "" {
			t.Fatalf("failure %d returned role %q", i+1, role)
		}
		if i < loginFailThreshold-1 && err != nil {
			t.Fatalf("failure %d error = %v", i+1, err)
		}
		if i == loginFailThreshold-1 && !errors.Is(err, ErrLoginIPBanned) {
			t.Fatalf("threshold failure error = %v, want ErrLoginIPBanned", err)
		}
	}
	if banned, err := cat.IsLoginIPBanned(context.Background(), "203.0.113.10"); err != nil || !banned {
		t.Fatalf("ban persisted=%v err=%v", banned, err)
	}

	// Ban survives past fail window until ResetLoginProtection on startup.
	now = now.Add(loginFailWindow * 2)
	if role, err := newAuthr().UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.10"), "admin", "secret"); role != "" || !errors.Is(err, ErrLoginIPBanned) {
		t.Fatalf("banned ip login role=%q err=%v, want ErrLoginIPBanned", role, err)
	}
	if err := cat.ResetLoginProtection(context.Background()); err != nil {
		t.Fatal(err)
	}
	authr := newAuthr()
	for i := 0; i < loginFailThreshold-1; i++ {
		if role, err := authr.UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.10"), "admin", "wrong"); err != nil || role != "" {
			t.Fatalf("post-reset failure %d role=%q err=%v", i+1, role, err)
		}
	}
	// Successful login clears the accumulated failure window.
	if role, err := authr.UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.10"), "admin", "secret"); err != nil || role != "admin" {
		t.Fatalf("login after reset role=%q err=%v", role, err)
	}
	if role, err := authr.UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.10"), "admin", "wrong"); err != nil || role != "" {
		t.Fatalf("failure after successful login role=%q err=%v", role, err)
	}
}

func TestLoginBanUsesTrustedProxyClientIP(t *testing.T) {
	cat := openTestCatalog(t)
	createTestUser(t, cat, "admin", "secret", "admin")
	authr := &Authenticator{Catalog: cat}
	const forwardedIP = "203.0.113.12"

	for i := 0; i < loginFailThreshold; i++ {
		req := loginRequest("127.0.0.1")
		req.Header.Set("X-Forwarded-For", forwardedIP)
		role, err := authr.UserLogin(httptest.NewRecorder(), req, "admin", "wrong")
		if role != "" || (i < loginFailThreshold-1 && err != nil) || (i == loginFailThreshold-1 && !errors.Is(err, ErrLoginIPBanned)) {
			t.Fatalf("attempt %d: role=%q err=%v", i+1, role, err)
		}
	}
	if banned, err := cat.IsLoginIPBanned(context.Background(), forwardedIP); err != nil || !banned {
		t.Fatalf("forwarded IP banned=%v err=%v", banned, err)
	}
	if banned, err := cat.IsLoginIPBanned(context.Background(), "127.0.0.1"); err != nil || banned {
		t.Fatalf("loopback proxy banned=%v err=%v", banned, err)
	}
}

func TestSessionLifecycleRenewalAndOpaqueIdentity(t *testing.T) {
	ctx := context.Background()
	cat := openTestCatalog(t)
	createTestUser(t, cat, "admin", "secret", "admin")
	now := time.Now().Truncate(time.Millisecond)
	authr := &Authenticator{Catalog: cat, Now: func() time.Time { return now }}

	rr := httptest.NewRecorder()
	if role, err := authr.UserLogin(rr, loginRequest("203.0.113.12"), "admin", "secret"); err != nil || role != "admin" {
		t.Fatalf("login role=%q err=%v", role, err)
	}
	cookie := responseCookie(t, rr, sessionCookie)
	initialExpiry := now.Add(sessionTTL)
	if absDuration(cookie.Expires.Sub(initialExpiry)) > time.Second {
		t.Fatalf("cookie expires at %s, want around %s", cookie.Expires, initialExpiry)
	}
	session, found, err := cat.GetSession(ctx, cookie.Value)
	if err != nil || !found || absDuration(session.ExpiresAt.Sub(initialExpiry)) > time.Second {
		t.Fatalf("db session = %+v found=%v err=%v", session, found, err)
	}

	callRequired := func() (*httptest.ResponseRecorder, string) {
		var identity string
		req := httptest.NewRequest(http.MethodGet, "/api/home", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie.Value})
		res := httptest.NewRecorder()
		authr.Required(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ok bool
			identity, ok = SessionIdentityFromContext(r.Context())
			if !ok {
				t.Error("missing session identity in context")
			}
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(res, req)
		return res, identity
	}

	// More than half TTL remaining: opaque identity provided, no renewal cookie.
	res, identity := callRequired()
	if res.Code != http.StatusNoContent || len(res.Result().Cookies()) != 0 {
		t.Fatalf("fresh session status=%d cookies=%#v", res.Code, res.Result().Cookies())
	}
	if identity == "" || identity == cookie.Value || strings.Contains(identity, cookie.Value) {
		t.Fatalf("session identity exposed raw token: %q", identity)
	}

	// Less than half TTL remaining: renews both cookie and DB expiration.
	now = now.Add(sessionTTL - sessionRenewBefore + time.Minute)
	res, _ = callRequired()
	if res.Code != http.StatusNoContent {
		t.Fatalf("renew status = %d, want 204", res.Code)
	}
	expectedRenewed := now.Add(sessionTTL)
	renewCookie := responseCookie(t, res, sessionCookie)
	if absDuration(renewCookie.Expires.Sub(expectedRenewed)) > time.Second {
		t.Fatalf("renewed cookie expires at %s, want %s", renewCookie.Expires, expectedRenewed)
	}
	session, found, err = cat.GetSession(ctx, cookie.Value)
	if err != nil || !found || !session.ExpiresAt.Equal(expectedRenewed) {
		t.Fatalf("renewed db session = %+v found=%v err=%v", session, found, err)
	}
}

func TestRequiredRejectsInvalidatedAndLegacySessions(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/catalog.db"
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	authr := &Authenticator{Catalog: cat}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	// Cross-process password reset (separate Catalog handle) must revoke an active session immediately.
	resetID := createTestUser(t, cat, "reset-admin", "secret123", "admin")
	resetLogin := httptest.NewRecorder()
	if role, err := authr.UserLogin(resetLogin, loginRequest("203.0.113.29"), "reset-admin", "secret123"); err != nil || role != "admin" {
		t.Fatalf("login role=%q err=%v", role, err)
	}
	resetCookie := responseCookie(t, resetLogin, sessionCookie)
	warmReq := httptest.NewRequest(http.MethodGet, "/api/home", nil)
	warmReq.AddCookie(resetCookie)
	warmRes := httptest.NewRecorder()
	authr.AdminRequired(next).ServeHTTP(warmRes, warmReq)
	if warmRes.Code != http.StatusNoContent {
		t.Fatalf("pre-reset status = %d, want 204", warmRes.Code)
	}
	otherCat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatalf("open second catalog: %v", err)
	}
	newHash, err := HashPassword("new-secret123")
	if err != nil {
		t.Fatal(err)
	}
	if err := otherCat.UpdateUserPassword(ctx, resetID, newHash); err != nil {
		_ = otherCat.Close()
		t.Fatal(err)
	}
	_ = otherCat.Close()
	postResetReq := httptest.NewRequest(http.MethodGet, "/api/home", nil)
	postResetReq.AddCookie(resetCookie)
	postResetRes := httptest.NewRecorder()
	authr.AdminRequired(next).ServeHTTP(postResetRes, postResetReq)
	if postResetRes.Code != http.StatusUnauthorized {
		t.Fatalf("post-reset status = %d, want 401", postResetRes.Code)
	}

	bannedID := createTestUser(t, cat, "banned-viewer", "secret123", "user")
	rr := httptest.NewRecorder()
	if role, err := authr.UserLogin(rr, loginRequest("203.0.113.30"), "banned-viewer", "secret123"); err != nil || role != "user" {
		t.Fatalf("login role=%q err=%v", role, err)
	}
	if err := cat.SetUserBanned(ctx, bannedID, true); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/home", nil)
	req.AddCookie(responseCookie(t, rr, sessionCookie))
	res := httptest.NewRecorder()
	authr.Required(next).ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("banned user status = %d, want 403", res.Code)
	}

	deletedID := createTestUser(t, cat, "deleted-viewer", "secret123", "user")
	rr = httptest.NewRecorder()
	if role, err := authr.UserLogin(rr, loginRequest("203.0.113.31"), "deleted-viewer", "secret123"); err != nil || role != "user" {
		t.Fatalf("login role=%q err=%v", role, err)
	}
	if err := cat.DeleteUser(ctx, deletedID); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/home", nil)
	req.AddCookie(responseCookie(t, rr, sessionCookie))
	res = httptest.NewRecorder()
	authr.Required(next).ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("deleted user status = %d, want 401", res.Code)
	}

	// Legacy user_id=0 session is rejected across ValidateRequest, CheckCurrentPassword, and middlewares.
	if err := cat.CreateSession(ctx, "legacy-token", time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	legacyReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	legacyReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: "legacy-token"})
	if ok, _, err := authr.ValidateRequest(httptest.NewRecorder(), legacyReq); err != nil || ok {
		t.Fatalf("legacy session accepted: ok=%v err=%v", ok, err)
	}
	if ok, err := authr.CheckCurrentPassword(legacyReq, "legacy-secret"); err != nil || ok {
		t.Fatalf("legacy password accepted: ok=%v err=%v", ok, err)
	}
	for _, mw := range []func(http.Handler) http.Handler{authr.Required, authr.AdminRequired} {
		res := httptest.NewRecorder()
		mw(next).ServeHTTP(res, legacyReq)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("legacy middleware status = %d, want 401", res.Code)
		}
	}
}

func TestUserLoginRejectsUnknownOrDefaultCredentialsAndChecksCurrentPassword(t *testing.T) {
	cat := openTestCatalog(t)
	authr := &Authenticator{Catalog: cat}

	// Empty database must not accept default credentials.
	emptyRes := httptest.NewRecorder()
	if role, err := authr.UserLogin(emptyRes, loginRequest("203.0.113.50"), "admin", "admin123"); err != nil || role != "" || len(emptyRes.Result().Cookies()) != 0 {
		t.Fatalf("default login on empty db: role=%q err=%v", role, err)
	}

	createTestUser(t, cat, "database-admin", "database-secret", "admin")
	if role, err := authr.UserLogin(httptest.NewRecorder(), loginRequest("203.0.113.32"), "missing-user", "secret"); err != nil || role != "" {
		t.Fatalf("missing user login: role=%q err=%v", role, err)
	}

	loginRes := httptest.NewRecorder()
	if role, err := authr.UserLogin(loginRes, loginRequest("203.0.113.33"), "database-admin", "database-secret"); err != nil || role != "admin" {
		t.Fatalf("admin login role=%q err=%v", role, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/backups/example/restore", nil)
	req.AddCookie(responseCookie(t, loginRes, sessionCookie))
	if ok, err := authr.CheckCurrentPassword(req, "database-secret"); err != nil || !ok {
		t.Fatalf("current password check ok=%v err=%v", ok, err)
	}
	if ok, err := authr.CheckCurrentPassword(req, "wrong-secret"); err != nil || ok {
		t.Fatalf("wrong current password ok=%v err=%v", ok, err)
	}
}

func TestAuthMiddlewareReturnsServiceUnavailableWhenCatalogFails(t *testing.T) {
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	authr := &Authenticator{Catalog: cat}
	for _, tc := range []struct {
		name string
		wrap func(http.Handler) http.Handler
	}{
		{"required", authr.Required},
		{"admin required", authr.AdminRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			req := httptest.NewRequest(http.MethodGet, "/api/home", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "valid-looking-token"})
			res := httptest.NewRecorder()
			tc.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })).ServeHTTP(res, req)
			if called || res.Code != http.StatusServiceUnavailable {
				t.Fatalf("called=%v status=%d body=%s", called, res.Code, res.Body.String())
			}
			if strings.Contains(res.Body.String(), "database") || strings.Contains(res.Body.String(), "interrupted") {
				t.Fatalf("response exposed catalog error: %q", res.Body.String())
			}
		})
	}
}

func TestSessionCookieSetsSecureAdaptively(t *testing.T) {
	tests := []struct {
		name           string
		remoteIP       string
		directTLS      bool
		forwardedProto string
		wantSecure     bool
	}{
		{"trusted proxy https", "127.0.0.1", false, "https", true},
		{"direct TLS", "198.51.100.20", true, "", true},
		{"public http ignores spoofed header", "198.51.100.20", false, "https", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat := openTestCatalog(t)
			createTestUser(t, cat, "admin", "secret", "admin")
			now := time.Unix(1_700_000_000, 0)
			authr := &Authenticator{Catalog: cat, Now: func() time.Time { return now }}
			applyTransport := func(req *http.Request) {
				req.RemoteAddr = tt.remoteIP + ":12345"
				if tt.directTLS {
					req.TLS = &tls.ConnectionState{}
				}
				if tt.forwardedProto != "" {
					req.Header.Set("X-Forwarded-Proto", tt.forwardedProto)
				}
			}
			checkCookie := func(phase string, c *http.Cookie) {
				if c.Secure != tt.wantSecure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
					t.Fatalf("%s cookie = %+v, want Secure=%v HttpOnly=true SameSite=Lax", phase, c, tt.wantSecure)
				}
			}

			loginReq := loginRequest(tt.remoteIP)
			applyTransport(loginReq)
			loginRes := httptest.NewRecorder()
			if role, err := authr.UserLogin(loginRes, loginReq, "admin", "secret"); err != nil || role != "admin" {
				t.Fatalf("UserLogin = (%q, %v)", role, err)
			}
			loginCookie := responseCookie(t, loginRes, sessionCookie)
			checkCookie("login", loginCookie)

			now = now.Add(sessionTTL - sessionRenewBefore + time.Minute)
			renewReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
			applyTransport(renewReq)
			renewReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: loginCookie.Value})
			renewRes := httptest.NewRecorder()
			if ok, _, err := authr.ValidateRequest(renewRes, renewReq); err != nil || !ok {
				t.Fatalf("ValidateRequest = (%v, %v)", ok, err)
			}
			checkCookie("renew", responseCookie(t, renewRes, sessionCookie))

			logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
			applyTransport(logoutReq)
			logoutReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: loginCookie.Value})
			logoutRes := httptest.NewRecorder()
			authr.Logout(logoutRes, logoutReq)
			logoutCookie := responseCookie(t, logoutRes, sessionCookie)
			checkCookie("logout", logoutCookie)
			if logoutCookie.MaxAge >= 0 {
				t.Fatalf("logout cookie MaxAge = %d, want < 0", logoutCookie.MaxAge)
			}
		})
	}
}
