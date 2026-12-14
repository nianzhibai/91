package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
	"gopkg.in/yaml.v3"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fakeTransport struct {
	answer   func(int64, string)
	run      func(context.Context, func(user) error, func(context.Context, []update) error, func(bool)) error
	download func(context.Context, string, io.WriterAt) error
	resolve  func(context.Context, messageLink) ([]*message, error)
	send     func(context.Context, catalog.TelegramReceipt, botMessage) (int64, error)
	commands func(context.Context) error
}

func (f *fakeTransport) Run(ctx context.Context, ready func(user) error, handle func(context.Context, []update) error, conn func(bool)) error {
	if f.run != nil {
		return f.run(ctx, ready, handle, conn)
	}
	if err := ready(user{ID: 123, Username: "test_bot"}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeTransport) AnswerCallback(_ context.Context, id int64, text string) error {
	if f.answer != nil {
		f.answer(id, text)
	}
	return nil
}
func (f *fakeTransport) Synced() bool { return true }
func (f *fakeTransport) Self(context.Context) (user, error) {
	return user{ID: 123, Username: "test_bot"}, nil
}
func (f *fakeTransport) ResolveMediaLink(ctx context.Context, link messageLink) ([]*message, error) {
	if f.resolve != nil {
		return f.resolve(ctx, link)
	}
	return nil, errors.New("unavailable")
}
func (f *fakeTransport) Download(ctx context.Context, id string, w io.WriterAt) error {
	if f.download != nil {
		return f.download(ctx, id, w)
	}
	_, err := w.WriteAt([]byte("video"), 0)
	return err
}
func (f *fakeTransport) Send(ctx context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
	if f.send != nil {
		return f.send(ctx, r, m)
	}
	return 55, nil
}
func (f *fakeTransport) SetCommands(ctx context.Context, _ bool) error {
	if f.commands != nil {
		return f.commands(ctx)
	}
	return nil
}

func testService(t *testing.T) (*Service, *catalog.Catalog) {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	must(t, err)
	t.Cleanup(func() { _ = cat.Close() })
	cfg := config.Telegram{Enabled: true, APIID: 12345, APIHash: "0123456789abcdef0123456789abcdef", BotToken: "123:test", AllowedUserIDs: []int64{42}, LocalFilesRoot: t.TempDir()}
	must(t, cfg.Validate())
	s := New(cfg, cfg.BotToken, cat, t.TempDir(), 1)
	s.botID, s.status.State, s.client = 123, "connected", &fakeTransport{}
	_, err = cat.TelegramPaused(context.Background(), 123)
	must(t, err)
	return s, cat
}

func videoUpdate(id, userID int64) update {
	m := &message{ID: id, Date: 1789975384, From: user{ID: userID}, Caption: "海边日落", Video: &media{FileID: "file", UniqueID: "unique", Name: "sunset.mp4", Size: 5, MIME: "video/mp4"}}
	m.Chat.Type, m.Chat.ID = "private", userID
	return update{ID: id, Message: m}
}

func integrationFixture(t *testing.T) (*Integration, config.Telegram) {
	t.Helper()
	s, cat := testService(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	must(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	mgr, err := config.NewManager(path)
	must(t, err)
	cfg := s.cfg
	cfg.StorageDirectory = cfg.LocalFilesRoot
	i := NewIntegration(cat, mgr, s.uploadDir, 1)
	i.newTransport = func(config.Telegram, string) (transport, error) { return &fakeTransport{}, nil }
	return i, cfg
}

func applyIntegrationYAML(t *testing.T, i *Integration, cfg config.Telegram) {
	t.Helper()
	raw, err := yaml.Marshal(map[string]any{"telegram": cfg})
	must(t, err)
	if res, err := i.configManager.ReplaceYAML(raw, ""); err != nil || res.RestartRequired {
		t.Fatalf("save yaml: %+v %v", res, err)
	}
	i.reconcile(context.Background())
}

func waitForIntegration(t *testing.T, i *Integration, state string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if i.Status().State == state {
			return
		}
	}
	t.Fatalf("expected %s, got %+v", state, i.Status())
}

func TestReceiptsDeduplicateMessagesAndQueueLimits(t *testing.T) {
	s, cat := testService(t)
	s.cfg.MaxPendingJobs = 1
	ctx := context.Background()
	second := videoUpdate(4, 42)
	second.Message.Video.UniqueID = "second"
	idCmd := videoUpdate(5, 99)
	idCmd.Message.Video, idCmd.Message.Text = nil, "/id"
	for _, u := range []update{videoUpdate(1, 42), videoUpdate(1, 42), videoUpdate(2, 42), videoUpdate(3, 99), second, idCmd} {
		must(t, s.accept(ctx, u))
	}
	if jobs, err := cat.ListImportJobs(ctx, "telegram", "", 0, 30); err != nil || len(jobs) != 1 || len(jobs[0].Tags) != 0 {
		t.Fatalf("jobs=%+v err=%v", jobs, err)
	}
	if pub, err := cat.ListRemoteUploadJobs(ctx, 30); err != nil || len(pub) != 0 {
		t.Fatalf("leaked into HTTP list: %v %v", pub, err)
	}
	rs, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(rs) != 4 || rs[0].JobID != rs[1].JobID || rs[2].JobID != "" || !strings.Contains(renderReceiptMessage(rs[3], false, "").text, "<code>99</code>") {
		t.Fatalf("receipts=%+v err=%v", rs, err)
	}
}

func TestAcceptAndFetchValidateVideoSizeLimits(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		kind, sizeField string
		wantAccept      bool
	}{{"video", "", false}, {"video", `,"file_size":6`, false}, {"video", `,"file_size":5`, true}, {"document", `,"file_size":6`, false}} {
		s, cat := testService(t)
		s.cfg.MaxFileSizeBytes = 5
		var u update
		must(t, json.Unmarshal([]byte(fmt.Sprintf(`{"update_id":1,"message":{"message_id":1,"from":{"id":42},"chat":{"id":42,"type":"private"},"%s":{"file_id":"f","file_unique_id":"u","file_name":"v.mp4","mime_type":"video/mp4"%s}}}`, tc.kind, tc.sizeField)), &u))
		must(t, s.accept(ctx, u))
		if jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 10); (len(jobs) == 1) != tc.wantAccept {
			t.Fatalf("%+v: jobs=%+v", tc, jobs)
		}
	}
	for _, size := range []int64{0, 6} {
		s, cat := testService(t)
		s.cfg.MaxFileSizeBytes = 5
		must(t, cat.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: 1, ChatID: 42, MessageID: 1, SenderID: 42},
			&catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: "f", UniqueID: "u", FileName: "v.mp4", MIME: "video/mp4", Size: size}, "q", "v", 100))
		job, _ := cat.GetRemoteUploadJob(ctx, "q")
		var reqs atomic.Int64
		s.client = &fakeTransport{download: func(context.Context, string, io.WriterAt) error { reqs.Add(1); return nil }}
		_, err := s.Fetch(ctx, job, func(string, int64, int64) error { t.Fatal("progress called"); return nil })
		var se *mediaimport.SourceError
		if !errors.As(err, &se) || se.WaitForAvailability || se.RetryAfter != 0 || reqs.Load() != 0 {
			t.Fatalf("size %d: err=%v reqs=%d", size, err, reqs.Load())
		}
		if _, err := cat.TelegramLocalFile(ctx, job.ID+".media"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("invalid size reserved storage: %v", err)
		}
	}
}

func TestFetchDownloadsDirectlyAndReusesCompletedAcquisition(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	must(t, s.accept(ctx, videoUpdate(1, 42)))
	jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 10)
	calls := 0
	s.client = &fakeTransport{download: func(_ context.Context, _ string, w io.WriterAt) error {
		calls++
		_, _ = w.WriteAt([]byte("deo"), 2)
		_, err := w.WriteAt([]byte("vi"), 0)
		return err
	}}
	var progress []int64
	report := func(_ string, done, _ int64) error { progress = append(progress, done); return nil }
	source, err := s.Fetch(ctx, jobs[0], report)
	must(t, err)
	if body, err := os.ReadFile(source.Path); err != nil || string(body) != "video" || filepath.Base(filepath.Dir(source.Path)) != "library" {
		t.Fatalf("source=%+v err=%v", source, err)
	}
	_, err = s.Fetch(ctx, jobs[0], report)
	must(t, err)
	if calls != 1 || len(progress) < 2 || progress[len(progress)-1] != 5 {
		t.Fatalf("calls=%d progress=%v", calls, progress)
	}
}

func TestFailedDownloadsCleanArtifactsAndRecheckAuth(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{"vide", "video-too-large"} {
		s, cat := testService(t)
		must(t, s.accept(ctx, videoUpdate(1, 42)))
		jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 10)
		s.client = &fakeTransport{download: func(_ context.Context, _ string, w io.WriterAt) error {
			_, err := w.WriteAt([]byte(body), 0)
			return err
		}}
		if _, err := s.Fetch(ctx, jobs[0], func(string, int64, int64) error { return nil }); err == nil {
			t.Fatalf("invalid size %q accepted", body)
		}
		if entries, _ := os.ReadDir(filepath.Join(s.cfg.LocalFilesRoot, "library")); len(entries) != 0 {
			t.Fatalf("partial artifacts survived: %v", entries)
		}
		// Revoked sender is blocked before transport download is invoked.
		s.client = &fakeTransport{download: func(context.Context, string, io.WriterAt) error { t.Fatal("unauthorized download"); return nil }}
		s.cfg.AllowedUserIDs = nil
		if _, err := s.Fetch(ctx, jobs[0], func(string, int64, int64) error { return nil }); err == nil {
			t.Fatal("revoked sender downloaded")
		}
	}
}

type failingWriterAt struct{ err error }

func (w failingWriterAt) WriteAt([]byte, int64) (int, error) { return 0, w.err }

func TestDownloadFailuresKeepOriginAndRetryPolicy(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"disk", "progress", "cancel", "size", "connection", "permission"} {
		s, cat := testService(t)
		must(t, s.accept(ctx, videoUpdate(1, 42)))
		jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 10)
		s.client = &fakeTransport{download: func(_ context.Context, _ string, out io.WriterAt) error {
			switch kind {
			case "disk":
				out.(*downloadWriter).file = failingWriterAt{&os.PathError{Op: "write", Path: "PRIVATE_PATH", Err: syscall.ENOSPC}}
			case "permission":
				cfg := s.settings()
				cfg.AllowedUserIDs = nil
				s.applySettings(cfg)
			case "connection":
				return telegramError(errors.New("PRIVATE_PROXY_PASSWORD"))
			}
			data := []byte("video")
			if kind == "size" {
				data = []byte("too large")
			}
			_, err := out.WriteAt(data, 0)
			return telegramError(fmt.Errorf("download: %w", err))
		}}
		_, err := s.Fetch(ctx, jobs[0], func(_ string, done, _ int64) error {
			if done > 0 && kind == "progress" {
				return errors.New("PRIVATE_DB")
			}
			if done > 0 && kind == "cancel" {
				return catalog.ErrRemoteUploadCanceled
			}
			return nil
		})
		if kind == "cancel" {
			if !errors.Is(err, catalog.ErrRemoteUploadCanceled) {
				t.Fatalf("cancel err=%v", err)
			}
			continue
		}
		var src *mediaimport.SourceError
		if !errors.As(err, &src) || strings.Contains(err.Error(), "PRIVATE") ||
			src.WaitForAvailability != (kind == "disk" || kind == "progress") || (src.RetryAfter > 0) != (kind == "connection") {
			t.Fatalf("kind=%s err=%v src=%+v", kind, err, src)
		}
	}
}

func TestDirectTelegramImportValidatesPublishesAndDeduplicates(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	fixture := filepath.Join(t.TempDir(), "fixture.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=blue:s=32x32:d=0.2", "-c:v", "mpeg4", "-y", fixture).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	data, err := os.ReadFile(fixture)
	must(t, err)

	s, cat := testService(t)
	ctx := context.Background()
	s.client = &fakeTransport{download: func(_ context.Context, _ string, w io.WriterAt) error { _, err := w.WriteAt(data, 0); return err }}
	saved := make(chan *catalog.Video, 3)
	mgr, err := mediaimport.New(mediaimport.Config{Catalog: cat, TelegramSource: s, UploadDir: s.uploadDir, DiskReserve: 1, OnVideoUploaded: func(v *catalog.Video) { saved <- v }})
	must(t, err)
	must(t, mgr.Start(ctx))
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		must(t, mgr.Shutdown(sCtx))
	}()
	s.SetWake(mgr.Wake)

	single, a1, a2 := videoUpdate(1, 42), albumVideo(10, ""), albumVideo(11, "")
	single.Message.Video.Size, a1.Message.Video.Size, a2.Message.Video.Size = int64(len(data)), int64(len(data)), int64(len(data))
	for _, u := range []update{single, albumPhoto(9, "共同标题"), a1, a2} {
		must(t, s.accept(ctx, u))
	}
	flushTestAlbum(t, s)

	storage := telegramstorage.New(cat, func() string { return s.cfg.LocalFilesRoot })
	var albumDir string
	for range 3 {
		select {
		case v := <-saved:
			stored, err := storage.LocalPath(ctx, v.FileID)
			must(t, err)
			if actual, err := os.ReadFile(stored); err != nil || string(actual) != string(data) || v.DriveID != telegramstorage.DriveID || v.PreviewStatus != "pending" {
				t.Fatalf("imported video=%+v err=%v", v, err)
			}
			if v.ParentID != catalog.TelegramLibraryRootID {
				if albumDir != "" && albumDir != v.ParentID {
					t.Fatalf("album split: %q vs %q", albumDir, v.ParentID)
				}
				albumDir = v.ParentID
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for import")
		}
	}
	if col, err := cat.ListVisibleVideosByDirectory(ctx, telegramstorage.DriveID, albumDir); err != nil || len(col) != 2 {
		t.Fatalf("album collection=%d err=%v", len(col), err)
	}
	if entries, _ := os.ReadDir(s.uploadDir); len(entries) != 0 {
		t.Fatalf("copied file into uploads: %v", entries)
	}

	single.ID, single.Message.ID = 21, 21
	must(t, s.accept(ctx, single))
	if jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 30); len(jobs) != 3 {
		t.Fatalf("duplicate created extra job: %+v", jobs)
	}
	rs, _ := cat.PendingTelegramReceipts(ctx, 123)
	foundDup := false
	for _, r := range rs {
		foundDup = foundDup || (r.MessageID == 21 && len(r.DuplicateJobIDs) == 1)
	}
	if !foundDup {
		t.Fatalf("missing duplicate receipt metadata: %+v", rs)
	}
}

func TestIntegrationLivePolicyUpdateAndUnconfiguredShutdown(t *testing.T) {
	unconf, _ := integrationFixture(t)
	unconf.Start(context.Background())
	sCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	must(t, unconf.Shutdown(sCtx))
	if unconf.session() != nil || unconf.Status().State != "disabled" {
		t.Fatal("unconfigured receiver started")
	}
	if _, err := unconf.Test(sCtx); err == nil {
		t.Fatal("probe succeeded without receiver")
	}

	i, cfg := integrationFixture(t)
	ctx := context.Background()
	started, release := make(chan struct{}), make(chan struct{})
	i.newTransport = func(config.Telegram, string) (transport, error) {
		return &fakeTransport{download: func(ctx context.Context, _ string, w io.WriterAt) error {
			_, _ = w.WriteAt([]byte("vi"), 0)
			close(started)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				_, err := w.WriteAt([]byte("deo"), 2)
				return err
			}
		}}, nil
	}
	applyIntegrationYAML(t, i, cfg)
	defer i.stop()
	waitForIntegration(t, i, "connected")
	old := i.session()
	must(t, old.accept(ctx, videoUpdate(1, 42)))
	jobs, _ := i.cat.ListImportJobs(ctx, "telegram", "", 0, 10)
	res := make(chan error, 1)
	go func() { _, err := i.Fetch(ctx, jobs[0], func(string, int64, int64) error { return nil }); res <- err }()
	<-started

	cfg.UploadDriveID, cfg.UploadProxy = "cloud", "socks5h://u:SECRET_PW@proxy.example:1080"
	cfg.SiteBaseURL, cfg.MaxPendingJobs, cfg.MaxFileSizeBytes, cfg.FetchTimeoutSeconds = "https://new.example.com", 1, 100, 60
	cfg.AllowedUserIDs = []int64{42, 77}
	applyIntegrationYAML(t, i, cfg)
	if i.session() != old || old.runCtx.Err() != nil || !i.Allowed(77) {
		t.Fatal("policy update replaced or canceled receiver")
	}
	if raw, _ := json.Marshal(i.Status()); strings.Contains(string(raw), "SECRET_PW") || strings.Contains(string(raw), cfg.APIHash) {
		t.Fatal("status leaked credentials")
	}
	u := videoUpdate(2, 77)
	u.Message.Video.UniqueID = "another"
	must(t, old.accept(ctx, u))
	if got, _ := i.cat.ListImportJobs(ctx, "telegram", "", 0, 10); len(got) != 1 {
		t.Fatal("updated MaxPendingJobs not applied")
	}
	close(release)
	must(t, <-res)

	cfg.Enabled = false
	applyIntegrationYAML(t, i, cfg)
	if i.session() != nil || i.Status().State != "disabled" {
		t.Fatal("disable retained receiver")
	}
}

func TestIntegrationTransportChangesReconnectAndRetryActiveDownload(t *testing.T) {
	i, cfg := integrationFixture(t)
	ctx := context.Background()
	applyIntegrationYAML(t, i, cfg)
	defer i.stop()
	waitForIntegration(t, i, "connected")
	origRoot := i.session().cfg.LocalFilesRoot

	for _, apply := range []func(){
		func() { cfg.DownloadThreads = 8 },
		func() { cfg.ConnectionProxy = "socks5h://u:PRIVATE_PW@proxy.example:1080" },
		func() { cfg.ConnectionProxy = "" },
	} {
		old := i.session()
		apply()
		applyIntegrationYAML(t, i, cfg)
		waitForIntegration(t, i, "connected")
		if cur := i.session(); cur == old || old.runCtx.Err() == nil || cur.cfg.DownloadThreads != cfg.DownloadThreads || cur.cfg.LocalFilesRoot != origRoot {
			t.Fatal("transport change did not replace receiver cleanly")
		}
		if raw, _ := json.Marshal(i.Status()); strings.Contains(string(raw), "PRIVATE_PW") || strings.Contains(string(raw), "connection_proxy") {
			t.Fatal("status leaked proxy secret")
		}
	}
	s := New(cfg, cfg.BotToken, i.cat, i.uploadDir, 1)
	s.botID, s.status.State = 123, "connected"
	s.runCtx, s.cancel = context.WithCancel(ctx)
	started := make(chan struct{})
	s.client = &fakeTransport{download: func(ctx context.Context, _ string, _ io.WriterAt) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	i.active = s
	must(t, s.accept(ctx, videoUpdate(1, 42)))
	jobs, _ := i.cat.ListImportJobs(ctx, "telegram", "", 0, 10)
	res := make(chan error, 1)
	go func() { _, err := i.Fetch(ctx, jobs[0], func(string, int64, int64) error { return nil }); res <- err }()
	<-started
	i.stop()
	var retry *mediaimport.SourceError
	if err := <-res; !errors.As(err, &retry) || !retry.WaitForAvailability {
		t.Fatalf("stopped download err=%v, want WaitForAvailability", err)
	}
}
