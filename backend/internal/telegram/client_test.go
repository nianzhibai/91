package telegram

import (
	"bytes"
	"context"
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

	"github.com/gotd/td/bin"
	mt "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/filelock"
)

func TestMTProtoDownloadsWithConfiguredParallelism(t *testing.T) {
	tr, err := newMTProtoClient(config.Telegram{DownloadThreads: 2}, "123:token")
	must(t, err)
	const expected = 2
	data := make([]byte, 512*1024*expected*2+17)
	for i := range data {
		data[i] = byte(i % 251)
	}
	part, err := os.CreateTemp(t.TempDir(), "video-*")
	must(t, err)
	defer part.Close()
	var progress []int64
	writer := &downloadWriter{file: part, limit: int64(len(data)), progress: func(_ string, done, _ int64) error { progress = append(progress, done); return nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}, expected), make(chan struct{})
	var calls, active, maximum atomic.Int32
	api := tg.NewClient(mt.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		req := in.(*tg.UploadGetFileRequest)
		loc := req.Location.(*tg.InputDocumentFileLocation)
		if loc.ID != 9 || loc.AccessHash != 17 || string(loc.FileReference) != "ref" {
			return errors.New("wrong document")
		}
		cur := active.Add(1)
		defer active.Add(-1)
		for prev := maximum.Load(); cur > prev && !maximum.CompareAndSwap(prev, cur); prev = maximum.Load() {
		}
		if calls.Add(1) <= expected {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var chunk []byte
		if req.Offset < int64(len(data)) {
			chunk = data[req.Offset:min(req.Offset+int64(req.Limit), int64(len(data)))]
		}
		out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileMp4{}, Bytes: chunk}
		return nil
	}))
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- tr.(*mtprotoClient).downloadDocument(ctx, api, documentReference{ID: 9, AccessHash: 17, FileReference: []byte("ref")}, writer)
	}()
	for range expected {
		<-started
	}
	close(release)
	must(t, <-doneCh)
	if actual, err := os.ReadFile(part.Name()); err != nil || !bytes.Equal(actual, data) || maximum.Load() != expected {
		t.Fatalf("parallel download = len:%d max:%d err:%v", len(actual), maximum.Load(), err)
	}
	for i, done := range progress {
		if done <= 0 || done > int64(len(data)) || (i > 0 && done < progress[i-1]) {
			t.Fatalf("non-monotonic progress: %v", progress)
		}
	}
}

func TestMTProtoNormalizesPrivateVideosAndIgnoresOutgoingAndGroups(t *testing.T) {
	ctx := context.Background()
	state, err := openRuntimeState(filepath.Join(t.TempDir(), "state.json"), func() {})
	must(t, err)
	c := &mtprotoClient{token: "123:token", state: state}
	doc := &tg.Document{ID: 9, AccessHash: 17, FileReference: []byte("ref"), DCID: 4, Size: 100, MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}, &tg.DocumentAttributeFilename{FileName: "clip.mp4"}}}
	link := "https://t.me/chayinb/26307?single"
	batch, err := c.normalize(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: 42, AccessHash: 99}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 7, PeerID: &tg.PeerUser{UserID: 42}, Message: "标题", Date: 100, GroupedID: 12, Media: &tg.MessageMediaDocument{Document: doc}}},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 8, Out: true, PeerID: &tg.PeerUser{UserID: 42}}},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 9, PeerID: &tg.PeerChat{ChatID: 42}}},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 42}, Message: "/id", Media: &tg.MessageMediaEmpty{}}},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 11, PeerID: &tg.PeerUser{UserID: 42}, Message: link, Media: &tg.MessageMediaWebPage{}}},
		},
	})
	if err != nil || len(batch) != 3 || batch[0].ID != -7 || batch[0].Message.Video.Name != "clip.mp4" ||
		batch[1].Message.Text != "/id" || batch[2].Message.Text != link {
		t.Fatalf("normalized batch = %+v err=%v", batch, err)
	}
	if ref, err := decodeDocument(batch[0].Message.Video.FileID); err != nil || ref.ID != 9 || ref.DCID != 4 || string(ref.FileReference) != "ref" {
		t.Fatalf("decoded doc = %+v err=%v", ref, err)
	}
	if hash, ok, _ := state.GetUserAccessHash(ctx, 123, 42); !ok || hash != 99 {
		t.Fatal("sender access hash not persisted")
	}
}

func TestTelegramErrorsRedactDetailsAndKeepFloodWait(t *testing.T) {
	err := telegramError(&tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 45, Message: "PRIVATE_TOKEN"})
	var api *APIError
	if !errors.As(err, &api) || api.RetryAfter != 45*time.Second || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("flood-wait error = %v", err)
	}
	if got := telegramError(errors.New("PRIVATE_TOKEN")); strings.Contains(got.Error(), "PRIVATE") {
		t.Fatal("transport details leaked")
	}
}

func TestSecondReceiverCannotOpenSameBotSession(t *testing.T) {
	s, _ := testService(t)
	dir := filepath.Join(s.cfg.LocalFilesRoot, "sessions", "123")
	must(t, os.MkdirAll(dir, 0o700))
	lock, err := os.OpenFile(filepath.Join(dir, "receiver.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)
	defer lock.Close()
	must(t, filelock.TryLock(lock))
	defer filelock.Unlock(lock)
	c, err := newMTProtoClient(s.cfg, s.token)
	must(t, err)
	if err := c.Run(context.Background(), func(user) error { t.Fatal("connected despite lock"); return nil }, func(context.Context, []update) error { return nil }, func(bool) {}); err == nil {
		t.Fatal("second receiver opened locked session")
	}
}

func TestMTProtoRefreshesFileReferencesAndRejectsEditedDocuments(t *testing.T) {
	ctx := context.Background()
	for _, id := range []int64{9, 10} {
		c := &mtprotoClient{api: tg.NewClient(mt.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			if req := in.(*tg.MessagesGetMessagesRequest); len(req.ID) != 1 || req.ID[0].(*tg.InputMessageID).ID != 7 {
				t.Fatal("wrong message ID")
			}
			out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{
				&tg.Message{ID: 7, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: id, AccessHash: 88, FileReference: []byte("fresh"), DCID: 4}}},
			}}
			return nil
		}))}
		ref, err := c.refreshDocument(ctx, documentReference{ID: 9, DCID: 2, MessageID: 7, FileReference: []byte("expired")})
		if id != 9 && err == nil {
			t.Fatal("accepted edited document ID")
		}
		if id == 9 && (err != nil || ref.AccessHash != 88 || ref.DCID != 4 || string(ref.FileReference) != "fresh") {
			t.Fatalf("refresh = %+v err=%v", ref, err)
		}
	}
}

func TestTelegramProxyRoutesPrimaryMediaAndCDNConnections(t *testing.T) {
	targets := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		if _, err := io.ReadFull(rw, make([]byte, 4)); err == nil {
			targets <- r.Host
		}
	}))
	defer server.Close()
	client, err := newMTProtoClient(config.Telegram{ConnectionProxy: server.URL}, "123:token")
	must(t, err)
	resolver := client.(*mtprotoClient).resolver
	list := dcs.List{Options: []tg.DCOption{{ID: 1, IPAddress: "192.0.2.1", Port: 443}, {ID: 1, IPAddress: "192.0.2.2", Port: 443, MediaOnly: true}, {ID: 1, IPAddress: "192.0.2.3", Port: 443, CDN: true}}}
	for i, want := range []string{"192.0.2.1:443", "192.0.2.2:443", "192.0.2.3:443"} {
		connect := resolver.Primary
		if i == 1 {
			connect = resolver.MediaOnly
		} else if i == 2 {
			connect = resolver.CDN
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := connect(ctx, 1, list)
		cancel()
		must(t, err)
		_ = conn.Close()
		if got := <-targets; got != want {
			t.Fatalf("proxied host = %s, want %s", got, want)
		}
	}
}

type testDownloadPool struct{ closed atomic.Int32 }

func (*testDownloadPool) Invoke(context.Context, bin.Encoder, bin.Decoder) error { return nil }
func (p *testDownloadPool) Close() error                                         { p.closed.Add(1); return nil }

func TestDownloadPoolsLifecycleAndRouting(t *testing.T) {
	ctx := context.Background()
	var pools downloadPools
	var opens atomic.Int32
	first, second := &testDownloadPool{}, &testDownloadPool{}
	open := func(_ context.Context, dc int, threads int64) (mt.CloseInvoker, error) {
		opens.Add(1)
		if dc == 5 {
			return first, nil
		}
		return second, nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if pool, err := pools.get(ctx, 5, 6, open); err != nil || pool != first {
				t.Errorf("pool reuse failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if opens.Load() != 1 || first.closed.Load() != 0 {
		t.Fatal("concurrent downloads rebuilt shared pool")
	}
	if pool, err := pools.get(ctx, 2, 6, open); err != nil || pool != second || opens.Load() != 2 {
		t.Fatalf("DC 2 pool = %v err=%v", pool, err)
	}
	pools.close()
	pools.close()
	if first.closed.Load() != 1 || second.closed.Load() != 1 {
		t.Fatal("close did not close each pool once")
	}
	if _, err := pools.get(ctx, 5, 6, open); err == nil {
		t.Fatal("closed pool opened another connection")
	}

	var retryPools downloadPools
	defer retryPools.close()
	failed := errors.New("connect failed")
	if _, err := retryPools.get(ctx, 5, 6, func(context.Context, int, int64) (mt.CloseInvoker, error) { return nil, failed }); !errors.Is(err, failed) {
		t.Fatalf("failed error = %v", err)
	}
	cCtx, cancel := context.WithCancel(ctx)
	leaked := &testDownloadPool{}
	if _, err := retryPools.get(cCtx, 5, 6, func(context.Context, int, int64) (mt.CloseInvoker, error) { cancel(); return leaked, nil }); !errors.Is(err, context.Canceled) || leaked.closed.Load() != 1 || len(retryPools.pools) != 0 {
		t.Fatalf("canceled pool leaked")
	}
	want := &testDownloadPool{}
	if pool, err := retryPools.get(ctx, 5, 6, func(context.Context, int, int64) (mt.CloseInvoker, error) { return want, nil }); err != nil || pool != want {
		t.Fatalf("retry after failure = %v err=%v", pool, err)
	}
	cfg := tg.Config{ThisDC: 2, DCOptions: []tg.DCOption{{ID: 2, MediaOnly: true}, {ID: 4, MediaOnly: true}, {ID: 5}}}
	for dc, route := range map[int]downloadRoute{2: routeHome, 4: routeMedia, 5: routeData} {
		if downloadRouteFor(cfg, dc) != route {
			t.Errorf("DC %d route mismatch", dc)
		}
	}
}

type shortWriterAt struct{}

func (shortWriterAt) WriteAt(data []byte, _ int64) (int, error) { return len(data) - 1, nil }

func TestDownloadWriterConcurrencyBoundsAndErrors(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "video-*")
	must(t, err)
	defer file.Close()
	const threads, chunkSize = 6, 1024
	var reported int64
	w := &downloadWriter{file: file, limit: threads * chunkSize, progress: func(_ string, done, total int64) error {
		if done < reported || done > total {
			t.Errorf("invalid progress %d/%d after %d", done, total, reported)
		}
		reported = done
		return nil
	}}
	var wg sync.WaitGroup
	for i := threads - 1; i >= 0; i-- {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, err := w.WriteAt(bytes.Repeat([]byte{byte(i)}, chunkSize), int64(i*chunkSize)); err != nil || n != chunkSize {
				t.Errorf("chunk %d: n=%d err=%v", i, n, err)
			}
		}()
	}
	wg.Wait()
	actual, err := os.ReadFile(file.Name())
	if err != nil || len(actual) != threads*chunkSize || w.done != threads*chunkSize || reported == 0 {
		t.Fatalf("concurrent write = len:%d done:%d err=%v", len(actual), w.done, err)
	}
	for i := range threads {
		if !bytes.Equal(actual[i*chunkSize:(i+1)*chunkSize], bytes.Repeat([]byte{byte(i)}, chunkSize)) {
			t.Fatalf("chunk %d corrupted", i)
		}
	}

	bounded, err := os.CreateTemp(t.TempDir(), "bounds-*")
	must(t, err)
	defer bounded.Close()
	bw := &downloadWriter{file: bounded, limit: 5, progress: func(string, int64, int64) error { t.Error("invalid chunk reported progress"); return nil }}
	for _, offset := range []int64{-1, 4, 6, 1<<63 - 1} {
		if n, err := bw.WriteAt([]byte("vi"), offset); err == nil || n != 0 {
			t.Fatalf("accepted offset %d: n=%d err=%v", offset, n, err)
		}
	}
	if info, err := bounded.Stat(); err != nil || info.Size() != 0 || bw.done != 0 {
		t.Fatalf("invalid chunks modified file: %v", err)
	}
	if n, err := (&downloadWriter{file: shortWriterAt{}, limit: 5}).WriteAt([]byte("video"), 0); !errors.Is(err, io.ErrShortWrite) || n != 4 {
		t.Fatalf("short write = %d %v", n, err)
	}
	progressErr := errors.New("progress failed")
	if n, err := (&downloadWriter{file: bounded, limit: 5, progress: func(string, int64, int64) error { return progressErr }}).WriteAt([]byte("video"), 0); !errors.Is(err, progressErr) || n != 5 {
		t.Fatalf("progress err = %d %v", n, err)
	}
}
