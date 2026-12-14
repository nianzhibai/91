package guangyapan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type fakeOSSBucket struct {
	mu             sync.Mutex
	uploadPartFn   func(reader io.Reader, partNumber int, options []oss.Option) (oss.UploadPart, error)
	initSequential bool
	aborts         int
	completes      int
	completeErr    error
	completed      []oss.UploadPart
}

func (b *fakeOSSBucket) PutObject(_ string, r io.Reader, _ ...oss.Option) error {
	_, err := io.Copy(io.Discard, r)
	return err
}
func (b *fakeOSSBucket) InitiateMultipartUpload(key string, options ...oss.Option) (oss.InitiateMultipartUploadResult, error) {
	if params, err := oss.GetRawParams(options); err == nil {
		b.mu.Lock()
		_, b.initSequential = params["sequential"]
		b.mu.Unlock()
	}
	return oss.InitiateMultipartUploadResult{Bucket: "bucket", Key: key, UploadID: "upload-1"}, nil
}
func (b *fakeOSSBucket) UploadPart(_ oss.InitiateMultipartUploadResult, r io.Reader, _ int64, partNumber int, options ...oss.Option) (oss.UploadPart, error) {
	if b.uploadPartFn != nil {
		return b.uploadPartFn(r, partNumber, options)
	}
	_, _ = io.Copy(io.Discard, r)
	return oss.UploadPart{PartNumber: partNumber, ETag: fmt.Sprintf("etag-%d", partNumber)}, nil
}
func (b *fakeOSSBucket) CompleteMultipartUpload(_ oss.InitiateMultipartUploadResult, parts []oss.UploadPart, _ ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
	b.mu.Lock()
	b.completes++
	b.completed = append([]oss.UploadPart(nil), parts...)
	err := b.completeErr
	b.mu.Unlock()
	return oss.CompleteMultipartUploadResult{}, err
}
func (b *fakeOSSBucket) AbortMultipartUpload(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error {
	b.mu.Lock()
	b.aborts++
	b.mu.Unlock()
	return nil
}

func optionCtx(opts []oss.Option) context.Context {
	v, _ := oss.FindOption(opts, "x-context-arg", nil)
	return v.(context.Context)
}

type instantOnlyReader struct{}

func (instantOnlyReader) Read([]byte) (int, error) { return 0, errors.New("body must not be read") }

type zeroReaderAt struct{}

func (zeroReaderAt) ReadAt(p []byte, _ int64) (int, error) { clear(p); return len(p), nil }

func TestUploadInstantAndMultipartEndToEnd(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		code int
		msg  string
	}{{156, "instant"}, {0, "秒传成功"}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/nd.bizuserres.s/v1/get_res_center_token" {
				writeTestJSON(w, map[string]any{"code": tc.code, "msg": tc.msg, "data": map[string]any{"taskId": "t1"}})
			} else {
				writeTestJSON(w, map[string]any{"code": 0, "data": map[string]any{"fileId": "file-instant"}})
			}
		}))
		d := New(Config{AccessToken: "a", APIBaseURL: srv.URL, AccountBaseURL: srv.URL})
		d.newOSSBucket = func(uploadTokenData) (guangYaOSSBucket, error) { return nil, errors.New("unexpected OSS") }
		id, err := d.Upload(ctx, "parent", "clip.mp4", instantOnlyReader{}, 4)
		srv.Close()
		if err != nil || id != "file-instant" {
			t.Fatalf("instant %+v id=%q err=%v", tc, id, err)
		}
	}

	bucket := &fakeOSSBucket{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nd.bizuserres.s/v1/get_res_center_token" {
			writeTestJSON(w, map[string]any{"code": 0, "data": map[string]any{"taskId": "t2", "objectPath": "obj", "bucketName": "b", "endPoint": "https://oss.example.test", "accessKeyID": "k", "secretAccessKey": "s"}})
		} else {
			writeTestJSON(w, map[string]any{"code": 0, "data": map[string]any{"fileId": "file-upload"}})
		}
	}))
	defer srv.Close()
	d := New(Config{AccessToken: "a", APIBaseURL: srv.URL, AccountBaseURL: srv.URL})
	d.newOSSBucket = func(uploadTokenData) (guangYaOSSBucket, error) { return bucket, nil }
	if id, err := d.Upload(ctx, "parent", "clip.mp4", bytes.NewReader([]byte("payload")), 7); err != nil || id != "file-upload" || bucket.completes != 1 || bucket.aborts != 0 {
		t.Fatalf("upload id=%q completes=%d aborts=%d err=%v", id, bucket.completes, bucket.aborts, err)
	}
}

func TestPrepareUploadBodyStagingAndCleanup(t *testing.T) {
	ctx, tempDir := context.Background(), t.TempDir()
	d := New(Config{UploadTempDir: tempDir})
	body, err := d.prepareUploadBody(ctx, struct{ io.Reader }{bytes.NewBufferString("payload")}, 7)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 7)
	if _, err := body.readerAt.ReadAt(buf, 0); err != nil || string(buf) != "payload" || filepath.Dir(body.readerAt.(*os.File).Name()) != tempDir {
		t.Fatalf("staged buf=%q err=%v", buf, err)
	}
	body.cleanup()
	if _, err := d.prepareUploadBody(ctx, struct{ io.Reader }{bytes.NewBufferString("short")}, 6); err == nil {
		t.Fatal("accepted short body")
	}
	if entries, err := os.ReadDir(tempDir); err != nil || len(entries) != 0 {
		t.Fatalf("leaked temp files: %v %v", entries, err)
	}
}

func TestPlanGuangYaMultipartLimits(t *testing.T) {
	for _, size := range []int64{1, guangYaMultipartTargetPartSize + 1, guangYaMaxMultipartObjectSize} {
		chunks, err := planGuangYaMultipart(size)
		var off int64
		for i, c := range chunks {
			if c.number != i+1 || c.offset != off || c.size <= 0 || c.size > int64(oss.MaxPartSize) {
				t.Fatalf("bad chunk %+v", c)
			}
			off += c.size
		}
		if err != nil || len(chunks) > guangYaMultipartMaxParts || off != size {
			t.Fatalf("size=%d len=%d off=%d err=%v", size, len(chunks), off, err)
		}
	}
	if _, err := planGuangYaMultipart(guangYaMaxMultipartObjectSize + 1); err == nil {
		t.Fatal("accepted oversized object")
	}
}

func TestUploadMultipartConcurrencyAndPartOrder(t *testing.T) {
	const partCount = guangYaMultipartConcurrency + 1
	size := int64(partCount) * guangYaMultipartTargetPartSize
	started, release := make(chan int, partCount), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()

	var active, maxActive atomic.Int32
	bucket := &fakeOSSBucket{uploadPartFn: func(r io.Reader, num int, _ []oss.Option) (oss.UploadPart, error) {
		cur := active.Add(1)
		for old := maxActive.Load(); cur > old && !maxActive.CompareAndSwap(old, cur); old = maxActive.Load() {
		}
		started <- num
		<-release
		_, err := io.Copy(io.Discard, r)
		active.Add(-1)
		return oss.UploadPart{PartNumber: num, ETag: fmt.Sprintf("etag-%d", num)}, err
	}}
	res := make(chan error, 1)
	go func() {
		res <- uploadGuangYaMultipart(context.Background(), bucket, "obj", guangYaPreparedUploadBody{readerAt: zeroReaderAt{}}, size)
	}()
	for range guangYaMultipartConcurrency {
		<-started
	}
	select {
	case n := <-started:
		t.Fatalf("part %d exceeded concurrency", n)
	case <-time.After(30 * time.Millisecond):
	}
	releaseOnce()
	if err := <-res; err != nil || maxActive.Load() != guangYaMultipartConcurrency || bucket.initSequential || bucket.completes != 1 || len(bucket.completed) != partCount {
		t.Fatalf("err=%v maxActive=%d seq=%v parts=%d", err, maxActive.Load(), bucket.initSequential, len(bucket.completed))
	}
	for i, p := range bucket.completed {
		if p.PartNumber != i+1 {
			t.Fatalf("completed[%d] = %+v", i, p)
		}
	}
}

func TestUploadPartNoProgressTimeoutAndParentCancel(t *testing.T) {
	data := []byte("payload")
	body := guangYaPreparedUploadBody{readerAt: bytes.NewReader(data)}
	up := oss.InitiateMultipartUploadResult{Bucket: "b", Key: "o", UploadID: "u1"}
	chunk := guangYaMultipartChunk{number: 1, size: int64(len(data))}

	calls, replayed := 0, []byte(nil)
	b1 := &fakeOSSBucket{uploadPartFn: func(r io.Reader, n int, opts []oss.Option) (oss.UploadPart, error) {
		calls++
		if calls == 1 {
			c := optionCtx(opts)
			<-c.Done()
			return oss.UploadPart{}, c.Err()
		}
		replayed, _ = io.ReadAll(r)
		return oss.UploadPart{PartNumber: n, ETag: "etag-retry"}, nil
	}}
	if p, err := uploadGuangYaPartWithNoProgressTimeout(context.Background(), b1, up, body, chunk, 1, 30*time.Millisecond); err != nil || calls != 2 || p.ETag != "etag-retry" || !bytes.Equal(replayed, data) {
		t.Fatalf("stall retry p=%+v calls=%d err=%v", p, calls, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started, calls := make(chan struct{}), 0
	b2 := &fakeOSSBucket{uploadPartFn: func(_ io.Reader, _ int, opts []oss.Option) (oss.UploadPart, error) {
		calls++
		close(started)
		c := optionCtx(opts)
		<-c.Done()
		return oss.UploadPart{}, c.Err()
	}}
	errCh := make(chan error, 1)
	go func() {
		_, err := uploadGuangYaPartWithNoProgressTimeout(ctx, b2, up, body, chunk, 1, time.Second)
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancel err=%v calls=%d", err, calls)
	}
}

func TestUploadMultipartRetriesAndAborts(t *testing.T) {
	data := bytes.Repeat([]byte("a"), int(guangYaMultipartTargetPartSize+17))
	var mu sync.Mutex
	calls := map[int]int{}
	bRetry := &fakeOSSBucket{uploadPartFn: func(r io.Reader, part int, _ []oss.Option) (oss.UploadPart, error) {
		mu.Lock()
		calls[part]++
		n := calls[part]
		mu.Unlock()
		if part == 1 && n == 1 {
			return oss.UploadPart{}, oss.ServiceError{StatusCode: 500, Code: "InternalError"}
		}
		_, _ = io.Copy(io.Discard, r)
		return oss.UploadPart{PartNumber: part, ETag: fmt.Sprintf("e-%d", part)}, nil
	}}
	if err := uploadGuangYaMultipart(context.Background(), bRetry, "obj", guangYaPreparedUploadBody{readerAt: bytes.NewReader(data)}, int64(len(data))); err != nil || calls[1] != 2 || calls[2] != 1 || bRetry.aborts != 0 {
		t.Fatalf("retry err=%v calls=%v aborts=%d", err, calls, bRetry.aborts)
	}

	small := guangYaPreparedUploadBody{readerAt: bytes.NewReader([]byte("payload"))}
	bPerm := &fakeOSSBucket{uploadPartFn: func(io.Reader, int, []oss.Option) (oss.UploadPart, error) {
		return oss.UploadPart{}, errors.New("denied")
	}}
	if err := uploadGuangYaMultipart(context.Background(), bPerm, "obj", small, 7); err == nil || bPerm.aborts != 1 || bPerm.completes != 0 {
		t.Fatalf("perm err=%v aborts=%d", err, bPerm.aborts)
	}
	bComp := &fakeOSSBucket{completeErr: errors.New("complete lost")}
	if err := uploadGuangYaMultipart(context.Background(), bComp, "obj", small, 7); err == nil || bComp.completes != 1 || bComp.aborts != 1 {
		t.Fatalf("complete err=%v completes=%d aborts=%d", err, bComp.completes, bComp.aborts)
	}
}
