package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/drivelogin"
	"github.com/nianzhibai/91/backend/internal/driveview"
)

func newDriveSnapshotServer(t *testing.T) (*AdminServer, http.Handler, *http.Cookie) {
	t.Helper()
	cat := openTestCatalog(t)
	for _, id := range []string{"a", "b"} {
		if err := cat.UpsertDrive(context.Background(), &catalog.Drive{ID: id, Kind: "quark", Name: id, Credentials: map[string]string{"cookie": "secret-cookie"}}); err != nil {
			t.Fatal(err)
		}
	}
	server := &AdminServer{Catalog: cat, Auth: &auth.Authenticator{Catalog: cat}, LocalPreviewDir: t.TempDir()}
	cookie := seedSession(t, cat, "admin-token", seedUser(t, cat, "admin", "admin"))
	router := chi.NewRouter()
	server.Register(router)
	return server, router, cookie
}

func getDriveSnapshot(t *testing.T, router http.Handler, path string, cookie *http.Cookie) driveview.Snapshot {
	t.Helper()
	rr := doReq(router, http.MethodGet, "/admin/api/drives/"+path, "", cookie)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "secret-cookie") {
		t.Fatalf("snapshot %s = %d %s", path, rr.Code, rr.Body.String())
	}
	snap := mustDecode[driveview.Snapshot](t, rr)
	if snap.Revision == 0 || snap.Epoch == "" {
		t.Fatalf("missing snapshot version: %+v", snap)
	}
	return snap
}

func readDriveEventSnapshot(t *testing.T, reader *bufio.Reader, resource driveview.Resource) driveview.Snapshot {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var snap driveview.Snapshot
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data: "))), &snap); err != nil {
			t.Fatal(err)
		}
		if snap.Resource == resource {
			return snap
		}
	}
}

func TestDriveSnapshotsScopedInvalidationAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server, router, cookie := newDriveSnapshotServer(t)
	for _, id := range []string{"a", "b"} {
		seedVideo(t, server.Catalog, &catalog.Video{ID: id, DriveID: id, FileID: id, FileName: id + ".mp4", Size: 10, PreviewStatus: "ready", PreviewLocal: id + ".mp4"})
		_ = os.WriteFile(filepath.Join(server.LocalPreviewDir, id+".mp4"), []byte("1234567"), 0o600)
	}

	// Missing drives return 404 across snapshot and event routes.
	for _, suffix := range []string{"", "/runtime", "/stats", "/storage", "/events"} {
		if rr := doReq(router, http.MethodGet, "/admin/api/drives/missing"+suffix, "", cookie); rr.Code != http.StatusNotFound {
			t.Fatalf("missing%s = %d, want 404", suffix, rr.Code)
		}
	}

	// Scoped stats & storage only include drive "a"; writes invalidate cache.
	cfgSnap := getDriveSnapshot(t, router, "a", cookie)
	var cfgA, cfgB driveConfigDTO
	_ = json.Unmarshal(cfgSnap.Data, &cfgA)
	_ = json.Unmarshal(getDriveSnapshot(t, router, "b", cookie).Data, &cfgB)

	statsSnap := getDriveSnapshot(t, router, "a/stats", cookie)
	var counts driveStatsDTO
	_ = json.Unmarshal(statsSnap.Data, &counts)
	if counts.TeaserReadyCount != 1 {
		t.Fatalf("stats included other drive: %+v", counts)
	}
	var usage struct {
		TotalBytes int64 `json:"totalBytes"`
	}
	_ = json.Unmarshal(getDriveSnapshot(t, router, "a/storage", cookie).Data, &usage)
	if usage.TotalBytes != 7 {
		t.Fatalf("storage included other drive: %+v", usage)
	}

	// Persisting skip dirs/credentials updates config revision without bumping directoryRevision until runtime applies.
	_ = server.Catalog.SetDriveSkipDirIDs(ctx, "a", []string{"hidden"})
	pendingSnap := getDriveSnapshot(t, router, "a", cookie)
	var pendingCfg driveConfigDTO
	_ = json.Unmarshal(pendingSnap.Data, &pendingCfg)
	if pendingSnap.Revision <= cfgSnap.Revision || !strings.Contains(string(pendingSnap.Data), "hidden") || pendingCfg.DirectoryRevision != cfgA.DirectoryRevision {
		t.Fatalf("pending config = rev:%d dirRev:%d", pendingSnap.Revision, pendingCfg.DirectoryRevision)
	}
	server.Catalog.DriveEvents().Notify("a", true, driveevents.DriveRuntimeChanged)
	activeSnap := getDriveSnapshot(t, router, "a", cookie)
	var activeCfg, unchangedB driveConfigDTO
	_ = json.Unmarshal(activeSnap.Data, &activeCfg)
	_ = json.Unmarshal(getDriveSnapshot(t, router, "b", cookie).Data, &unchangedB)
	if activeCfg.DirectoryRevision <= pendingCfg.DirectoryRevision || unchangedB.DirectoryRevision != cfgB.DirectoryRevision {
		t.Fatalf("directory revision isolation broken: a=%d b=%d", activeCfg.DirectoryRevision, unchangedB.DirectoryRevision)
	}

	// Video delete invalidates stats; storage failure does not block runtime snapshot.
	_ = server.Catalog.DeleteVideo(ctx, "a")
	updatedStats := getDriveSnapshot(t, router, "a/stats", cookie)
	_ = json.Unmarshal(updatedStats.Data, &counts)
	if counts.TeaserReadyCount != 0 || updatedStats.Revision <= statsSnap.Revision {
		t.Fatalf("stale stats after delete: %+v", counts)
	}
	server.LocalPreviewDir = ""
	if rr := doReq(router, http.MethodGet, "/admin/api/drives/a/storage", "", cookie); rr.Code != http.StatusInternalServerError {
		t.Fatalf("broken storage = %d, want 500", rr.Code)
	}
	if rt := getDriveSnapshot(t, router, "a/runtime", cookie); rt.Resource != driveview.Runtime {
		t.Fatalf("runtime blocked by storage failure: %+v", rt)
	}
}

func TestDriveEventStreamPublishesReconnectsAndToleratesResource404(t *testing.T) {
	t.Parallel()
	server, router, cookie := newDriveSnapshotServer(t)
	var scanned atomic.Int32
	server.GetDriveGenerationStatus = func(string) DriveGenerationStatuses {
		return DriveGenerationStatuses{Scan: GenerationStatus{State: "scanning", ScannedCount: int(scanned.Load())}}
	}
	httpServer := httptest.NewServer(router)
	defer httpServer.Close()

	connect := func() (*http.Response, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/admin/api/drives/a/events", nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("X-Accel-Buffering") != "no" {
			t.Fatal("missing SSE headers")
		}
		return resp, cancel
	}

	resp, cancel := connect()
	reader := bufio.NewReader(resp.Body)
	initial := readDriveEventSnapshot(t, reader, driveview.Runtime)
	scanned.Store(17)
	server.Catalog.DriveEvents().Notify("a", true, driveevents.ActivityChanged)
	updated := readDriveEventSnapshot(t, reader, driveview.Runtime)
	if updated.Revision <= initial.Revision || !strings.Contains(string(updated.Data), `"scannedCount":17`) {
		t.Fatalf("stale stream: %+v", updated)
	}
	_ = resp.Body.Close()
	cancel()

	resp, cancel = connect()
	reconnected := readDriveEventSnapshot(t, bufio.NewReader(resp.Body), driveview.Runtime)
	_ = resp.Body.Close()
	cancel()
	if reconnected.Revision != updated.Revision {
		t.Fatalf("reconnect lost revision: got=%d want=%d", reconnected.Revision, updated.Revision)
	}

	// A transient runtime 404 does not terminate the stream because existence is confirmed via config.
	server2, router2, cookie2 := newDriveSnapshotServer(t)
	var staleRuntime atomic.Bool
	staleRuntime.Store(true)
	server2.driveSnapshotsOnce.Do(func() {
		server2.driveSnapshots = driveview.New(server2.Catalog.DriveEvents(), func(ctx context.Context, id string, res driveview.Resource) (any, error) {
			if res == driveview.Runtime && staleRuntime.Load() {
				return nil, &driveview.LoadError{Status: 404, Err: errors.New("stale")}
			}
			return server2.loadDriveResource(ctx, id, res)
		})
	})
	httpServer2 := httptest.NewServer(router2)
	defer httpServer2.Close()
	ctx, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpServer2.URL+"/admin/api/drives/a/events", nil)
	req.AddCookie(cookie2)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	r2 := bufio.NewReader(resp2.Body)
	missing := readDriveEventSnapshot(t, r2, driveview.Runtime)
	if missing.Status != 404 {
		t.Fatalf("expected 404 snapshot: %+v", missing)
	}
	staleRuntime.Store(false)
	server2.Catalog.DriveEvents().Notify("a", true, driveevents.ActivityChanged)
	if cur := readDriveEventSnapshot(t, r2, driveview.Runtime); cur.Error != "" || cur.Revision <= missing.Revision {
		t.Fatalf("stream did not recover after resource 404: %+v", cur)
	}
}

func driveLoginRouter(admin *AdminServer) http.Handler {
	r := chi.NewRouter()
	r.Post("/admin/api/drive-logins", admin.handleStartDriveLogin)
	r.Get("/admin/api/drive-logins/{id}", admin.handleDriveLoginStatus)
	r.Delete("/admin/api/drive-logins/{id}", admin.handleCancelDriveLogin)
	return r
}

func jsonResp(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header:  http.Header{"Content-Type": {"application/json"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: req,
	}
}

func TestDriveLoginProviderAdapters(t *testing.T) {
	t.Parallel()
	yunToken := "one|two|three|" + fmt.Sprint(time.Now().Add(24*time.Hour).UnixMilli())
	yunAuth := base64.StdEncoding.EncodeToString([]byte("pc:13800000000:" + yunToken))
	yunCalls := 0
	gypPolls := 0

	quarkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cas/ajax/getTokenForQrcodeLogin":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 2000000, "data": map[string]any{"members": map[string]string{"token": "qt"}}})
		case "/cas/ajax/getServiceTicketByQrcodeToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 2000000, "data": map[string]any{"members": map[string]string{"service_ticket": "st"}}})
		case "/account/info":
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "p1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "p2", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": 0})
		}
	}))
	defer quarkSrv.Close()

	p123Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/user/qr-code/generate" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"uniID": "u1", "url": "https://123pan.example/qr"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"loginStatus": 3, "token": "Bearer app-tok"}})
	}))
	defer p123Srv.Close()

	wopanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		meta := map[string]string{"code": "0000"}
		if r.URL.Path == "/QRCode/generate" {
			_ = json.NewEncoder(w).Encode(map[string]any{"meta": meta, "result": map[string]string{"uuid": "u1", "image": "iVBORw0KGgo="}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"meta": meta, "result": map[string]any{"state": 3, "token": "at", "refreshToken": "rt"}})
	}))
	defer wopanSrv.Close()

	gypSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/auth/device/code" {
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "d1", "verification_uri_complete": "https://gyp.example/dev", "interval": 5, "expires_in": 300})
			return
		}
		gypPolls++
		if gypPolls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "refresh_token": "rt"})
	}))
	defer gypSrv.Close()

	handler := driveLoginRouter(&AdminServer{
		QuarkQRUOPBaseURL: quarkSrv.URL,
		QuarkQRPanBaseURL: quarkSrv.URL,
		P115QRHTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host + r.URL.Path {
			case "qrcodeapi.115.com/api/1.0/web/1.0/token":
				return jsonResp(r, `{"state":1,"code":0,"data":{"uid":"u","time":1,"sign":"s","qrcode":"https://115.com/qr"}}`), nil
			case "qrcodeapi.115.com/get/status/":
				return jsonResp(r, `{"state":1,"code":0,"data":{"status":2}}`), nil
			default:
				return jsonResp(r, `{"state":1,"code":0,"data":{"cookie":{"UID":"u","CID":"c","SEID":"s","KID":"k"}}}`), nil
			}
		})},
		P123UserAPIBaseURL: p123Srv.URL + "/api",
		Yun139QRHTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			yunCalls++
			b, _ := json.Marshal(map[string]any{"code": "0", "data": map[string]string{"account": "13800000000", "token": yunToken}})
			return jsonResp(r, string(b)), nil
		})},
		WopanQRAPIBaseURL:        wopanSrv.URL + "/QRCode",
		GuangYaPanAccountBaseURL: gypSrv.URL,
	})

	for _, tc := range []struct {
		kind      string
		slowFirst bool
		wantCreds map[string]string
	}{
		{"quark", false, map[string]string{"cookie": "__pus=p1; __puus=p2"}},
		{"p115", false, map[string]string{"cookie": "UID=u;CID=c;SEID=s;KID=k"}},
		{"p123", false, map[string]string{"access_token": "app-tok"}},
		{"yun139", false, map[string]string{"authorization": yunAuth}},
		{"wopan", false, map[string]string{"access_token": "at", "refresh_token": "rt"}},
		{"guangyapan", true, map[string]string{"access_token": "at", "refresh_token": "rt"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			startRR := doReq(handler, http.MethodPost, "/admin/api/drive-logins", `{"kind":"`+tc.kind+`"}`)
			if startRR.Code != http.StatusCreated || startRR.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("start = %d %s", startRR.Code, startRR.Body.String())
			}
			session := mustDecode[drivelogin.Session](t, startRR)
			if session.ID == "" || !strings.HasPrefix(session.QRImageDataURL, "data:image/png;base64,") {
				t.Fatalf("session = %+v", session)
			}
			if tc.slowFirst {
				res := mustDecode[drivelogin.Result](t, doReq(handler, http.MethodGet, "/admin/api/drive-logins/"+session.ID, ""))
				if res.State != drivelogin.Waiting || res.IntervalMs != 10000 {
					t.Fatalf("slow_down = %+v", res)
				}
			}
			// Final result is idempotent on repeat poll; DELETE forgets the session.
			for range 2 {
				pollRR := doReq(handler, http.MethodGet, "/admin/api/drive-logins/"+session.ID, "")
				res := mustDecode[drivelogin.Result](t, pollRR)
				if pollRR.Code != http.StatusOK || pollRR.Header().Get("Cache-Control") != "no-store" || res.State != drivelogin.Success || !maps.Equal(res.Credentials, tc.wantCreds) {
					t.Fatalf("poll = %d %+v, want %v", pollRR.Code, res, tc.wantCreds)
				}
			}
			if rr := doReq(handler, http.MethodDelete, "/admin/api/drive-logins/"+session.ID, ""); rr.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d", rr.Code)
			}
			if rr := doReq(handler, http.MethodGet, "/admin/api/drive-logins/"+session.ID, ""); rr.Code != http.StatusNotFound {
				t.Fatalf("post-cancel poll = %d", rr.Code)
			}
		})
	}
	if yunCalls != 1 {
		t.Fatalf("yun139 upstream calls = %d, want 1", yunCalls)
	}
}

func TestDriveLoginStatesCancellationAndValidation(t *testing.T) {
	t.Parallel()
	// Validation rejects malformed/unsupported requests without calling provider.
	called := false
	valHandler := driveLoginRouter(&AdminServer{P115QRHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unexpected")
	})}})
	for _, body := range []string{"", `null`, `{}`, `{"kind":"webdav"}`, `{"kind":"p115","extra":true}`, `{"kind":"p115"}{}`, `{"kind":"` + strings.Repeat("x", 2048) + `"}`} {
		if rr := doReq(valHandler, http.MethodPost, "/admin/api/drive-logins", body); rr.Code != http.StatusBadRequest || rr.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid %q = %d", body, rr.Code)
		}
	}
	if called {
		t.Fatal("invalid request reached provider")
	}
	if rr := doReq(valHandler, http.MethodGet, "/admin/api/drive-logins/unknown", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown session = %d", rr.Code)
	}

	// Non-success states: waiting -> cancel forgets session; scanned -> expired; rejected.
	wopanState := 1
	wopanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		meta := map[string]string{"code": "0000"}
		if r.URL.Path == "/QRCode/generate" {
			_ = json.NewEncoder(w).Encode(map[string]any{"meta": meta, "result": map[string]string{"uuid": "u", "image": "iVBORw0KGgo="}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"meta": meta, "result": map[string]any{"state": wopanState}})
	}))
	defer wopanSrv.Close()
	p123Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/user/qr-code/generate" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"uniID": "u1", "url": "https://123/qr"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"loginStatus": 2}})
	}))
	defer p123Srv.Close()

	h := driveLoginRouter(&AdminServer{WopanQRAPIBaseURL: wopanSrv.URL + "/QRCode", P123UserAPIBaseURL: p123Srv.URL + "/api"})
	s1 := mustDecode[drivelogin.Session](t, doReq(h, http.MethodPost, "/admin/api/drive-logins", `{"kind":"wopan"}`))
	if mustDecode[drivelogin.Result](t, doReq(h, http.MethodGet, "/admin/api/drive-logins/"+s1.ID, "")).State != drivelogin.Waiting {
		t.Fatal("expected waiting")
	}
	_ = doReq(h, http.MethodDelete, "/admin/api/drive-logins/"+s1.ID, "")
	if rr := doReq(h, http.MethodGet, "/admin/api/drive-logins/"+s1.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("canceled waiting session = %d", rr.Code)
	}

	wopanState = 2
	s2 := mustDecode[drivelogin.Session](t, doReq(h, http.MethodPost, "/admin/api/drive-logins", `{"kind":"wopan"}`))
	if mustDecode[drivelogin.Result](t, doReq(h, http.MethodGet, "/admin/api/drive-logins/"+s2.ID, "")).State != drivelogin.Scanned {
		t.Fatal("expected scanned")
	}
	wopanState = 4
	if mustDecode[drivelogin.Result](t, doReq(h, http.MethodGet, "/admin/api/drive-logins/"+s2.ID, "")).State != drivelogin.Expired {
		t.Fatal("expected expired")
	}

	s3 := mustDecode[drivelogin.Session](t, doReq(h, http.MethodPost, "/admin/api/drive-logins", `{"kind":"p123"}`))
	if mustDecode[drivelogin.Result](t, doReq(h, http.MethodGet, "/admin/api/drive-logins/"+s3.ID, "")).State != drivelogin.Rejected {
		t.Fatal("expected rejected")
	}
}
