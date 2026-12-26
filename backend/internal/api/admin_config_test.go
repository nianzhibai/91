package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/preview"
	"github.com/nianzhibai/91/backend/internal/telegram"
)

func TestConfigYAMLGetPutETagAndRestartDetection(t *testing.T) {
	t.Parallel()
	server, path := newConfigAPIForTest(t, "# keep\nnightly:\n  start_time: \"01:00\"\ntags:\n  builtin_pack_enabled: true\nfuture:\n  value: keep\n")
	get := doHandler(server.handleGetConfigYAML, httptest.NewRequest(http.MethodGet, "/admin/api/config.yaml", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), "# keep") || get.Header().Get("ETag") == "" {
		t.Fatalf("GET config.yaml = %d etag=%q body=%s", get.Code, get.Header().Get("ETag"), get.Body.String())
	}

	candidate := "# keep\nnightly:\n  disabled: true\n  start_time: \"00:45\"\n  timezone: Asia/Shanghai\ntags:\n  builtin_pack_enabled: false\ngeneration:\n  concurrency: 3\nfuture:\n  value: keep\n"
	putReq := httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader(candidate))
	putReq.Header.Set("If-Match", get.Header().Get("ETag"))
	put := doHandler(server.handlePutConfigYAML, putReq)
	if put.Code != http.StatusOK {
		t.Fatalf("PUT live config = %d %s", put.Code, put.Body.String())
	}
	res := mustDecode[config.SaveResult](t, put)
	if res.RestartRequired || !res.Settings.NightlyDisabled || res.Settings.NightlyStartTime != "00:45" ||
		res.Settings.NightlyTimezone != "Asia/Shanghai" || res.Settings.GenerationConcurrency != 3 {
		t.Fatalf("live save result = %+v", res)
	}
	if written, _ := os.ReadFile(path); string(written) != candidate {
		t.Fatalf("written config differs:\n%s", written)
	}

	// Non-live field reports restartRequired=true.
	restartPut := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("server:\n  listen: \":9090\"\n")))
	if restartPut.Code != http.StatusOK || !mustDecode[config.SaveResult](t, restartPut).RestartRequired {
		t.Fatalf("non-live PUT = %d %s", restartPut.Code, restartPut.Body.String())
	}
}

func TestConfigYAMLPutRejectsStaleInvalidAndRetiredAdminConfig(t *testing.T) {
	t.Parallel()
	server, path := newConfigAPIForTest(t, "server:\n  listen: ':8080'\nnightly:\n  start_time: \"01:00\"\n")
	original, _ := os.ReadFile(path)

	staleReq := httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("nightly:\n  start_time: \"02:00\"\n"))
	staleReq.Header.Set("If-Match", `"stale"`)
	if rr := doHandler(server.handlePutConfigYAML, staleReq); rr.Code != http.StatusConflict {
		t.Fatalf("stale PUT = %d, want 409", rr.Code)
	}
	if rr := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("nightly:\n  start_time: \"25:00\"\n"))); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT = %d, want 400", rr.Code)
	}
	adminRR := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("server:\n  admin:\n    username: owner\n    password: secret-password\n")))
	if adminRR.Code != http.StatusBadRequest || !strings.Contains(adminRR.Body.String(), "server.admin") || strings.Contains(adminRR.Body.String(), "secret-password") {
		t.Fatalf("retired admin PUT = %d %s", adminRR.Code, adminRR.Body.String())
	}
	if written, _ := os.ReadFile(path); string(written) != string(original) {
		t.Fatal("rejected writes mutated config.yaml")
	}
}

func TestConfigCannotEnableUnavailableGPUOrModifyFile(t *testing.T) {
	t.Parallel()
	server, path := newConfigAPIForTest(t, "generation: { use_gpu: false }\n")
	server.GPU = preview.NewHardware(preview.Config{FFmpegPath: filepath.Join(t.TempDir(), "missing-ffmpeg")})
	original, _ := os.ReadFile(path)

	probe := doHandler(server.handleGPUProbe, httptest.NewRequest(http.MethodPost, "/admin/api/generation/gpu/probe", nil))
	if st := mustDecode[preview.HardwareStatus](t, probe); probe.Code != http.StatusOK || st.Available || st.Reason == "" {
		t.Fatalf("probe = %d %+v", probe.Code, st)
	}
	if rr := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("generation: { use_gpu: true }\n"))); rr.Code != http.StatusBadRequest {
		t.Fatalf("GPU enable = %d, want 400", rr.Code)
	}
	if written, _ := os.ReadFile(path); string(written) != string(original) || server.ConfigManager.LiveSettings().UseGPU {
		t.Fatal("rejected GPU setting persisted")
	}
	if state := doHandler(server.handleGPUStatus, httptest.NewRequest(http.MethodGet, "/admin/api/generation/gpu", nil)); state.Code != http.StatusOK || state.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GPU status = %d hdr=%v", state.Code, state.Header())
	}
}

func TestGlobalPreviewSwitchPublicAndRegenerationEndpoints(t *testing.T) {
	t.Parallel()
	admin, _ := newConfigAPIForTest(t, "preview: {enabled: false}\n")
	live := func() bool { return admin.ConfigManager.LiveSettings().PreviewEnabled }
	admin.PreviewEnabled = live
	calls := 0
	admin.OnRegenPreview = func(string) { calls++ }
	admin.OnRegenAllPreviews = func() { calls++ }

	pubRouter := chi.NewRouter()
	(&Server{PreviewEnabled: live}).RegisterRoutes(pubRouter, &auth.Authenticator{})

	checkPublic := func(want bool) {
		t.Helper()
		rr := doReq(pubRouter, http.MethodGet, "/api/settings/preview", "")
		got := mustDecode[map[string]bool](t, rr)
		if rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" || len(got) != 1 || got["previewEnabled"] != want {
			t.Fatalf("public preview = %d hdr=%v body=%v, want %v", rr.Code, rr.Header(), got, want)
		}
	}

	checkPublic(false)
	for _, fn := range []http.HandlerFunc{admin.handleRegenPreview, admin.handleRegenAllPreviews} {
		if rr := doHandler(fn, httptest.NewRequest(http.MethodPost, "/", nil)); rr.Code != http.StatusConflict {
			t.Fatalf("disabled regen = %d, want 409", rr.Code)
		}
	}
	if calls != 0 {
		t.Fatal("disabled preview switch invoked regen")
	}

	put := doHandler(admin.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("preview: {enabled: true}\n")))
	if res := mustDecode[config.SaveResult](t, put); put.Code != http.StatusOK || res.RestartRequired || !res.Settings.PreviewEnabled {
		t.Fatalf("enable preview = %d %+v", put.Code, res)
	}
	checkPublic(true)
	for _, fn := range []http.HandlerFunc{admin.handleRegenPreview, admin.handleRegenAllPreviews} {
		if rr := doHandler(fn, httptest.NewRequest(http.MethodPost, "/", nil)); rr.Code != http.StatusAccepted {
			t.Fatalf("enabled regen = %d, want 202", rr.Code)
		}
	}
	if calls != 2 {
		t.Fatalf("regen calls = %d, want 2", calls)
	}
}

func TestSettingsAndPublicThemeEndpoints(t *testing.T) {
	t.Parallel()
	theme := "light"
	tagChanges := 0
	admin := &AdminServer{
		Catalog:       openTestCatalog(t),
		GetTheme:      func() string { return theme },
		SetTheme:      func(next string) error { theme = next; return nil },
		OnTagsChanged: func() { tagChanges++ },
	}

	// GET returns database preferences only (no config.yaml fields).
	get := doHandler(admin.handleGetSettings, httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil))
	if get.Code != http.StatusOK || get.Header().Get("Cache-Control") != "no-store" || mustDecode[settingsDTO](t, get).Theme != "light" {
		t.Fatalf("GET settings = %d hdr=%v body=%s", get.Code, get.Header(), get.Body.String())
	}
	for _, field := range []string{"nightlyDisabled", "nightlyStartTime", "builtinTagsEnabled"} {
		if strings.Contains(get.Body.String(), field) {
			t.Fatalf("config field %q leaked into settings", field)
		}
	}

	// PUT updates valid theme, rejects retired builtinTagsEnabled and unsupported themes.
	if rr := doHandler(admin.handlePutSettings, httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"theme":"dark"}`))); rr.Code != http.StatusOK || theme != "dark" {
		t.Fatalf("PUT theme = %d theme=%q", rr.Code, theme)
	}
	for _, body := range []string{`{"builtinTagsEnabled":false}`, `{"builtinTagsEnabled":null}`, `{"theme":"pink"}`, `{"theme":""}`, `{"theme":null}`, `{"theme":42}`} {
		if rr := doHandler(admin.handlePutSettings, httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(body))); rr.Code != http.StatusBadRequest {
			t.Fatalf("PUT %s = %d, want 400", body, rr.Code)
		}
	}
	if tagChanges != 0 || theme != "dark" {
		t.Fatalf("rejected PUT mutated state: tagChanges=%d theme=%q", tagChanges, theme)
	}

	// Public theme normalizes unknown values to dark.
	for _, tc := range []struct{ raw, want string }{{"dark", "dark"}, {"light", "light"}, {"invalid", "dark"}, {"", "dark"}} {
		rr := doHandler((&Server{GetTheme: func() string { return tc.raw }}).handleGetTheme, httptest.NewRequest(http.MethodGet, "/api/settings/theme", nil))
		if rr.Code != http.StatusOK || mustDecode[settingsDTO](t, rr).Theme != tc.want {
			t.Fatalf("public theme(%q) = %d %s", tc.raw, rr.Code, rr.Body.String())
		}
	}
}

func TestAuthenticationInitializesTelegramAvailabilityForAdmins(t *testing.T) {
	t.Parallel()
	hash, err := auth.HashPassword("secret123")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, yaml, role string
		wantEnabled      bool
	}{
		{"enabled/admin", "telegram: {enabled: true, api_id: 12345, api_hash: '0123456789abcdef0123456789abcdef', bot_token: '123:private_token'}\n", "admin", true},
		{"enabled/user", "telegram: {enabled: true, api_id: 12345, api_hash: '0123456789abcdef0123456789abcdef', bot_token: '123:private_token'}\n", "user", false},
		{"disabled/admin", "telegram: {enabled: false}\n", "admin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newConfigAPIForTest(t, tc.yaml)
			cat := openTestCatalog(t)
			server.Catalog = cat
			server.Auth = &auth.Authenticator{Catalog: cat}
			if err := cat.InitializeAdmin(context.Background(), "owner", hash); err != nil {
				t.Fatal(err)
			}
			username := "owner"
			if tc.role == "user" {
				username = "viewer"
				if _, err := cat.CreateUser(context.Background(), username, hash, "user"); err != nil {
					t.Fatal(err)
				}
			}
			login := doHandler(server.handleLogin, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"`+username+`","password":"secret123"}`)))
			meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
			for _, c := range login.Result().Cookies() {
				meReq.AddCookie(c)
			}
			me := doHandler(server.handleMe, meReq)
			guest := doHandler(server.handleMe, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))

			for name, rr := range map[string]*httptest.ResponseRecorder{"login": login, "me": me, "guest": guest} {
				if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "private_token") {
					t.Fatalf("%s = %d %s", name, rr.Code, rr.Body.String())
				}
				body := mustDecode[map[string]any](t, rr)
				_, present := body["telegramEnabled"]
				if name == "guest" || tc.role != "admin" {
					if present {
						t.Fatalf("%s exposed telegramEnabled to %s", name, tc.role)
					}
				} else if body["telegramEnabled"] != tc.wantEnabled {
					t.Fatalf("%s telegramEnabled = %v, want %v", name, body["telegramEnabled"], tc.wantEnabled)
				}
			}
		})
	}
}

func TestTelegramConfigYAMLAndStatusRedaction(t *testing.T) {
	t.Parallel()
	server, _ := newConfigAPIForTest(t, "{}\n")
	cat := openTestCatalog(t)
	server.Catalog = cat
	server.Telegram = telegram.NewIntegration(cat, server.ConfigManager, t.TempDir(), 1)

	const token = "123:private_token"
	body := "telegram:\n  enabled: true\n  api_id: 12345\n  api_hash: 0123456789abcdef0123456789abcdef\n  bot_token: " + token + "\n"
	put := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader(body)))
	if res := mustDecode[config.SaveResult](t, put); put.Code != http.StatusOK || res.RestartRequired || !res.Settings.TelegramEnabled {
		t.Fatalf("enable telegram = %d %+v", put.Code, res)
	}

	avail := doHandler(server.handleTelegramAvailability, httptest.NewRequest(http.MethodGet, "/admin/api/telegram/availability", nil))
	if got := mustDecode[map[string]bool](t, avail); avail.Code != http.StatusOK || avail.Header().Get("Cache-Control") != "no-store" || len(got) != 1 || !got["enabled"] {
		t.Fatalf("availability = %d %v", avail.Code, got)
	}
	status := doHandler(server.handleTelegramStatus, httptest.NewRequest(http.MethodGet, "/admin/api/telegram/status", nil))
	if !mustDecode[struct{ Enabled bool }](t, status).Enabled {
		t.Fatalf("status = %s", status.Body.String())
	}
	for _, hidden := range []string{token, "apiFilesRoot", "localFilesRoot"} {
		if strings.Contains(status.Body.String(), hidden) {
			t.Fatalf("telegram status leaked %q", hidden)
		}
	}

	if rr := doHandler(server.handlePutConfigYAML, httptest.NewRequest(http.MethodPut, "/admin/api/config.yaml", strings.NewReader("telegram: { enabled: false }\n"))); rr.Code != http.StatusOK {
		t.Fatalf("disable telegram = %d", rr.Code)
	}
	status2 := doHandler(server.handleTelegramStatus, httptest.NewRequest(http.MethodGet, "/admin/api/telegram/status", nil))
	if mustDecode[struct{ Enabled bool }](t, status2).Enabled {
		t.Fatal("disabled telegram still reported enabled")
	}
}
