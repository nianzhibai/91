package backuptransfer

import (
	"context"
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
)

func TestNormalizeTargetURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"  http://192.0.2.10:9192/  ", "http://192.0.2.10:9192"},
		{"http://[2001:db8::10]:9192", "http://[2001:db8::10]:9192"},
		{"https://backup.example.com/", "https://backup.example.com"},
	} {
		if got, err := normalizeTargetURL(tc.raw); err != nil || got != tc.want {
			t.Fatalf("normalizeTargetURL(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, unsafe := range []string{
		"192.0.2.10:9192",
		"ftp://192.0.2.10:9192",
		"http://user:password@192.0.2.10:9192",
		"http://192.0.2.10:9192/admin",
		"http://192.0.2.10:9192?token=value",
		"http://192.0.2.10:9192#fragment",
	} {
		if got, err := normalizeTargetURL(unsafe); err == nil {
			t.Fatalf("normalizeTargetURL(%q) = %q, want error", unsafe, got)
		}
	}
}

func TestUploadRangesUsesParallelStreamingRequestsWithoutRangeDigests(t *testing.T) {
	const (
		rangeSize   = int64(1 << 20)
		totalRanges = 3
	)
	var active, maximum, started, requests atomic.Int32
	var invalidHeader atomic.Bool
	allStarted := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/ranges/") {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for {
			seen := maximum.Load()
			if current <= seen || maximum.CompareAndSwap(seen, current) {
				break
			}
		}
		if r.Header.Get("Content-Digest") != "" || r.Header.Get("X-Chunk-SHA256") != "" || r.Header.Get("Content-Range") == "" {
			invalidHeader.Store(true)
		}
		if started.Add(1) == totalRanges {
			startOnce.Do(func() { close(allStarted) })
		}
		select {
		case <-allStarted:
		case <-time.After(5 * time.Second):
			http.Error(w, "parallel requests did not start", http.StatusGatewayTimeout)
			return
		}
		if written, err := io.Copy(io.Discard, r.Body); err != nil || written != rangeSize {
			http.Error(w, "invalid range body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	file, err := os.CreateTemp(t.TempDir(), "range-source-*.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(rangeSize * totalRanges); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	outgoingDir := filepath.Join(t.TempDir(), "outgoing")
	if err := os.MkdirAll(outgoingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	job := storedTransferJob{TransferJob: TransferJob{
		ID: id, BackupID: "source-backup", BackupName: "source.zip", TargetURL: server.URL,
		State: TransferUploading, Size: rangeSize * totalRanges, SHA256: strings.Repeat("b", 64),
		CreatedAt: now, UpdatedAt: now, Cancellable: true,
	}, ReceiveToken: "test-token"}
	manager := &Manager{
		client:           server.Client(),
		now:              func() time.Time { return time.Now().UTC() },
		outgoingDir:      outgoingDir,
		jobs:             map[string]*storedTransferJob{id: &job},
		outgoingProgress: make(map[string]*streamProgress),
		incomingProgress: make(map[string]*streamProgress),
	}
	status := ImportStatus{
		TransferID: id, State: ImportUploading, Size: job.Size, SHA256: job.SHA256,
		RangeSize: rangeSize, TotalRanges: totalRanges, Committed: []IndexRange{},
	}
	if err := manager.uploadRanges(context.Background(), id, job, file, status, map[int]bool{}, totalRanges); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != totalRanges || maximum.Load() != totalRanges {
		t.Fatalf("requests = %d, maximum concurrency = %d", requests.Load(), maximum.Load())
	}
	if invalidHeader.Load() {
		t.Fatal("parallel range request included a digest or omitted Content-Range")
	}
	result := manager.jobs[id].TransferJob
	if result.ProcessedBytes != job.Size || result.ProcessedRanges != totalRanges {
		t.Fatalf("final progress = %+v", result)
	}
}

func TestRemoteCancellationRetriesAfterRestartBeforeScrubbingToken(t *testing.T) {
	id := strings.Repeat("c", 32)
	var requests atomic.Int32
	var invalidRequest atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != PeerBackupPath+"/imports/"+id {
			invalidRequest.Store(true)
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			http.Error(w, "target still draining ranges", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	backups, root := newReceiverTestBackupManager(t, time.Now)
	stateRoot := filepath.Join(root, "peer-transfer")
	cfg := Config{Backups: backups, RootDir: stateRoot, HTTPClient: server.Client()}
	manager, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := receiveTokenPrefix + strings.Repeat("d", 32) + "_" + strings.Repeat("e", 64)
	job := &storedTransferJob{
		TransferJob: TransferJob{
			ID: id, BackupID: "source-backup", BackupName: "source-backup.zip", TargetURL: server.URL,
			State: TransferCanceled, Size: 1, SHA256: strings.Repeat("f", 64),
			CreatedAt: now.Add(-time.Minute), UpdatedAt: now, FinishedAt: now,
		},
		ReceiveToken: token, CancelRequested: true,
	}
	manager.mu.Lock()
	manager.jobs[id] = job
	err = manager.saveJobLocked(job)
	manager.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	firstCtx, stopFirst := context.WithCancel(context.Background())
	manager.Start(firstCtx)
	waitUntil(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return requests.Load() == 1 && manager.jobs[id].CancelRequested &&
			manager.jobs[id].ReceiveToken == token && !manager.jobs[id].NextAttemptAt.IsZero()
	}, "initial cancellation attempt")
	stopFirst()
	shutdownManager(t, manager)

	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	restarted.mu.Lock()
	reloaded := *restarted.jobs[id]
	restarted.mu.Unlock()
	if !reloaded.CancelRequested || reloaded.ReceiveToken != token {
		t.Fatalf("reloaded pending cancellation = %+v", reloaded)
	}
	secondCtx, stopSecond := context.WithCancel(context.Background())
	restarted.Start(secondCtx)
	t.Cleanup(func() {
		stopSecond()
		shutdownManager(t, restarted)
	})

	waitUntil(t, func() bool {
		restarted.mu.Lock()
		defer restarted.mu.Unlock()
		return requests.Load() >= 2 && !restarted.jobs[id].CancelRequested && restarted.jobs[id].ReceiveToken == ""
	}, "restarted cancellation completion")
	if invalidRequest.Load() || requests.Load() != 2 {
		t.Fatalf("cancellation requests = %d, invalid = %v", requests.Load(), invalidRequest.Load())
	}
	stateBody, err := os.ReadFile(filepath.Join(stateRoot, "outgoing", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stateBody), token) || strings.Contains(string(stateBody), "cancelRequested") {
		t.Fatal("confirmed cancellation retained its receive credential or pending marker")
	}
}
