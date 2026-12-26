package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/scanjob"
)

func TestScanAndRescanTaskRoutes(t *testing.T) {
	t.Parallel()
	// Default scan-all status is idle.
	idle := mustDecode[NightlyJobStatus](t, doHandler((&AdminServer{}).handleScanAllJobStatus, httptest.NewRequest(http.MethodGet, "/admin/api/jobs/scan-all/status", nil)))
	if idle.State != "idle" || idle.Running || idle.Queued {
		t.Fatalf("default status = %+v", idle)
	}

	// Scan-all accepted vs busy.
	type scanResp struct {
		OK       bool             `json:"ok"`
		Accepted bool             `json:"accepted"`
		Message  string           `json:"message"`
		Status   NightlyJobStatus `json:"status"`
	}
	called := false
	acc := mustDecode[scanResp](t, doHandler((&AdminServer{
		OnRunScanAllJob:     func() bool { called = true; return true },
		GetNightlyJobStatus: func() NightlyJobStatus { return NightlyJobStatus{State: "queued", Queued: true} },
	}).handleRunScanAllJob, httptest.NewRequest(http.MethodPost, "/admin/api/jobs/scan-all/run", nil)))
	if !called || !acc.OK || !acc.Accepted || !acc.Status.Queued {
		t.Fatalf("scan-all accepted = %+v", acc)
	}
	busy := mustDecode[scanResp](t, doHandler((&AdminServer{
		OnRunScanAllJob:     func() bool { return false },
		GetNightlyJobStatus: func() NightlyJobStatus { return NightlyJobStatus{State: "running", Running: true} },
	}).handleRunScanAllJob, httptest.NewRequest(http.MethodPost, "/admin/api/jobs/scan-all/run", nil)))
	if !busy.OK || busy.Accepted || !busy.Status.Running || busy.Message == "" {
		t.Fatalf("scan-all busy = %+v", busy)
	}

	// Per-drive rescan rejects when nightly is busy without calling hook; forwards driveID otherwise.
	rescanCalled := ""
	rr := doHandler((&AdminServer{
		OnScanRequested:     func(_ context.Context, id string) bool { rescanCalled = id; return true },
		GetNightlyJobStatus: func() NightlyJobStatus { return NightlyJobStatus{State: "running", Running: true} },
	}).handleRescan, requestWithRouteParam(http.MethodPost, "/admin/api/drives/PikPak/rescan", "id", "PikPak", nil))
	if res := mustDecode[scanResp](t, rr); rr.Code != http.StatusAccepted || res.Accepted || rescanCalled != "" {
		t.Fatalf("rescan while nightly busy = %+v called=%q", res, rescanCalled)
	}
	rr = doHandler((&AdminServer{
		OnScanRequested: func(_ context.Context, id string) bool { rescanCalled = id; return false },
	}).handleRescan, requestWithRouteParam(http.MethodPost, "/admin/api/drives/PikPak/rescan", "id", "PikPak", nil))
	if res := mustDecode[scanResp](t, rr); rr.Code != http.StatusAccepted || res.Accepted || rescanCalled != "PikPak" || res.Message == "" {
		t.Fatalf("rescan busy drive = %+v called=%q", res, rescanCalled)
	}
}

func TestStopDriveAndAllTasksRoutes(t *testing.T) {
	t.Parallel()
	stoppedID := ""
	srv := &AdminServer{
		OnStopDriveTasks:    func(id string) bool { stoppedID = id; return true },
		OnStopAllTasks:      func() int { return 2 },
		GetNightlyJobStatus: func() NightlyJobStatus { return NightlyJobStatus{State: "running", Running: true} },
	}
	rr := doHandler(srv.handleStopDriveTasks, requestWithRouteParam(http.MethodPost, "/admin/api/drives/PikPak/tasks/stop", "id", "PikPak", nil))
	if res := mustDecode[struct{ OK, Stopped bool }](t, rr); rr.Code != http.StatusAccepted || stoppedID != "PikPak" || !res.OK || !res.Stopped {
		t.Fatalf("stop drive = %d %+v id=%q", rr.Code, res, stoppedID)
	}
	allRR := doHandler(srv.handleStopAllTasks, httptest.NewRequest(http.MethodPost, "/admin/api/tasks/stop", nil))
	if res := mustDecode[struct {
		OK            bool             `json:"ok"`
		StoppedDrives int              `json:"stoppedDrives"`
		Status        NightlyJobStatus `json:"status"`
	}](t, allRR); allRR.Code != http.StatusAccepted || !res.OK || res.StoppedDrives != 2 || !res.Status.Running {
		t.Fatalf("stop all = %d %+v", allRR.Code, res)
	}
}

func TestUpsertDriveCredentialsMergeAndRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	admin := &AdminServer{Catalog: cat}
	upsert := func(body string) *httptest.ResponseRecorder {
		return doHandler(admin.handleUpsertDrive, httptest.NewRequest(http.MethodPost, "/admin/api/drives", strings.NewReader(body)))
	}

	// PikPak patches credentials and does not inherit from a prior drive kind.
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "pp", Kind: "pikpak", Name: "PP", Credentials: map[string]string{"username": "old", "password": "pw", "access_token": "acc", "refresh_token": "ref"}})
	if rr := upsert(`{"id":"pp","kind":"pikpak","name":"PP2","credentials":{"username":"new"}}`); rr.Code != http.StatusOK {
		t.Fatalf("pikpak patch = %d %s", rr.Code, rr.Body.String())
	}
	if d, _ := cat.GetDrive(ctx, "pp"); d.Credentials["username"] != "new" || d.Credentials["password"] != "pw" || d.Credentials["refresh_token"] != "ref" {
		t.Fatalf("pikpak creds = %v", d.Credentials)
	}
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "switch", Kind: "quark", Name: "Q", Credentials: map[string]string{"cookie": "q-cookie"}})
	if rr := upsert(`{"id":"switch","kind":"pikpak","name":"PP","credentials":{"refresh_token":"p-ref"}}`); rr.Code != http.StatusOK {
		t.Fatalf("kind switch = %d", rr.Code)
	}
	if d, _ := cat.GetDrive(ctx, "switch"); d.Credentials["cookie"] != "" || d.Credentials["refresh_token"] != "p-ref" {
		t.Fatalf("cross-kind leaked creds = %v", d.Credentials)
	}

	// OneDrive preserves runtime tokens and can clear custom OAuth credentials.
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "od", Kind: "onedrive", Name: "OD", RootID: "root", Credentials: map[string]string{"refresh_token": "r", "access_token": "a", "auth_mode": "custom_app", "client_id": "cid", "client_secret": "csec"}})
	if rr := upsert(`{"id":"od","kind":"onedrive","name":"OD","rootId":"root","credentials":{"auth_mode":"openlist_api","client_id":"","client_secret":""}}`); rr.Code != http.StatusOK {
		t.Fatalf("onedrive clear oauth = %d", rr.Code)
	}
	if d, _ := cat.GetDrive(ctx, "od"); d.Credentials["client_id"] != "" || d.Credentials["client_secret"] != "" || d.Credentials["refresh_token"] != "r" || d.Credentials["auth_mode"] != "openlist_api" {
		t.Fatalf("onedrive creds = %v", d.Credentials)
	}

	// Google Drive merges OAuth, strips deprecated keys, removes playback_cookie independently, and validates playback_auth_user.
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "gd", Kind: "googledrive", Name: "GD", RootID: "root", Credentials: map[string]string{"refresh_token": "r", "access_token": "a", "use_online_api": "true", "api_url_address": "https://old", "playback_cookie": "web-cookie", "playback_auth_user": "3"}})
	if rr := upsert(`{"id":"gd","kind":"googledrive","name":"GD","rootId":"root","credentials":{"use_online_api":"false","client_id":"gid","client_secret":"gsec","playback_cookie":""}}`); rr.Code != http.StatusOK {
		t.Fatalf("gdrive merge = %d %s", rr.Code, rr.Body.String())
	}
	if d, _ := cat.GetDrive(ctx, "gd"); d.Credentials["refresh_token"] != "r" || d.Credentials["client_id"] != "gid" || d.Credentials["playback_cookie"] != "" || d.Credentials["use_online_api"] != "" || d.Credentials["api_url_address"] != "" {
		t.Fatalf("gdrive creds = %v", d.Credentials)
	}
	for _, tc := range []struct {
		val, want string
		code      int
	}{{"2", "2", http.StatusOK}, {"", "0", http.StatusOK}, {"-1", "0", http.StatusBadRequest}, {"abc", "0", http.StatusBadRequest}} {
		body, _ := json.Marshal(map[string]any{"id": "gd", "kind": "googledrive", "name": "GD", "credentials": map[string]string{"playback_auth_user": tc.val}})
		if rr := upsert(string(body)); rr.Code != tc.code {
			t.Fatalf("auth_user %q = %d, want %d", tc.val, rr.Code, tc.code)
		}
		if d, _ := cat.GetDrive(ctx, "gd"); d.Credentials["playback_auth_user"] != tc.want || d.Credentials["refresh_token"] != "r" {
			t.Fatalf("auth_user %q stored = %v", tc.val, d.Credentials)
		}
	}

	// WebDAV preserves blank fields + GET /credentials returns stored values with no-store.
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "dav", Kind: "webdav", Name: "DAV", RootID: "/m", Credentials: map[string]string{"base_url": "https://dav.example", "username": "u1", "password": "p1"}})
	if rr := upsert(`{"id":"dav","kind":"webdav","name":"DAV","rootId":"/m","credentials":{"base_url":"","username":"u2","password":""}}`); rr.Code != http.StatusOK {
		t.Fatalf("webdav merge = %d", rr.Code)
	}
	credRR := doHandler(admin.handleGetDriveCredentials, requestWithRouteParam(http.MethodGet, "/admin/api/drives/dav/credentials", "id", "dav", nil))
	creds := mustDecode[struct{ Credentials map[string]string }](t, credRR).Credentials
	if credRR.Code != http.StatusOK || credRR.Header().Get("Cache-Control") != "no-store" || creds["base_url"] != "https://dav.example" || creds["username"] != "u2" || creds["password"] != "p1" {
		t.Fatalf("webdav credentials = %d hdr=%v %v", credRR.Code, credRR.Header(), creds)
	}

	// Yun139 defaults root to "/", sets canUpload=true, redacts authorization, and preserves/updates credentials.
	for _, tc := range []struct{ body, wantAuth string }{
		{`{"id":"mobile","kind":"yun139","name":"移动","credentials":{"authorization":"old-auth"}}`, "old-auth"},
		{`{"id":"mobile","kind":"yun139","name":"重命名"}`, "old-auth"},
		{`{"id":"mobile","kind":"yun139","name":"重命名","credentials":{"authorization":"new-auth"}}`, "new-auth"},
	} {
		rr := upsert(tc.body)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"canUpload":true`) ||
			strings.Contains(rr.Body.String(), "old-auth") || strings.Contains(rr.Body.String(), "new-auth") {
			t.Fatalf("yun139 upsert = %d %s", rr.Code, rr.Body.String())
		}
		if d, _ := cat.GetDrive(ctx, "mobile"); d.RootID != "/" || d.ScanRootID != "/" || d.Credentials["authorization"] != tc.wantAuth {
			t.Fatalf("yun139 saved = %+v", d)
		}
	}

	// Unknown drive kind rejected with 400 bad_request.
	badRR := upsert(`{"id":"bad","kind":"unknown","name":"Bad","rootId":"/"}`)
	if f := mustDecode[map[string]string](t, badRR); badRR.Code != http.StatusBadRequest || f["code"] != "bad_request" {
		t.Fatalf("unknown kind = %d %s", badRR.Code, badRR.Body.String())
	}
}

func TestUpsertDriveRuntimeReloadAndDeferredLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "q", Kind: "quark", Name: "Old", RootID: "0", ScanRootID: "0", SkipDirIDs: []string{"keep"}, Credentials: map[string]string{"cookie": "c1"}, Status: "ok"})

	// Metadata-only save preserves credentials/skip dirs and avoids runtime reload.
	reloads := 0
	lease := &adminTestDriveConfigLease{}
	srv := &AdminServer{
		Catalog:                     cat,
		BeginDriveConfigUpdate:      func(string) (DriveConfigUpdateLease, string) { return lease, "" },
		OnDriveRuntimeConfigChanged: func(string) error { reloads++; return nil },
	}
	rr := doHandler(srv.handleUpsertDrive, httptest.NewRequest(http.MethodPost, "/admin/api/drives", strings.NewReader(`{"id":"q","kind":"quark","name":"New","rootId":"0","scanRootId":"ignored","credentials":{}}`)))
	if d, _ := cat.GetDrive(ctx, "q"); rr.Code != http.StatusOK || d.Name != "New" || d.ScanRootID != "0" || d.Credentials["cookie"] != "c1" || len(d.SkipDirIDs) != 1 || reloads != 0 || lease.scope != 0 || !lease.released {
		t.Fatalf("metadata-only save: code=%d d=%+v reloads=%d lease=%+v", rr.Code, d, reloads, lease)
	}

	// Explicit empty skipDirIds clears skip dirs; empty OneDrive rootId defaults to "root".
	_ = doHandler(srv.handleUpsertDrive, httptest.NewRequest(http.MethodPost, "/admin/api/drives", strings.NewReader(`{"id":"q","kind":"quark","name":"New","rootId":"0","credentials":{},"skipDirIds":[]}`)))
	if d, _ := cat.GetDrive(ctx, "q"); len(d.SkipDirIDs) != 0 {
		t.Fatalf("skipDirIds not cleared: %v", d.SkipDirIDs)
	}
	_ = doHandler(srv.handleUpsertDrive, httptest.NewRequest(http.MethodPost, "/admin/api/drives", strings.NewReader(`{"id":"od","kind":"onedrive","name":"OD","rootId":"","credentials":{"refresh_token":"t"}}`)))
	if d, _ := cat.GetDrive(ctx, "od"); d.RootID != "root" || d.ScanRootID != "root" {
		t.Fatalf("default rootId = %q/%q", d.RootID, d.ScanRootID)
	}

	// Busy runtime lease saves credentials and defers reload; busy skip-dirs lease saves desired skip dirs.
	reloads = 0
	deferredLease := &adminTestDriveConfigLease{deferred: true}
	srv.BeginDriveConfigUpdate = func(string) (DriveConfigUpdateLease, string) { return deferredLease, "" }
	rr = doHandler(srv.handleUpsertDrive, httptest.NewRequest(http.MethodPost, "/admin/api/drives", strings.NewReader(`{"id":"q","kind":"quark","name":"New","rootId":"0","credentials":{"cookie":"c2"}}`)))
	if d, _ := cat.GetDrive(ctx, "q"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deferred":true`) || d.Credentials["cookie"] != "c2" || reloads != 0 || deferredLease.committedScope != DriveConfigUpdateRuntime {
		t.Fatalf("deferred runtime upsert = %d %s reloads=%d lease=%+v", rr.Code, rr.Body.String(), reloads, deferredLease)
	}
	skipLease := &adminTestDriveConfigLease{deferred: true}
	srv.BeginDriveConfigUpdate = func(string) (DriveConfigUpdateLease, string) { return skipLease, "" }
	rr = doHandler(srv.handleSetDriveSkipDirs, requestWithRouteParam(http.MethodPost, "/admin/api/drives/q/skip-dirs", "id", "q", strings.NewReader(`{"dirIds":[" d1 ","d1"]}`)))
	if d, _ := cat.GetDrive(ctx, "q"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deferred":true`) || len(d.SkipDirIDs) != 1 || d.SkipDirIDs[0] != "d1" || skipLease.committedScope != DriveConfigUpdateScan {
		t.Fatalf("deferred skip dirs = %d %s d=%+v", rr.Code, rr.Body.String(), d)
	}

	// driveRuntimeReloadRequired boundaries.
	base := &catalog.Drive{ID: "d", Kind: "onedrive", Name: "Old", RootID: "root", Credentials: map[string]string{"refresh_token": "old"}}
	if driveRuntimeReloadRequired(base, &catalog.Drive{ID: "d", Kind: "onedrive", Name: "New", RootID: "root"}) ||
		!driveRuntimeReloadRequired(base, &catalog.Drive{ID: "d", Kind: "onedrive", RootID: "other"}) ||
		!driveRuntimeReloadRequired(base, &catalog.Drive{ID: "d", Kind: "pikpak", RootID: "root"}) ||
		!driveRuntimeReloadRequired(nil, base) ||
		!driveRuntimeReloadRequired(&catalog.Drive{Kind: scriptcrawler.Kind}, &catalog.Drive{Kind: scriptcrawler.Kind}) {
		t.Fatal("driveRuntimeReloadRequired mismatch")
	}
}

func TestDriveGenerationParallelismValidationAndApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "d", Kind: "webdav", Name: "NAS", RootID: "/"})
	var applied []string
	srv := &AdminServer{Catalog: cat, OnDriveGenerationParallelismChanged: func(id string) error { applied = append(applied, id); return nil }}
	post := func(id, body string) *httptest.ResponseRecorder {
		return doHandler(srv.handleSetDriveGenerationParallelism, requestWithRouteParam(http.MethodPost, "/admin/api/drives/"+id+"/generation-parallelism", "id", id, strings.NewReader(body)))
	}

	if rr := post("d", `{"parallelism":3}`); rr.Code != http.StatusOK {
		t.Fatalf("set parallelism = %d %s", rr.Code, rr.Body.String())
	}
	// Survives unrelated drive upsert.
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "d", Kind: "webdav", Name: "Renamed", RootID: "/"})
	if d, _ := cat.GetDrive(ctx, "d"); d.GenerationParallelism != 3 || len(applied) != 1 {
		t.Fatalf("drive=%+v applied=%v", d, applied)
	}
	for _, body := range []string{`{"parallelism":-1}`, `{"parallelism":6}`} {
		if rr := post("d", body); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", body, rr.Code)
		}
	}
	if rr := post("missing", `{"parallelism":1}`); rr.Code != http.StatusNotFound || len(applied) != 1 {
		t.Fatalf("missing = %d applied=%v", rr.Code, applied)
	}
}

func TestDeleteDrivePreparationCleanupAndFailureGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "d1", Kind: "pikpak", Name: "One", RootID: "root"})

	// Rejects missing confirmation.
	if rr := doHandler((&AdminServer{
		Catalog:              cat,
		OnDriveDeleteCleanup: func(context.Context, string) (int, error) { t.Fatal("cleanup ran without confirm"); return 0, nil },
	}).handleDeleteDrive, requestWithRouteParam(http.MethodDelete, "/admin/api/drives/d1", "id", "d1", strings.NewReader(`{"deleteVideos":false}`))); rr.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed delete = %d, want 400", rr.Code)
	}

	// Keeps drive if task drain fails.
	failLease := &adminTestDriveConfigLease{}
	if rr := doHandler((&AdminServer{
		Catalog:                cat,
		BeginDriveConfigUpdate: func(string) (DriveConfigUpdateLease, string) { return failLease, "" },
		OnPrepareDriveDelete:   func(context.Context, string) error { return errors.New("drain failed") },
		OnDriveDeleteCleanup:   func(context.Context, string) (int, error) { t.Fatal("cleanup ran after drain failure"); return 0, nil },
	}).handleDeleteDrive, requestWithRouteParam(http.MethodDelete, "/admin/api/drives/d1", "id", "d1", strings.NewReader(`{"deleteVideos":true}`))); rr.Code != http.StatusInternalServerError || failLease.committedScope != 0 || !failLease.released {
		t.Fatalf("drain failure = %d lease=%+v", rr.Code, failLease)
	}
	if _, err := cat.GetDrive(ctx, "d1"); err != nil {
		t.Fatalf("drive deleted despite drain failure: %v", err)
	}

	// Runs prepare -> cleanup (while drive still exists) -> deletes drive -> calls removed hook.
	prepared, cleaned, removed := false, false, false
	okLease := &adminTestDriveConfigLease{}
	rr := doHandler((&AdminServer{
		Catalog:                cat,
		BeginDriveConfigUpdate: func(string) (DriveConfigUpdateLease, string) { return okLease, "" },
		OnPrepareDriveDelete:   func(context.Context, string) error { prepared = true; return nil },
		OnDriveDeleteCleanup: func(c context.Context, id string) (int, error) {
			if !prepared {
				t.Fatal("cleanup before prepare")
			}
			if _, err := cat.GetDrive(c, id); err != nil {
				t.Fatalf("drive missing during cleanup: %v", err)
			}
			cleaned = true
			return 3, nil
		},
		OnDriveRemoved: func(string) { removed = true },
	}).handleDeleteDrive, requestWithRouteParam(http.MethodDelete, "/admin/api/drives/d1", "id", "d1", strings.NewReader(`{"deleteVideos":true}`)))
	res := mustDecode[struct {
		OK            bool `json:"ok"`
		DeletedVideos int  `json:"deletedVideos"`
	}](t, rr)
	if rr.Code != http.StatusOK || !res.OK || res.DeletedVideos != 3 || !cleaned || !removed || okLease.committedScope != DriveConfigUpdateDestructive {
		t.Fatalf("delete = %d %+v", rr.Code, res)
	}
	if _, err := cat.GetDrive(ctx, "d1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("drive still present: %v", err)
	}
}

func TestHandleListDrivesCountsAndScanStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "OneDrive", Kind: "onedrive", Name: "OneDrive", RootID: "root", Status: "ok"})
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "PikPak", Kind: "pikpak", Name: "PikPak", Status: "ok"})

	v1 := &catalog.Video{ID: "od-1", DriveID: "OneDrive", FileID: "f1", Size: 100, ThumbnailURL: "/p/thumb/od-1", PreviewStatus: "ready"}
	v2 := &catalog.Video{ID: "od-2", DriveID: "OneDrive", FileID: "f2", Size: 100, PreviewStatus: "pending"}
	seedVideo(t, cat, v1)
	seedVideo(t, cat, v2)
	seedVideo(t, cat, &catalog.Video{ID: "pp-1", DriveID: "PikPak", FileID: "p1", Size: 100, PreviewStatus: "failed"})
	_ = cat.UpdateVideoMeta(ctx, "od-2", catalog.VideoMetaPatch{ThumbnailStatus: "failed"})
	_, _ = cat.UpdateVideoFingerprintForSource(ctx, v1, strings.Repeat("a", 64), "ready", "")

	now := time.Now()
	_ = cat.SaveScanResult(ctx, scanjob.Result{
		DriveID: "OneDrive", State: scanjob.Partial, StartedAt: now, FinishedAt: now,
		ScannedCount: 7, AddedCount: 2, CleanedCount: 3, ErrorCount: 1,
		Issues: []scanjob.Issue{{Stage: "discovery", Message: "err"}},
	})

	type driveRow struct {
		ID                   string           `json:"id"`
		Scan                 GenerationStatus `json:"scanGenerationStatus"`
		Thumbnail            GenerationStatus `json:"thumbnailGenerationStatus"`
		TeaserReadyCount     int              `json:"teaserReadyCount"`
		ThumbnailFailedCount int              `json:"thumbnailFailedCount"`
		FingerprintReady     int              `json:"fingerprintReadyCount"`
	}

	// Idle runtime exposes persisted scan result; active runtime is not overridden by persisted result.
	for _, active := range []bool{false, true} {
		srv := &AdminServer{Catalog: cat, GetDriveGenerationStatuses: func() map[string]DriveGenerationStatuses {
			if active {
				return map[string]DriveGenerationStatuses{"OneDrive": {
					Scan:      GenerationStatus{State: "scanning", ScannedCount: 12},
					Thumbnail: GenerationStatus{State: "cooling"},
				}}
			}
			return nil
		}}
		rows := mustDecode[[]driveRow](t, doHandler(srv.handleListDrives, httptest.NewRequest(http.MethodGet, "/admin/api/drives", nil)))
		byID := map[string]driveRow{}
		for _, r := range rows {
			byID[r.ID] = r
		}
		od := byID["OneDrive"]
		if od.TeaserReadyCount != 1 || od.ThumbnailFailedCount != 1 || od.FingerprintReady != 1 {
			t.Fatalf("OneDrive counts = %+v", od)
		}
		if active {
			if od.Scan.State != "scanning" || od.Scan.ScannedCount != 12 || od.Scan.Result != nil || od.Thumbnail.State != "cooling" {
				t.Fatalf("active status overwritten: %+v", od)
			}
		} else if od.Scan.State != "partial" || od.Scan.Result == nil || od.Scan.Result.ErrorCount != 1 || od.Scan.AddedCount != 2 || byID["PikPak"].Scan.State != "idle" {
			t.Fatalf("persisted scan result missing: %+v", byID)
		}
	}
}

func TestHandleDriveStorageReportsLocalMediaUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	localDir := filepath.Join(t.TempDir(), "previews")
	thumbDir := filepath.Join(localDir, "thumbs")
	if err := os.MkdirAll(thumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(localDir, "d1-v.mp4"), []byte("teaser-one"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "d2-v.mp4"), []byte("teaser-two!!"), 0o644)
	_ = os.WriteFile(filepath.Join(thumbDir, "d1-v.jpg"), []byte("jpg-one"), 0o644)
	_ = os.WriteFile(filepath.Join(thumbDir, "d2-v.jpg"), []byte("jpg-two!!"), 0o644)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "d1", Kind: "onedrive", Name: "One", RootID: "root"})
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "d2", Kind: "pikpak", Name: "Two"})
	seedVideo(t, cat, &catalog.Video{ID: "d1-v", DriveID: "d1", PreviewLocal: filepath.Join(localDir, "d1-v.mp4"), PreviewStatus: "ready"})
	seedVideo(t, cat, &catalog.Video{ID: "d2-v", DriveID: "d2", PreviewLocal: filepath.Join(localDir, "d2-v.mp4"), PreviewStatus: "ready"})

	rr := doHandler((&AdminServer{Catalog: cat, LocalPreviewDir: localDir}).handleDriveStorage, httptest.NewRequest(http.MethodGet, "/admin/api/drives/storage", nil))
	got := mustDecode[struct {
		ThumbnailBytes int64 `json:"thumbnailBytes"`
		TeaserBytes    int64 `json:"teaserBytes"`
		TotalBytes     int64 `json:"totalBytes"`
		AvailableBytes int64 `json:"availableBytes"`
		Drives         map[string]struct {
			ThumbnailBytes int64 `json:"thumbnailBytes"`
			TeaserBytes    int64 `json:"teaserBytes"`
			TotalBytes     int64 `json:"totalBytes"`
		} `json:"drives"`
	}](t, rr)
	if rr.Code != http.StatusOK || got.ThumbnailBytes != 16 || got.TeaserBytes != 22 || got.TotalBytes != 38 ||
		got.AvailableBytes <= 0 || got.Drives["d1"].ThumbnailBytes != 7 || got.Drives["d2"].TotalBytes != 21 {
		t.Fatalf("storage = %d %+v", rr.Code, got)
	}
}

func TestDriveGenerationRouteOutcomesAndErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state  string
		status int
	}{{"started", http.StatusAccepted}, {"busy", http.StatusOK}, {"ready", http.StatusOK}} {
		srv := &AdminServer{
			PreviewEnabled: func() bool { return false }, // per-drive generation ignores global preview switch
			OnDriveGenerationRequested: func(_ context.Context, id string) (DriveGenerationResult, error) {
				if id != "a" {
					t.Fatalf("id = %q", id)
				}
				return DriveGenerationResult{State: tc.state, Message: "ok"}, nil
			},
		}
		r := chi.NewRouter()
		r.Post("/drives/{id}/generate", srv.handleGenerateDrive)
		rr := doReq(r, http.MethodPost, "/drives/a/generate", "")
		if got := mustDecode[DriveGenerationResult](t, rr); rr.Code != tc.status || got.State != tc.state {
			t.Fatalf("state=%s: got=%d %+v", tc.state, rr.Code, got)
		}
	}
	for _, tc := range []struct {
		hook   bool
		err    error
		status int
	}{
		{false, nil, http.StatusServiceUnavailable},
		{true, sql.ErrNoRows, http.StatusNotFound},
		{true, errors.New("boom"), http.StatusInternalServerError},
	} {
		srv := &AdminServer{}
		if tc.hook {
			srv.OnDriveGenerationRequested = func(context.Context, string) (DriveGenerationResult, error) {
				return DriveGenerationResult{}, tc.err
			}
		}
		r := chi.NewRouter()
		r.Post("/drives/{id}/generate", srv.handleGenerateDrive)
		if rr := doReq(r, http.MethodPost, "/drives/a/generate", ""); rr.Code != tc.status {
			t.Fatalf("err=%v hook=%v: status=%d, want %d", tc.err, tc.hook, rr.Code, tc.status)
		}
	}
}
