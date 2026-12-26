package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/uploadjob"
)

const testCrawlerFeedHeader = `CRAWLER_NAME = "Feed crawler"
CRAWLER_PROTOCOL = "crawler.v3"
CRAWLER_FEEDS = '[{"id":"latest","label":"最新","default":true},{"id":"hot","label":"最热"}]'
`

func TestAdminCrawlersListUpsertPauseAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	cat := openTestCatalog(t)
	scriptDir := filepath.Join(tmp, "crawler-scripts")
	_ = os.MkdirAll(scriptDir, 0o755)
	scriptPath := filepath.Join(scriptDir, "demo.py")
	_ = os.WriteFile(scriptPath, []byte("CRAWLER_NAME = \"Demo Crawler\"\nCRAWLER_PROTOCOL = 'crawler.v3'\n"), 0o644)

	for _, d := range []*catalog.Drive{
		{ID: "p115-target", Kind: "p115", Name: "115", RootID: "0", Credentials: map[string]string{"cookie": "x"}},
		{ID: "local-target", Kind: "localstorage", Name: "Local", RootID: "/", Credentials: map[string]string{"path": tmp}},
		{ID: "crawler-deleted-script", Kind: scriptcrawler.Kind, Name: "Deleted", RootID: "/", Credentials: map[string]string{}},
	} {
		_ = cat.UpsertDrive(ctx, d)
	}
	srv := &AdminServer{Catalog: cat, LocalPreviewDir: filepath.Join(tmp, "previews")}

	// Rejects missing scriptPath (legacy builtin has no exemption), invalid upload drive, and invalid proxy.
	for _, body := range []string{
		`{"id":"c1","builtin":"legacy","scriptPath":""}`,
		`{"id":"c1","scriptPath":"` + scriptPath + `","uploadDriveId":"local-target"}`,
		`{"id":"c1","scriptPath":"` + scriptPath + `","uploadDriveId":"p115-target","uploadProxy":"ftp://bad"}`,
	} {
		if rr := doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", strings.NewReader(body))); rr.Code != http.StatusBadRequest {
			t.Fatalf("invalid upsert %s = %d", body, rr.Code)
		}
	}

	// Valid upsert generates ID from script name (with collision suffix on second save) and persists upload target/proxy.
	r1 := mustDecode[struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}](t, doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", strings.NewReader(`{"scriptPath":"`+scriptPath+`","uploadDriveId":"p115-target","uploadProxy":" http://proxy.example:7890 "}`))))
	r2 := mustDecode[struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}](t, doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", strings.NewReader(`{"scriptPath":"`+scriptPath+`"}`))))
	if !r1.OK || r1.ID != "crawler-demo-crawler" || r2.ID != "crawler-demo-crawler-2" {
		t.Fatalf("generated IDs = %q, %q", r1.ID, r2.ID)
	}

	// Pause toggle persists credential.
	pauseRR := doHandler(srv.handleSetCrawlerPaused, requestWithRouteParam(http.MethodPost, "/admin/api/crawlers/"+r1.ID+"/paused", "id", r1.ID, strings.NewReader(`{"paused":true}`)))
	if pauseRR.Code != http.StatusOK || !mustDecode[struct{ OK, Paused bool }](t, pauseRR).Paused {
		t.Fatalf("pause = %d %s", pauseRR.Code, pauseRR.Body.String())
	}

	// Seed local + migrated crawler videos and verify crawler list excludes non-crawlers & missing-script crawlers,
	// while drive list excludes scriptcrawlers.
	vLocal := &catalog.Video{ID: "scriptcrawler-" + r1.ID + "-local", DriveID: r1.ID, FileID: "l.mp4", ThumbnailURL: "/p/thumb/l", PreviewStatus: "ready"}
	vMigrated := &catalog.Video{ID: "scriptcrawler-" + r1.ID + "-mig", DriveID: "p115-target", FileID: "m.mp4", ThumbnailURL: "/p/thumb/m", PreviewStatus: "ready"}
	seedVideo(t, cat, vLocal)
	seedVideo(t, cat, vMigrated)
	_, _ = cat.UpdateVideoFingerprintForSource(ctx, vLocal, "sha-l", "ready", "")

	list := mustDecode[[]crawlerDTO](t, doHandler(srv.handleListCrawlers, httptest.NewRequest(http.MethodGet, "/admin/api/crawlers", nil)))
	if len(list) != 2 {
		t.Fatalf("crawler list len = %d, want 2", len(list))
	}
	var mainCrawler crawlerDTO
	for _, c := range list {
		if c.ID == r1.ID {
			mainCrawler = c
		}
	}
	if mainCrawler.Name != "Demo Crawler" || mainCrawler.UploadDriveID != "p115-target" || mainCrawler.UploadProxy != "http://proxy.example:7890" ||
		!mainCrawler.Paused || mainCrawler.TotalCrawledCount != 2 || mainCrawler.LocalVideoCount != 1 || mainCrawler.MigratedVideoCount != 1 || mainCrawler.FingerprintReadyCount != 1 {
		t.Fatalf("main crawler dto = %+v", mainCrawler)
	}
	for _, d := range mustDecode[[]struct{ ID string }](t, doHandler(srv.handleListDrives, httptest.NewRequest(http.MethodGet, "/admin/api/drives", nil))) {
		if d.ID == r1.ID {
			t.Fatal("scriptcrawler leaked into drive list")
		}
	}

	// Delete stops, cleans local videos & imported script, while preserving migrated cloud video.
	stopped, removed := false, false
	srv.OnPrepareDriveDelete = func(_ context.Context, id string) error { stopped = id == r1.ID; return nil }
	srv.OnDriveDeleteCleanup = func(c context.Context, _ string) (int, error) { return 1, cat.DeleteVideo(c, vLocal.ID) }
	srv.OnDriveRemoved = func(id string) { removed = id == r1.ID }
	delRR := doHandler(srv.handleDeleteCrawler, requestWithRouteParam(http.MethodDelete, "/admin/api/crawlers/"+r1.ID, "id", r1.ID, nil))
	delRes := mustDecode[struct {
		OK            bool `json:"ok"`
		DeletedVideos int  `json:"deletedVideos"`
		DeletedScript bool `json:"deletedScript"`
	}](t, delRR)
	if delRR.Code != http.StatusOK || !delRes.OK || delRes.DeletedVideos != 1 || !delRes.DeletedScript || !stopped || !removed {
		t.Fatalf("delete crawler = %d %+v stopped=%v removed=%v", delRR.Code, delRes, stopped, removed)
	}
	if _, err := os.Stat(scriptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("imported script not removed: %v", err)
	}
	if _, err := cat.GetVideo(ctx, vMigrated.ID); err != nil {
		t.Fatalf("migrated video deleted: %v", err)
	}
}

func TestCrawlerScriptImportValidationAndGitHubURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	tmp := t.TempDir()
	srv := &AdminServer{Catalog: cat, LocalPreviewDir: filepath.Join(tmp, "previews")}

	// Metadata parsing must not execute script code, must sanitize traversal filenames, and must not create a tag prematurely.
	source := testCrawlerFeedHeader + "raise RuntimeError('must not execute')\n"
	fileRR := doHandler(srv.handleImportCrawlerScriptFile, multipartFileRequest(t, "/admin/api/crawlers/import-file", nil, "file", "../demo crawler.py", source))
	var imported struct {
		ScriptPath string               `json:"scriptPath"`
		Name       string               `json:"name"`
		Protocol   string               `json:"protocol"`
		Feeds      []scriptcrawler.Feed `json:"feeds"`
	}
	if fileRR.Code != http.StatusOK || json.Unmarshal(fileRR.Body.Bytes(), &imported) != nil ||
		filepath.Base(imported.ScriptPath) != "demo_crawler.py" || imported.Name != "Feed crawler" ||
		imported.Protocol != scriptcrawler.ProtocolV3 || len(imported.Feeds) != 2 {
		t.Fatalf("import file = %d %s", fileRR.Code, fileRR.Body.String())
	}
	if _, ok, _ := cat.LookupTagLabel(ctx, "Feed crawler"); ok {
		t.Fatal("import created crawler tag without videos")
	}

	// Rejects missing CRAWLER_NAME and non-.py files.
	if rr := doHandler(srv.handleImportCrawlerScriptFile, multipartFileRequest(t, "/admin/api/crawlers/import-file", nil, "file", "bad.py", "print(1)\n")); rr.Code != http.StatusBadRequest {
		t.Fatalf("missing name = %d", rr.Code)
	}
	if rr := doHandler(srv.handleImportCrawlerScriptFile, multipartFileRequest(t, "/admin/api/crawlers/import-file", nil, "file", "bad.txt", source)); rr.Code != http.StatusBadRequest {
		t.Fatalf("non-py file = %d", rr.Code)
	}

	// URL import exposes feeds and rejects non-.py URLs.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, source) }))
	defer upstream.Close()
	urlRR := doHandler(srv.handleImportCrawlerScriptURL, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers/import-url", strings.NewReader(`{"url":"`+upstream.URL+`/crawler.py"}`)))
	if urlRR.Code != http.StatusOK || len(mustDecode[struct{ Feeds []scriptcrawler.Feed }](t, urlRR).Feeds) != 2 {
		t.Fatalf("import url = %d %s", urlRR.Code, urlRR.Body.String())
	}
	if rr := doHandler(srv.handleImportCrawlerScriptURL, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers/import-url", strings.NewReader(`{"url":"`+upstream.URL+`/crawler.txt"}`))); rr.Code != http.StatusBadRequest {
		t.Fatalf("non-py url = %d", rr.Code)
	}

	// GitHub blob URL conversion.
	gh, _ := url.Parse("https://github.com/Just-Spider/SpiderFor91/blob/main/91Porn/91Porn.py")
	if got := crawlerScriptDownloadURL(gh).String(); got != "https://raw.githubusercontent.com/Just-Spider/SpiderFor91/main/91Porn/91Porn.py" {
		t.Fatalf("github blob = %q", got)
	}
	other, _ := url.Parse("https://example.com/crawlers/demo.py")
	if crawlerScriptDownloadURL(other).String() != other.String() {
		t.Fatal("non-github URL altered")
	}
}

func TestCrawlerScriptPortableReferences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat := openTestCatalog(t)
	srv := &AdminServer{Catalog: cat, LocalPreviewDir: filepath.Join(root, "data", "previews")}

	script, err := srv.saveCrawlerScript(ctx, "demo.py", strings.NewReader("CRAWLER_NAME = 'Portable'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(filepath.Join(root, "data", "crawler-scripts"), script)
	rel = filepath.ToSlash(rel)

	save := func(path string) *catalog.Drive {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"id": "crawler", "scriptPath": path})
		if rr := doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", bytes.NewReader(b))); rr.Code != http.StatusOK {
			t.Fatalf("save = %d %s", rr.Code, rr.Body.String())
		}
		d, err := cat.GetDrive(ctx, "crawler")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	if d := save(script); d.Credentials["script_file"] != rel || d.Credentials["script_path"] != "" {
		t.Fatalf("stored non-portable ref: %v", d.Credentials)
	}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(filepath.Join(root, "data"), moved); err != nil {
		t.Fatal(err)
	}
	srv.LocalPreviewDir = filepath.Join(moved, "previews")
	d := save("")
	movedScript := filepath.Join(moved, "crawler-scripts", filepath.FromSlash(rel))
	if dto := srv.crawlerDTOForDrive(d, catalog.CrawlerAssetCounts{}, DriveGenerationStatuses{}); dto.ScriptPath != movedScript || dto.Name != "Portable" {
		t.Fatalf("after move = %+v", dto)
	}

	external := filepath.Join(root, "external.py")
	_ = os.WriteFile(external, []byte("CRAWLER_NAME = 'External'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"), 0o600)
	if d = save(external); d.Credentials["script_file"] != "" || d.Credentials["script_path"] != external {
		t.Fatalf("switch to external = %v", d.Credentials)
	}
	if d = save(movedScript); d.Credentials["script_file"] != rel || d.Credentials["script_path"] != "" {
		t.Fatalf("switch back = %v", d.Credentials)
	}
	if removed, err := srv.removeImportedCrawlerScript(d); err != nil || !removed {
		t.Fatalf("remove imported = %v %v", removed, err)
	}
	if _, err := os.Stat(external); err != nil {
		t.Fatalf("external script deleted: %v", err)
	}
}

func TestCrawlerScriptReplacementRequiresConfirmationAndConcurrentSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	dbPath := filepath.Join(root, "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	applied := 0
	srv := &AdminServer{Catalog: cat, LocalPreviewDir: filepath.Join(root, "previews"), OnDriveRuntimeConfigChanged: func(string) error { applied++; return nil }}
	importDir, _ := srv.crawlerScriptImportDir()
	_ = os.MkdirAll(importDir, 0o755)
	original := filepath.Join(importDir, "91Porn.py")
	oldSource := "CRAWLER_NAME = 'Original'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"
	_ = os.WriteFile(original, []byte(oldSource), 0o600)
	for _, id := range []string{"crawler", "other"} {
		_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: id, Kind: scriptcrawler.Kind, Name: "Original", Credentials: map[string]string{"script_file": "91Porn.py", "feed_id": "default"}})
	}

	assertOriginal := func(id string) {
		t.Helper()
		d, _ := cat.GetDrive(ctx, id)
		p, _ := srv.crawlerScriptPath(d.Credentials)
		data, _ := os.ReadFile(original)
		if p != original || d.Name != "Original" || string(data) != oldSource {
			t.Fatalf("unconfirmed edit modified %s: path=%q name=%q", id, p, d.Name)
		}
	}

	// Importing candidate revisions creates distinct files without affecting active or sibling crawlers.
	imp1 := mustDecode[struct{ ScriptPath string }](t, doHandler(srv.handleImportCrawlerScriptFile, multipartFileRequest(t, "/admin/api/crawlers/import-file", nil, "file", "91Porn.py", "CRAWLER_NAME = 'Cand1'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"))).ScriptPath
	newSource := "CRAWLER_NAME = 'Confirmed'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, newSource) }))
	defer upstream.Close()
	imp2 := mustDecode[struct{ ScriptPath string }](t, doHandler(srv.handleImportCrawlerScriptURL, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers/import-url", strings.NewReader(`{"url":"`+upstream.URL+`/91Porn.py"}`)))).ScriptPath
	if imp1 == original || imp2 == original || imp1 == imp2 {
		t.Fatalf("imports collided: orig=%q imp1=%q imp2=%q", original, imp1, imp2)
	}
	assertOriginal("crawler")
	assertOriginal("other")

	save := func(feed string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"id": "crawler", "scriptPath": imp2, "selectedFeedId": feed, "targetNew": "10"})
		return doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", bytes.NewReader(b)))
	}
	// Invalid feed or failed DB persistence leaves active revision untouched.
	if save("removed").Code != http.StatusBadRequest {
		t.Fatal("invalid feed accepted")
	}
	db, _ := sql.Open("sqlite", dbPath)
	defer db.Close()
	_, _ = db.Exec(`CREATE TRIGGER reject_crawler_save BEFORE UPDATE ON drives WHEN OLD.id = 'crawler' BEGIN SELECT RAISE(ABORT, 'save rejected'); END`)
	if save("default").Code != http.StatusInternalServerError || applied != 0 {
		t.Fatal("failed persistence applied revision")
	}
	assertOriginal("crawler")
	_, _ = db.Exec(`DROP TRIGGER reject_crawler_save`)

	if save("default").Code != http.StatusOK || applied != 1 {
		t.Fatal("confirmed replacement failed")
	}
	d, _ := cat.GetDrive(ctx, "crawler")
	if active, _ := srv.crawlerScriptPath(d.Credentials); active != imp2 || d.Name != "Confirmed" {
		t.Fatalf("confirmed revision not active: %+v %q", d, active)
	}
	assertOriginal("other")

	// Concurrent imports with same filename yield distinct independent files.
	const n = 12
	paths := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			src := fmt.Sprintf("CRAWLER_NAME = 'C%d'\nCRAWLER_PROTOCOL = 'crawler.v3'\n", i)
			p, err := srv.saveCrawlerScript(ctx, "91Porn.py", strings.NewReader(src), maxCrawlerScriptBytes)
			if err != nil {
				t.Errorf("concurrent import %d: %v", i, err)
				return
			}
			paths[i] = p
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			t.Fatalf("concurrent import collision: %q", p)
		}
		seen[p] = true
	}
}

func TestCrawlerFeedSelectionAndDryRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat := openTestCatalog(t)
	srv := &AdminServer{Catalog: cat, LocalPreviewDir: filepath.Join(root, "previews")}
	script := filepath.Join(root, "crawler.py")
	_ = os.WriteFile(script, []byte(testCrawlerFeedHeader), 0o600)

	save := func(feed *string, want int) {
		t.Helper()
		body := map[string]any{"id": "crawler", "scriptPath": script, "targetNew": "10"}
		if feed != nil {
			body["selectedFeedId"] = *feed
		}
		b, _ := json.Marshal(body)
		if rr := doHandler(srv.handleUpsertCrawler, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers", bytes.NewReader(b))); rr.Code != want {
			t.Fatalf("save=%d want=%d body=%s", rr.Code, want, rr.Body.String())
		}
	}
	dto := func() crawlerDTO {
		return mustDecode[[]crawlerDTO](t, doHandler(srv.handleListCrawlers, httptest.NewRequest(http.MethodGet, "/admin/api/crawlers", nil)))[0]
	}

	save(nil, http.StatusOK)
	if c := dto(); c.SelectedFeedID != "latest" || len(c.Feeds) != 2 || c.ScriptError != "" {
		t.Fatalf("default feed = %+v", c)
	}
	hot := "hot"
	save(&hot, http.StatusOK)
	save(nil, http.StatusOK)
	if dto().SelectedFeedID != "hot" {
		t.Fatal("feed selection not preserved")
	}
	for _, bad := range []string{"", "removed"} {
		save(&bad, http.StatusBadRequest)
	}
	_ = os.WriteFile(script, []byte(strings.Replace(testCrawlerFeedHeader, `,{"id":"hot","label":"最热"}`, "", 1)), 0o600)
	if c := dto(); c.SelectedFeedID != "hot" || c.ScriptError == "" || len(c.Feeds) != 1 {
		t.Fatalf("removed feed not surfaced: %+v", c)
	}
	save(nil, http.StatusBadRequest)
	if d, _ := cat.GetDrive(ctx, "crawler"); d.Credentials["feed_id"] != "hot" {
		t.Fatal("failed save clobbered feed_id")
	}

	if _, err := exec.LookPath("python3"); err != nil {
		return
	}
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-0/2048")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte{0})
	}))
	defer media.Close()
	runScript := filepath.Join(root, "run.py")
	_ = os.WriteFile(runScript, []byte(testCrawlerFeedHeader+fmt.Sprintf(`import json, sys
job = json.load(open(sys.argv[sys.argv.index("--job") + 1]))
for line in sys.stdin:
    c = json.loads(line)
    r = {"request_id": c["request_id"]}
    if c["type"] == "discover": r.update(type="page", items=[dict(discovery_key="one", locator={})], next_cursor=None)
    elif c["type"] == "resolve": r.update(type="item", discovery_key="one", source_id="one", title=job["feed_id"], media=dict(type="url", url=%q))
    else: r.update(type="stopped")
    print(json.dumps(r), flush=True)
    if r["type"] == "stopped": break
`, media.URL)), 0o755)

	okBody, _ := json.Marshal(map[string]string{"scriptPath": runScript, "selectedFeedId": "hot"})
	res := mustDecode[scriptcrawler.DryRunResult](t, doHandler(srv.handleTestCrawlerScript, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers/test-script", bytes.NewReader(okBody))))
	if !res.OK || res.FeedID != "hot" || len(res.Items) != 1 || res.Items[0].Title != "hot" || res.MediaCheck == nil || !res.MediaCheck.OK || res.MediaCheck.ContentLength != 2048 {
		t.Fatalf("dry-run = %+v", res)
	}
	badBody, _ := json.Marshal(map[string]string{"scriptPath": runScript, "selectedFeedId": "removed"})
	if badRes := mustDecode[scriptcrawler.DryRunResult](t, doHandler(srv.handleTestCrawlerScript, httptest.NewRequest(http.MethodPost, "/admin/api/crawlers/test-script", bytes.NewReader(badBody)))); badRes.OK {
		t.Fatalf("invalid feed dry-run accepted: %+v", badRes)
	}
}

func TestCrawlerTasksRunDetailAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "crawler", Kind: "scriptcrawler", Credentials: map[string]string{"script_path": "/unused.py"}})
	_ = cat.CreateCrawlerTask(ctx, crawljob.Result{TaskID: "prev", DriveID: "crawler", State: "completed", NewVideos: 2, AcceptedAt: time.Now().Add(-time.Minute)})
	task := crawljob.Result{TaskID: "accepted-task", DriveID: "crawler", State: "queued", TargetNew: 3, AcceptedAt: time.Now()}

	cancelCalls := 0
	srv := &AdminServer{
		Catalog:               cat,
		OnCrawlerRunRequested: func(c context.Context, _ string) (string, error) { return task.TaskID, cat.CreateCrawlerTask(c, task) },
		OnCrawlerTaskCancel:   func(string, string) bool { cancelCalls++; return true },
	}
	taskReq := func(method, path string) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", "crawler")
		rc.URLParams.Add("taskID", "accepted-task")
		return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	}

	runRR := doHandler(srv.handleRunCrawler, taskReq(http.MethodPost, "/admin/api/crawlers/crawler/run"))
	if acc := mustDecode[struct {
		Accepted bool   `json:"accepted"`
		TaskID   string `json:"taskId"`
	}](t, runRR); runRR.Code != http.StatusAccepted || !acc.Accepted || acc.TaskID != task.TaskID {
		t.Fatalf("run = %d %+v", runRR.Code, acc)
	}
	list := mustDecode[[]crawlerDTO](t, doHandler(srv.handleListCrawlers, httptest.NewRequest(http.MethodGet, "/admin/api/crawlers", nil)))
	detail := mustDecode[struct{ Task crawljob.Result }](t, doHandler(srv.handleGetCrawlerTask, taskReq(http.MethodGet, "/admin/api/crawlers/crawler/tasks/accepted-task")))
	if len(list) != 1 || list[0].CurrentTask == nil || list[0].CurrentTask.TaskID != task.TaskID ||
		list[0].LastCrawlResult == nil || list[0].LastCrawlResult.TaskID != "prev" || detail.Task.TargetNew != 3 {
		t.Fatalf("list=%+v detail=%+v", list, detail)
	}

	// Failed admission returns 409; cancel active returns 202, cancel terminal returns 409 without hook call.
	srv.OnCrawlerRunRequested = func(context.Context, string) (string, error) { return "", errors.New("busy") }
	if doHandler(srv.handleRunCrawler, taskReq(http.MethodPost, "/run")).Code != http.StatusConflict {
		t.Fatal("failed admission should return 409")
	}
	if doHandler(srv.handleCancelCrawlerTask, taskReq(http.MethodPost, "/cancel")).Code != http.StatusAccepted || cancelCalls != 1 {
		t.Fatalf("active cancel failed: calls=%d", cancelCalls)
	}
	task.State = "canceled"
	_ = cat.SaveCrawlerTask(ctx, task)
	if doHandler(srv.handleCancelCrawlerTask, taskReq(http.MethodPost, "/cancel")).Code != http.StatusConflict || cancelCalls != 1 {
		t.Fatalf("terminal cancel should return 409 without calling hook: calls=%d", cancelCalls)
	}
}

func TestCrawlerManualUploadAndPersistedOutcome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "crawler", Kind: "scriptcrawler", Credentials: map[string]string{"script_path": "/tmp/e.py", "upload_drive_id": "target"}})
	seedVideo(t, cat, &catalog.Video{ID: "scriptcrawler-crawler-1", DriveID: "crawler", FileID: "1.mp4", Size: 10, FingerprintStatus: "failed", PreviewStatus: "failed"})

	res := uploadjob.Result{DriveID: "crawler", State: "failed", FailedCount: 1, FinishedAt: time.Now()}
	res.AddIssue(uploadjob.Issue{VideoID: "video", Reason: "missing_file", Message: "missing"})
	_ = cat.SaveCrawlerUploadResult(ctx, res)

	called := 0
	srv := &AdminServer{Catalog: cat, OnCrawlerUploadRequested: func(id string) (bool, string) { called++; return id == "crawler", "" }}
	rr := doHandler(srv.handleUploadCrawlerVideos, requestWithRouteParam(http.MethodPost, "/admin/api/crawlers/crawler/upload", "id", "crawler", nil))
	if rr.Code != http.StatusAccepted || !mustDecode[struct{ Accepted bool }](t, rr).Accepted || called != 1 {
		t.Fatalf("upload = %d %s called=%d", rr.Code, rr.Body.String(), called)
	}

	srv.OnCrawlerUploadRequested = func(string) (bool, string) { return false, "target unavailable" }
	rej := mustDecode[struct {
		Accepted bool   `json:"accepted"`
		Message  string `json:"message"`
	}](t, doHandler(srv.handleUploadCrawlerVideos, requestWithRouteParam(http.MethodPost, "/admin/api/crawlers/crawler/upload", "id", "crawler", nil)))
	if rej.Accepted || rej.Message != "target unavailable" {
		t.Fatalf("rejected upload = %+v", rej)
	}

	list := mustDecode[[]crawlerDTO](t, doHandler(srv.handleListCrawlers, httptest.NewRequest(http.MethodGet, "/admin/api/crawlers", nil)))
	if len(list) != 1 || list[0].LastUploadResult == nil || list[0].LastUploadResult.Issues[0].Reason != "missing_file" {
		t.Fatalf("list lastUploadResult = %+v", list)
	}
}
