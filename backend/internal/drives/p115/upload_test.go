package p115

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/SheltonZhu/115driver/pkg/driver"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type fakeP115OSSBucket struct {
	putFn      func(string, io.Reader, ...oss.Option) error
	partFn     func(oss.InitiateMultipartUploadResult, io.Reader, int64, int, ...oss.Option) (oss.UploadPart, error)
	completeFn func(oss.InitiateMultipartUploadResult, []oss.UploadPart, ...oss.Option) (oss.CompleteMultipartUploadResult, error)
	abortFn    func(oss.InitiateMultipartUploadResult, ...oss.Option) error
}

func (b *fakeP115OSSBucket) PutObject(k string, r io.Reader, o ...oss.Option) error {
	return b.putFn(k, r, o...)
}
func (b *fakeP115OSSBucket) InitiateMultipartUpload(k string, _ ...oss.Option) (oss.InitiateMultipartUploadResult, error) {
	return oss.InitiateMultipartUploadResult{Bucket: "bucket", Key: k, UploadID: "upload-id"}, nil
}
func (b *fakeP115OSSBucket) UploadPart(imur oss.InitiateMultipartUploadResult, r io.Reader, sz int64, n int, o ...oss.Option) (oss.UploadPart, error) {
	return b.partFn(imur, r, sz, n, o...)
}
func (b *fakeP115OSSBucket) CompleteMultipartUpload(imur oss.InitiateMultipartUploadResult, p []oss.UploadPart, o ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
	return b.completeFn(imur, p, o...)
}
func (b *fakeP115OSSBucket) AbortMultipartUpload(imur oss.InitiateMultipartUploadResult, o ...oss.Option) error {
	if b.abortFn != nil {
		return b.abortFn(imur, o...)
	}
	return nil
}

func preparedBytes(data []byte) p115PreparedUploadBody {
	r := bytes.NewReader(data)
	return p115PreparedUploadBody{reader: r, readerAt: r}
}

func testOSSParams() *sdk.UploadOSSParams {
	p := &sdk.UploadOSSParams{Bucket: "bucket", Object: "object-key"}
	p.Callback.Callback, p.Callback.CallbackVar = `{"callbackUrl":"https://example.invalid/callback"}`, `{"x:cid":"0"}`
	return p
}

func setCallbackResult(opts []oss.Option, body []byte) error {
	v, err := oss.FindOption(opts, "x-response-body", nil)
	if err == nil {
		t := v.(*[]byte)
		*t = append((*t)[:0], body...)
	}
	return err
}

func uploadOptionCtx(opts []oss.Option) context.Context {
	v, _ := oss.FindOption(opts, "x-context-arg", nil)
	return v.(context.Context)
}

func staticOSSProvider(bucket p115OSSBucket) p115OSSAccessProvider {
	return func(context.Context) (p115OSSAccess, error) {
		return p115OSSAccess{bucket: bucket, token: sdk.UploadOSSTokenResp{AccessKeyID: "ak", AccessKeySecret: "sk", SecurityToken: "security-token"}}, nil
	}
}

type p115RewritingTransport struct {
	base   http.RoundTripper
	target string
}

func (t *p115RewritingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Hostname(), "aliyuncs.com") {
		r.URL.Scheme, r.URL.Host = "http", t.target
	}
	return t.base.RoundTrip(r)
}

func assertDigest(t *testing.T, got p115UploadDigest, body []byte) {
	t.Helper()
	full, pre := sha1.Sum(body), sha1.Sum(body[:min(len(body), int(p115UploadPreHashSize))])
	if got.SHA1 != strings.ToUpper(hex.EncodeToString(full[:])) || got.PreID != strings.ToUpper(hex.EncodeToString(pre[:])) || got.Size != int64(len(body)) {
		t.Fatalf("digest = %+v", got)
	}
}

func TestPrepareUploadBodyAndValidation(t *testing.T) {
	ctx, body := context.Background(), bytes.Repeat([]byte("115-upload-body-"), 10000)
	d := New(Config{ID: "115", UploadTempDir: filepath.Join(t.TempDir(), "unused")})
	r := bytes.NewReader(body)
	prep, dig, err := d.prepareP115UploadBody(ctx, r, int64(len(body)))
	if err != nil || prep.cleanup != nil || prep.reader != r {
		t.Fatalf("seekable prep=%+v err=%v", prep, err)
	}
	assertDigest(t, dig, body)

	tempDir, small := filepath.Join(t.TempDir(), "upload-tmp"), []byte("hello-115-upload")
	prep2, dig2, err := New(Config{ID: "115", UploadTempDir: tempDir}).prepareP115UploadBody(ctx, struct{ io.Reader }{bytes.NewReader(small)}, int64(len(small)))
	if err != nil || prep2.cleanup == nil {
		t.Fatalf("buffered err=%v", err)
	}
	tmpPath := prep2.reader.(*os.File).Name()
	assertDigest(t, dig2, small)
	prep2.cleanup()
	if _, err := os.Stat(tmpPath); filepath.Dir(tmpPath) != tempDir || !os.IsNotExist(err) {
		t.Fatalf("temp file = %q stat=%v", tmpPath, err)
	}
	r3 := bytes.NewReader(small)
	if _, _, err := d.prepareP115UploadBody(ctx, r3, int64(len(small))+1); err == nil {
		t.Fatal("accepted size mismatch")
	}
	if pos, _ := r3.Seek(0, io.SeekCurrent); pos != 0 {
		t.Fatalf("pos = %d", pos)
	}
}

func TestUploadAppVersionHandling(t *testing.T) {
	const vBody = `{"state":true,"data":{"win":{"version_code":"36.0.1"}}}`
	for _, tc := range []struct {
		ct, body, want string
		status         int
	}{
		{"text/html; charset=UTF-8", vBody, "36.0.1", 200},
		{"text/html", "<html>unavailable</html>", p115UploadFallbackAppVersion, 200},
		{"text/html", vBody, p115UploadFallbackAppVersion, 503},
	} {
		calls := 0
		d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.ct}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
		}))
		for range 2 {
			if got, err := d.p115UploadAppVersionFor(context.Background()); err != nil || got != tc.want {
				t.Fatalf("version = %q, %v; want %q", got, err, tc.want)
			}
		}
		if calls != 1 {
			t.Fatalf("calls=%d", calls)
		}
	}
}

func TestParseUploadCallback(t *testing.T) {
	if id, err := parseP115UploadCallback([]byte(`{"state":true,"data":{"file_id":"f1","sha1":"abcdef"}}`), "ABCDEF"); err != nil || id != "f1" {
		t.Fatalf("valid = %q, %v", id, err)
	}
	if _, err := parseP115UploadCallback([]byte(`{"state":true,"data":{"file_id":"f1","sha1":"AAAA"}}`), "BBBB"); err == nil || !strings.Contains(err.Error(), "SHA1 mismatch") || errors.Is(err, errP115UploadResultUnavailable) {
		t.Fatalf("SHA1 mismatch = %v", err)
	}
	for _, raw := range [][]byte{nil, []byte(`{"state":`), []byte(`{"state":true,"data":{"sha1":"ABC"}}`)} {
		if _, err := parseP115UploadCallback(raw, "ABC"); !errors.Is(err, errP115UploadResultUnavailable) {
			t.Errorf("unavailable(%q) = %v", raw, err)
		}
	}
}

func TestPlanMultipartAndSmallPutObject(t *testing.T) {
	for _, tc := range []struct {
		size, wantFirst int64
		wantParts       int
	}{
		{p115MultipartThreshold + 1, p115MultipartTargetPartSize, 2},
		{274155376, p115MultipartTargetPartSize, 33},
		{p115MaxMultipartObjectSize, int64(oss.MaxPartSize), p115MultipartMaxParts},
	} {
		chunks, err := planP115Multipart(tc.size)
		var total int64
		for i, c := range chunks {
			if c.number != i+1 || c.offset != total {
				t.Fatalf("chunk %+v", c)
			}
			total += c.size
		}
		if err != nil || len(chunks) != tc.wantParts || chunks[0].size != tc.wantFirst || total != tc.size {
			t.Fatalf("size=%d len=%d total=%d err=%v", tc.size, len(chunks), total, err)
		}
	}
	if err := validateP115UploadSize(p115MaxMultipartObjectSize + 1); err == nil {
		t.Fatal("accepted oversized")
	}

	r := bytes.NewReader([]byte("prefix-small-payload"))
	_, _ = r.Seek(7, io.SeekStart)
	cb := []byte(`{"state":true,"data":{"file_id":"f1"}}`)
	var uploaded []byte
	bucket := &fakeP115OSSBucket{putFn: func(_ string, src io.Reader, opts ...oss.Option) error {
		uploaded, _ = io.ReadAll(src)
		return setCallbackResult(opts, cb)
	}}
	if gotCB, err := uploadPreparedP115BodyToOSS(context.Background(), testOSSParams(), p115PreparedUploadBody{reader: r, readerAt: r, start: 7}, 13, staticOSSProvider(bucket)); err != nil || string(uploaded) != "small-payload" || !bytes.Equal(gotCB, cb) {
		t.Fatalf("small PutObject uploaded=%q err=%v", uploaded, err)
	}
}

func TestUploadMultipartRetriesOnlyFailedPart(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, int(p115MultipartThreshold+1))
	attempts, aborts := map[int]int{}, 0
	bucket := &fakeP115OSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, src io.Reader, _ int64, num int, _ ...oss.Option) (oss.UploadPart, error) {
			attempts[num]++
			if num == 1 && attempts[num] == 1 {
				return oss.UploadPart{}, &net.DNSError{Err: "temp", Name: "oss.example"}
			}
			_, _ = io.Copy(io.Discard, src)
			return oss.UploadPart{PartNumber: num, ETag: fmt.Sprintf("etag-%d", num)}, nil
		},
		completeFn: func(_ oss.InitiateMultipartUploadResult, _ []oss.UploadPart, opts ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
			return oss.CompleteMultipartUploadResult{}, setCallbackResult(opts, []byte(`{"state":true,"data":{"file_id":"f2"}}`))
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	if _, err := uploadP115Multipart(context.Background(), testOSSParams(), preparedBytes(payload), int64(len(payload)), staticOSSProvider(bucket)); err != nil || attempts[1] != 2 || attempts[2] != 1 || aborts != 0 {
		t.Fatalf("err=%v att=%v aborts=%d", err, attempts, aborts)
	}
}

func TestUploadPartNoProgressTimeoutAndParentCancel(t *testing.T) {
	data := []byte("progress")
	body := preparedBytes(data)
	up := oss.InitiateMultipartUploadResult{Bucket: "b", Key: "o", UploadID: "u-stall"}
	chunk := p115MultipartChunk{number: 7, size: int64(len(data))}

	calls := 0
	var replayed []byte
	b1 := &fakeP115OSSBucket{partFn: func(imur oss.InitiateMultipartUploadResult, src io.Reader, _ int64, num int, opts ...oss.Option) (oss.UploadPart, error) {
		calls++
		if calls == 1 {
			c := uploadOptionCtx(opts)
			<-c.Done()
			return oss.UploadPart{}, c.Err()
		}
		replayed, _ = io.ReadAll(src)
		return oss.UploadPart{PartNumber: num, ETag: "etag-retry"}, nil
	}}
	p1 := staticOSSProvider(b1)
	acc1, _ := p1(context.Background())
	if part, err := uploadP115PartWithNoProgressTimeout(context.Background(), p1, &acc1, up, body, chunk, 9, 30*time.Millisecond); err != nil || calls != 2 || part.ETag != "etag-retry" || !bytes.Equal(replayed, data) {
		t.Fatalf("stall retry part=%+v calls=%d err=%v", part, calls, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	calls = 0
	b2 := &fakeP115OSSBucket{partFn: func(_ oss.InitiateMultipartUploadResult, _ io.Reader, _ int64, _ int, opts ...oss.Option) (oss.UploadPart, error) {
		calls++
		close(started)
		c := uploadOptionCtx(opts)
		<-c.Done()
		return oss.UploadPart{}, c.Err()
	}}
	p2 := staticOSSProvider(b2)
	acc2, _ := p2(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, err := uploadP115PartWithNoProgressTimeout(ctx, p2, &acc2, up, body, chunk, 1, time.Second)
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancel calls=%d err=%v", calls, err)
	}
}

func TestUploadMultipartFailureAndCancellationAbort(t *testing.T) {
	payload := bytes.Repeat([]byte{0x4f}, int(p115MultipartThreshold+1))
	aborts, completes := 0, 0
	bFail := &fakeP115OSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, _ io.Reader, _ int64, _ int, _ ...oss.Option) (oss.UploadPart, error) {
			return oss.UploadPart{}, errors.New("denied")
		},
		completeFn: func(_ oss.InitiateMultipartUploadResult, _ []oss.UploadPart, _ ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
			completes++
			return oss.CompleteMultipartUploadResult{}, nil
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	if _, err := uploadP115Multipart(context.Background(), testOSSParams(), preparedBytes(payload), int64(len(payload)), staticOSSProvider(bFail)); err == nil || aborts != 1 || completes != 0 {
		t.Fatalf("fail err=%v aborts=%d completes=%d", err, aborts, completes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	aborts = 0
	bCancel := &fakeP115OSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, src io.Reader, _ int64, _ int, _ ...oss.Option) (oss.UploadPart, error) {
			close(started)
			<-release
			_, err := src.Read(make([]byte, 1))
			return oss.UploadPart{}, err
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	res := make(chan error, 1)
	go func() {
		_, err := uploadP115Multipart(ctx, testOSSParams(), preparedBytes(payload), int64(len(payload)), staticOSSProvider(bCancel))
		res <- err
	}()
	<-started
	cancel()
	close(release)
	if err := <-res; !errors.Is(err, context.Canceled) || aborts != 1 {
		t.Fatalf("cancel err=%v aborts=%d", err, aborts)
	}
}

func TestUploadPartNoProgressClosesStalledConnection(t *testing.T) {
	data := []byte("connection retry payload")
	var mu sync.Mutex
	var addrs []string
	firstClosed := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs = append(addrs, r.RemoteAddr)
		first := len(addrs) == 1
		mu.Unlock()
		if first {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				firstClosed <- err
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = conn.Read(make([]byte, 1))
			firstClosed <- err
			return
		}
		if body, _ := io.ReadAll(r.Body); !bytes.Equal(body, data) {
			http.Error(w, "mismatch", 400)
			return
		}
		w.Header().Set("ETag", "etag-fresh")
	}))
	defer srv.Close()

	tok := sdk.UploadOSSTokenResp{AccessKeyID: "ak", AccessKeySecret: "sk", SecurityToken: "st"}
	baseTr := &http.Transport{}
	defer baseTr.CloseIdleConnections()
	client, _ := newP115OSSClient(&tok, oss.HTTPClient(&http.Client{Transport: &p115RewritingTransport{base: baseTr, target: srv.Listener.Addr().String()}}))
	bucket, _ := client.Bucket("bucket")
	prov := staticOSSProvider(bucket)
	acc, _ := prov(context.Background())
	up := oss.InitiateMultipartUploadResult{Bucket: "bucket", Key: "object-key", UploadID: "u-same"}
	part, err := uploadP115PartWithNoProgressTimeout(context.Background(), prov, &acc, up, preparedBytes(data), p115MultipartChunk{number: 4, size: int64(len(data))}, 8, 30*time.Millisecond)
	if err != nil || part.ETag != "etag-fresh" || <-firstClosed == nil || len(addrs) != 2 || addrs[0] == addrs[1] {
		t.Fatalf("part=%+v addrs=%v err=%v", part, addrs, err)
	}
}

func TestUploadMultipartThroughAliyunSDK(t *testing.T) {
	payload := bytes.Repeat([]byte{0x63}, int(p115MultipartThreshold+1))
	cb := []byte(`{"state":true,"data":{"file_id":"file-sdk","sha1":"ABC"}}`)
	var mu sync.Mutex
	lastPart, aborts, completed, partData := 0, 0, false, map[int][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			if !r.URL.Query().Has("sequential") || !r.URL.Query().Has("x-oss-enable-sha1") {
				http.Error(w, "missing opts", 400)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>object-key</Key><UploadId>upload-id</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			num, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			ok := num == lastPart+1
			if ok {
				lastPart, partData[num] = num, data
			}
			mu.Unlock()
			if !ok {
				http.Error(w, "out of order", 400)
				return
			}
			w.Header().Set("ETag", fmt.Sprintf("etag-%d", num))
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "upload-id":
			if dec, _ := base64.StdEncoding.DecodeString(r.Header.Get(oss.HTTPHeaderOssCallback)); string(dec) != testOSSParams().Callback.Callback {
				http.Error(w, "bad callback", 400)
				return
			}
			completed = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(cb)
		case r.Method == http.MethodDelete:
			aborts++
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()

	tok := sdk.UploadOSSTokenResp{AccessKeyID: "ak", AccessKeySecret: "sk", SecurityToken: "security-token"}
	client, _ := newP115OSSClient(&tok, oss.HTTPClient(&http.Client{Transport: &p115RewritingTransport{base: http.DefaultTransport, target: srv.Listener.Addr().String()}}))
	bucket, _ := client.Bucket("bucket")
	gotCB, err := uploadP115Multipart(context.Background(), testOSSParams(), preparedBytes(payload), int64(len(payload)), staticOSSProvider(bucket))
	var rebuilt []byte
	for n := 1; n <= len(partData); n++ {
		rebuilt = append(rebuilt, partData[n]...)
	}
	if err != nil || !completed || aborts != 0 || !bytes.Equal(gotCB, cb) || !bytes.Equal(rebuilt, payload) {
		t.Fatalf("sdk multipart err=%v completed=%v aborts=%d rebuilt=%d", err, completed, aborts, len(rebuilt))
	}
}
