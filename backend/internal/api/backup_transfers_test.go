package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/backuptransfer"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
)

type transferTestBackupEnv struct {
	root    string
	catalog *catalog.Catalog
	backups *backup.Manager
}

type failFirstChunkResponseTransport struct {
	base          http.RoundTripper
	rangeRequests atomic.Int32
	failed        atomic.Bool
}

func (tr *failFirstChunkResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.base.RoundTrip(req)
	if err != nil || req.Method != http.MethodPut || !strings.Contains(req.URL.Path, "/ranges/") {
		return resp, err
	}
	tr.rangeRequests.Add(1)
	if !tr.failed.CompareAndSwap(false, true) {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil, io.ErrUnexpectedEOF
}

type cancelBlockingBody struct {
	io.ReadCloser
	started     chan struct{}
	released    chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
}

func (b *cancelBlockingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.startedOnce.Do(func() { close(b.started) })
		<-b.released
	}
	return n, err
}

func (b *cancelBlockingBody) Close() error {
	b.releaseOnce.Do(func() { close(b.released) })
	return b.ReadCloser.Close()
}

func newTransferTestBackupEnv(t *testing.T) *transferTestBackupEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		Server:  config.Server{Listen: "127.0.0.1:9192"},
		Storage: config.Storage{DataDir: root, DBPath: filepath.Join(root, "91.db"), LocalPreviewDir: filepath.Join(root, "previews")},
	}
	_ = os.MkdirAll(cfg.Storage.LocalPreviewDir, 0o700)
	configBody, _ := yaml.Marshal(cfg)
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, configBody, 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := backup.NewManager(backup.Config{Catalog: cat, AppConfig: cfg, ConfigPath: configPath, AppVersion: "v1.0.0"})
	if err != nil {
		_ = cat.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.Close()
		_ = cat.Close()
	})
	return &transferTestBackupEnv{root: root, catalog: cat, backups: manager}
}

func createTransferTestBackup(t *testing.T, manager *backup.Manager) backup.BackupRecord {
	t.Helper()
	if _, err := manager.Create(context.Background(), backup.BackupSelection{UserInfo: true}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if st := manager.Current(); st != nil && st.State == "completed" {
			res, err := manager.List(context.Background())
			if err != nil || len(res.Backups) != 1 || res.Backups[0].VerificationStatus != "verified" {
				t.Fatalf("source backup list = %+v err=%v", res, err)
			}
			return res.Backups[0]
		} else if st != nil && (st.State == "failed" || st.State == "canceled") {
			t.Fatalf("backup creation %s: %s", st.State, st.Error)
		}
	}
	t.Fatal("timed out waiting for source backup")
	return backup.BackupRecord{}
}

func startTransferManager(t *testing.T, cfg backuptransfer.Config) (*backuptransfer.Manager, func()) {
	t.Helper()
	mgr, err := backuptransfer.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			if err := mgr.Shutdown(shutCtx); err != nil {
				t.Errorf("shutdown transfers: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return mgr, stop
}

func waitForTransferState(t *testing.T, mgr *backuptransfer.Manager, id, want string) backuptransfer.TransferJob {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
		for _, job := range mgr.ListTransfers() {
			if job.ID != id {
				continue
			}
			if job.State == want {
				return job
			}
			if job.State == backuptransfer.TransferFailed || job.State == backuptransfer.TransferCanceled {
				t.Fatalf("transfer ended as %s while waiting for %s: %s", job.State, want, job.Error)
			}
		}
	}
	t.Fatalf("timed out waiting for transfer state %s", want)
	return backuptransfer.TransferJob{}
}

func TestPeerBackupTransferSupportsPlainHTTP(t *testing.T) {
	t.Parallel()
	source := newTransferTestBackupEnv(t)
	target := newTransferTestBackupEnv(t)
	sourceRecord := createTransferTestBackup(t, source.backups)

	targetTransfers, err := backuptransfer.New(backuptransfer.Config{Backups: target.backups, RootDir: filepath.Join(target.root, "peer-transfer")})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	(&AdminServer{Auth: &auth.Authenticator{Catalog: target.catalog}, Backups: target.backups, BackupTransfers: targetTransfers}).Register(router)
	targetSrv := httptest.NewServer(router)
	defer targetSrv.Close()

	token, err := targetTransfers.GenerateReceiveToken(10 * time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	sourceTransfers, _ := startTransferManager(t, backuptransfer.Config{Backups: source.backups, RootDir: filepath.Join(source.root, "peer-transfer")})
	created, err := sourceTransfers.CreateTransfer(context.Background(), backuptransfer.CreateTransferInput{
		BackupID: sourceRecord.ID, TargetURL: targetSrv.URL, ReceiveToken: token.Token,
	})
	if err != nil || !strings.HasPrefix(created.TargetURL, "http://") {
		t.Fatalf("create plain HTTP transfer = %+v err=%v", created, err)
	}
	completed := waitForTransferState(t, sourceTransfers, created.ID, backuptransfer.TransferCompleted)
	rec, err := target.backups.BackupRecord(completed.TargetBackupID)
	if err != nil || !rec.Imported || rec.VerificationStatus != "verified" || !strings.EqualFold(rec.SHA256, sourceRecord.SHA256) {
		t.Fatalf("target backup = %+v err=%v", rec, err)
	}
	if receives := targetTransfers.ListReceiveTransfers(context.Background()); len(receives) != 1 || receives[0].State != backuptransfer.ImportCompleted || receives[0].ProcessedBytes != sourceRecord.Size {
		t.Fatalf("target telemetry = %+v", receives)
	}
}

func TestCancelPeerBackupTransfer(t *testing.T) {
	t.Parallel()
	for _, side := range []string{"sender", "receiver"} {
		t.Run(side, func(t *testing.T) {
			source := newTransferTestBackupEnv(t)
			target := newTransferTestBackupEnv(t)
			sourceRecord := createTransferTestBackup(t, source.backups)

			targetTransfers, err := backuptransfer.New(backuptransfer.Config{Backups: target.backups, RootDir: filepath.Join(target.root, "peer-transfer")})
			if err != nil {
				t.Fatal(err)
			}
			targetAPI := &AdminServer{Auth: &auth.Authenticator{Catalog: target.catalog}, Backups: target.backups, BackupTransfers: targetTransfers}
			router := chi.NewRouter()
			targetAPI.Register(router)
			started := make(chan struct{})
			targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/ranges/") {
					r.Body = &cancelBlockingBody{ReadCloser: r.Body, started: started, released: make(chan struct{})}
				}
				router.ServeHTTP(w, r)
			}))
			defer targetSrv.Close()

			token, err := targetTransfers.GenerateReceiveToken(10 * time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			sourceStateRoot := filepath.Join(source.root, "peer-transfer")
			sourceTransfers, _ := startTransferManager(t, backuptransfer.Config{Backups: source.backups, RootDir: sourceStateRoot})
			created, err := sourceTransfers.CreateTransfer(context.Background(), backuptransfer.CreateTransferInput{
				BackupID: sourceRecord.ID, TargetURL: targetSrv.URL, ReceiveToken: token.Token,
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("target range writer did not start")
			}

			if side == "sender" {
				if _, err := sourceTransfers.CancelTransfer(created.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				rr := doHandler(targetAPI.handleCancelBackupReceiveTransfer, requestWithRouteParam(http.MethodDelete, "/admin/api/backup-receives/"+created.ID, "id", created.ID, nil))
				if rr.Code != http.StatusNoContent {
					t.Fatalf("admin receive cancel = %d %s", rr.Code, rr.Body.String())
				}
			}

			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
				receives := targetTransfers.ListReceiveTransfers(context.Background())
				if len(receives) != 1 || receives[0].State != backuptransfer.ImportCanceled {
					continue
				}
				var srcJob *backuptransfer.TransferJob
				for _, j := range sourceTransfers.ListTransfers() {
					if j.ID == created.ID && j.State == backuptransfer.TransferCanceled {
						srcJob = &j
					}
				}
				if srcJob == nil {
					continue
				}
				stateBody, err := os.ReadFile(filepath.Join(sourceStateRoot, "outgoing", created.ID+".json"))
				if err != nil || strings.Contains(string(stateBody), token.Token) {
					continue
				}
				if side == "receiver" && (srcJob.Error != backuptransfer.ErrImportCanceled.Error() || srcJob.Cancellable || srcJob.Retryable || receives[0].Cancellable) {
					t.Fatalf("receiver-canceled convergence mismatch: src=%+v dst=%+v", srcJob, receives[0])
				}
				return
			}
			t.Fatalf("cancellation did not converge: src=%+v dst=%+v", sourceTransfers.ListTransfers(), targetTransfers.ListReceiveTransfers(context.Background()))
		})
	}
}

func TestPeerBackupTransferImportsDirectlyAndRecoversIdempotentReceipt(t *testing.T) {
	t.Parallel()
	source := newTransferTestBackupEnv(t)
	target := newTransferTestBackupEnv(t)
	sourceRecord := createTransferTestBackup(t, source.backups)

	targetStateRoot := filepath.Join(target.root, "peer-transfer")
	targetTransfers, err := backuptransfer.New(backuptransfer.Config{Backups: target.backups, RootDir: targetStateRoot})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	(&AdminServer{Auth: &auth.Authenticator{Catalog: target.catalog}, Backups: target.backups, BackupTransfers: targetTransfers}).Register(router)
	targetSrv := httptest.NewTLSServer(router)
	defer targetSrv.Close()

	// Unauthenticated peer request gets 401 with Bearer challenge.
	unauthResp, err := targetSrv.Client().Get(targetSrv.URL + backuptransfer.PeerBackupPath + "/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized || unauthResp.Header.Get("WWW-Authenticate") != `Bearer realm="backup-transfer"` {
		t.Fatalf("unauth peer = %d hdr=%q", unauthResp.StatusCode, unauthResp.Header.Get("WWW-Authenticate"))
	}

	token, err := targetTransfers.GenerateReceiveToken(10 * time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	sourceStateRoot := filepath.Join(source.root, "peer-transfer")
	flaky := &failFirstChunkResponseTransport{base: targetSrv.Client().Transport}
	srcClient := *targetSrv.Client()
	srcClient.Transport = flaky
	srcCfg := backuptransfer.Config{Backups: source.backups, RootDir: sourceStateRoot, HTTPClient: &srcClient}

	initialSrc, stopInitial := startTransferManager(t, srcCfg)
	created, err := initialSrc.CreateTransfer(context.Background(), backuptransfer.CreateTransferInput{
		BackupID: sourceRecord.ID, TargetURL: targetSrv.URL, ReceiveToken: token.Token,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForTransferState(t, initialSrc, created.ID, backuptransfer.TransferRetrying)
	if _, err := initialSrc.CreateTransfer(context.Background(), backuptransfer.CreateTransferInput{
		BackupID: sourceRecord.ID, TargetURL: targetSrv.URL, ReceiveToken: token.Token,
	}); !errors.Is(err, backuptransfer.ErrTransferBusy) {
		t.Fatalf("concurrent transfer err = %v, want ErrTransferBusy", err)
	}
	stopInitial()

	// Reload source worker: resumes without retransmitting the already-committed range.
	resumedSrc, _ := startTransferManager(t, srcCfg)
	completed := waitForTransferState(t, resumedSrc, created.ID, backuptransfer.TransferCompleted)
	if completed.ProcessedBytes != sourceRecord.Size || completed.TargetBackupID == "" || completed.Attempts != 1 || flaky.rangeRequests.Load() != 1 {
		t.Fatalf("resumed transfer = %+v rangeRequests=%d", completed, flaky.rangeRequests.Load())
	}
	targetRec, err := target.backups.BackupRecord(completed.TargetBackupID)
	if err != nil || !targetRec.Imported || targetRec.VerificationStatus != "verified" || !strings.EqualFold(targetRec.SHA256, sourceRecord.SHA256) {
		t.Fatalf("target record = %+v err=%v", targetRec, err)
	}
	if list, _ := target.backups.List(context.Background()); list.PendingRestore {
		t.Fatal("peer import unexpectedly scheduled automatic restore")
	}

	// Token is scrubbed from disk state and never exposed in serialized transfer status.
	for _, p := range []string{filepath.Join(targetStateRoot, "receiver.json"), filepath.Join(sourceStateRoot, "outgoing", created.ID+".json")} {
		if body, err := os.ReadFile(p); err != nil || strings.Contains(string(body), token.Token) {
			t.Fatalf("raw token leaked in %s (err=%v)", p, err)
		}
	}
	if pub, _ := json.Marshal(completed); strings.Contains(string(pub), token.Token) {
		t.Fatal("public transfer status leaked token")
	}

	// Restarted receiver recovers idempotent receipt without creating a duplicate archive, and rejects reuse of bound token.
	restartedTarget, err := backuptransfer.New(backuptransfer.Config{Backups: target.backups, RootDir: targetStateRoot})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := restartedTarget.FinalizeImport(context.Background(), token.Token, created.ID)
	if err != nil || receipt.State != backuptransfer.ImportCompleted || receipt.Record == nil || receipt.Record.ID != completed.TargetBackupID {
		t.Fatalf("recovered receipt = %+v err=%v", receipt, err)
	}
	if list, _ := target.backups.List(context.Background()); len(list.Backups) != 1 {
		t.Fatalf("target backups after repeat finalize = %d, want 1", len(list.Backups))
	}
	if _, err := restartedTarget.BeginImport(context.Background(), token.Token, backuptransfer.ImportRequest{
		TransferID: strings.Repeat("1", 32), SourceServerID: strings.Repeat("2", 32),
		BackupID: sourceRecord.ID, FileName: sourceRecord.Name, Size: sourceRecord.Size,
		SHA256: sourceRecord.SHA256, FormatVersion: backup.FormatVersion,
	}); !errors.Is(err, backuptransfer.ErrTokenBound) {
		t.Fatalf("reused bound token err = %v, want ErrTokenBound", err)
	}
}
