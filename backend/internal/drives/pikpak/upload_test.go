package pikpak

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type fakeOSSBucket struct {
	putFn      func(string, io.Reader, ...oss.Option) error
	partFn     func(oss.InitiateMultipartUploadResult, io.Reader, int64, int, ...oss.Option) (oss.UploadPart, error)
	completeFn func(oss.InitiateMultipartUploadResult, []oss.UploadPart, ...oss.Option) (oss.CompleteMultipartUploadResult, error)
	abortFn    func(oss.InitiateMultipartUploadResult, ...oss.Option) error
}

func (b *fakeOSSBucket) PutObject(k string, r io.Reader, o ...oss.Option) error {
	return b.putFn(k, r, o...)
}
func (b *fakeOSSBucket) InitiateMultipartUpload(k string, _ ...oss.Option) (oss.InitiateMultipartUploadResult, error) {
	return oss.InitiateMultipartUploadResult{Bucket: "bucket", Key: k, UploadID: "upload-id"}, nil
}
func (b *fakeOSSBucket) UploadPart(imur oss.InitiateMultipartUploadResult, r io.Reader, sz int64, n int, o ...oss.Option) (oss.UploadPart, error) {
	return b.partFn(imur, r, sz, n, o...)
}
func (b *fakeOSSBucket) CompleteMultipartUpload(imur oss.InitiateMultipartUploadResult, p []oss.UploadPart, o ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
	return b.completeFn(imur, p, o...)
}
func (b *fakeOSSBucket) AbortMultipartUpload(imur oss.InitiateMultipartUploadResult, o ...oss.Option) error {
	if b.abortFn != nil {
		return b.abortFn(imur, o...)
	}
	return nil
}

func preparedBytes(data []byte) preparedUploadBody {
	r := bytes.NewReader(data)
	return preparedUploadBody{reader: r, readerAt: r}
}

func referenceGCID(data []byte) string {
	size, bs := int64(len(data)), int64(0x40000)
	for size > 0 && float64(size)/float64(bs) > 0x200 && bs < 0x200000 {
		bs <<= 1
	}
	outer := sha1.New()
	for off := int64(0); off < size; off += bs {
		inner := sha1.New()
		inner.Write(data[off:min(off+bs, size)])
		outer.Write(inner.Sum(nil))
	}
	return hex.EncodeToString(outer.Sum(nil))
}

func TestGCIDHashBlockSizesAndBuffer(t *testing.T) {
	for _, tc := range []struct{ size, bs int64 }{{0, 0x40000}, {0x40000 * 0x201, 0x80000}, {0x200000 * 0x300, 0x200000}} {
		if got := gcidBlockSize(tc.size); got != tc.bs {
			t.Errorf("gcidBlockSize(%d) = %#x", tc.size, got)
		}
	}
	for _, size := range []int{0, 0x40000 + 1, 0x40000 * 0x201} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i % 251)
		}
		h := NewGCID(int64(size))
		for off := 0; off < len(data); off += 4093 {
			_, _ = h.Write(data[off:min(off+4093, len(data))])
		}
		if s1, s2 := hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(h.Sum(nil)); s1 != referenceGCID(data) || s1 != s2 {
			t.Fatalf("size=%d got=%s/%s", size, s1, s2)
		}
	}
	h := NewGCID(5)
	_, _ = h.Write([]byte("wrong"))
	h.Reset()
	_, _ = h.Write([]byte("hello"))
	if hex.EncodeToString(h.Sum(nil)) != referenceGCID([]byte("hello")) {
		t.Fatal("Reset failed")
	}
	if _, _, _, err := bufferAndHashGCID("", bytes.NewReader([]byte("hello")), 10); err == nil {
		t.Fatal("accepted size mismatch")
	}
}

func TestUploadInstantAndFallbackList(t *testing.T) {
	ctx := context.Background()
	var gotReq map[string]any
	omitID, listCalled := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			if omitID {
				writeJSON(w, `{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":null,"file":{}}`)
			} else {
				writeJSON(w, `{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":null,"file":{"id":"instant-id","name":"test.mp4","kind":"drive#file"}}`)
			}
			return
		}
		listCalled = true
		writeJSON(w, `{"files":[{"id":"found-via-list","name":"test.mp4","kind":"drive#file"}]}`)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv)
	body := bytes.Repeat([]byte{0xAB}, 4096)
	id, err := d.Upload(ctx, "p1", "test.mp4", bytes.NewReader(body), int64(len(body)))
	if err != nil || id != "instant-id" || gotReq["kind"] != "drive#file" || gotReq["folder_type"] != "NORMAL" || gotReq["hash"] != strings.ToUpper(referenceGCID(body)) {
		t.Fatalf("instant id=%q err=%v req=%+v", id, err, gotReq)
	}
	omitID = true
	if id, err := d.Upload(ctx, "p1", "test.mp4", bytes.NewReader([]byte("payload")), 7); err != nil || id != "found-via-list" || !listCalled {
		t.Fatalf("fallback id=%q list=%v err=%v", id, listCalled, err)
	}
}

func TestUploadStagingAndValidation(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":null,"file":{"id":"ok","name":"t.mp4","kind":"drive#file"}}`)
	}))
	defer srv.Close()
	d := newTestDriver(t, srv)
	d.uploadTempDir = filepath.Join(t.TempDir(), "upload-tmp")
	srcPath := filepath.Join(t.TempDir(), "v.bin")
	_ = os.WriteFile(srcPath, bytes.Repeat([]byte{0x31}, 1024), 0o644)
	f, _ := os.Open(srcPath)
	defer f.Close()
	if _, err := d.Upload(ctx, "p", "t.mp4", f, 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.uploadTempDir); !os.IsNotExist(err) {
		t.Fatalf("temp dir created for ReadSeeker: %v", err)
	}
	if _, err := d.Upload(ctx, "p", "t.mp4", bytes.NewBuffer(bytes.Repeat([]byte{0x42}, 1024)), 1024); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(d.uploadTempDir); err != nil || len(entries) != 0 {
		t.Fatalf("temp dir leaked: %v %v", entries, err)
	}
	for _, tc := range []struct {
		name string
		size int64
		r    io.Reader
	}{{"f.mp4", 0, nil}, {"f.mp4", -1, bytes.NewReader(nil)}, {"   ", 1, bytes.NewReader([]byte{0})}, {"f.mp4", maxPikPakMultipartObjectSize + 1, bytes.NewReader([]byte{0})}} {
		if _, err := d.Upload(ctx, "p", tc.name, tc.r, tc.size); err == nil {
			t.Errorf("accepted invalid upload %+v", tc)
		}
	}
}

func TestUploadRetriesSessionOnDNSAndUsesCNAME(t *testing.T) {
	sessions, attempts := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sessions++
		writeJSON(w, fmt.Sprintf(`{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":{"kind":"drive#resumable","provider":"UPLOAD_TYPE_UNKNOWN","params":{"access_key_id":"ak","access_key_secret":"sk","bucket":"b","endpoint":"https://vip-%02d.upload.mypikpak.com","key":"k-%02d","security_token":"t"}},"file":{"id":"retry-%02d","name":"r.mp4","kind":"drive#file"}}`, sessions, sessions, sessions))
	}))
	defer srv.Close()

	d := newTestDriver(t, srv)
	var uploaded []byte
	d.uploadToOSSFunc = func(_ context.Context, _ *s3Params, body io.Reader) error {
		attempts++
		if attempts == 1 {
			return &net.DNSError{Err: "no such host", Name: "vip-01.upload.mypikpak.com"}
		}
		var err error
		uploaded, err = io.ReadAll(body)
		return err
	}
	payload := []byte("retry payload body")
	if id, err := d.Upload(context.Background(), "p", "r.mp4", bytes.NewReader(payload), int64(len(payload))); err != nil || id != "retry-02" || sessions != 2 || !bytes.Equal(uploaded, payload) {
		t.Fatalf("id=%q sessions=%d err=%v", id, sessions, err)
	}
	params := &s3Params{AccessKeyID: "ak", AccessKeySecret: "sk", Bucket: "vip-lixian-07", Endpoint: "http://upload-a10b.mypikpak.com", Key: "upload_tmp/object-key"}
	client, _ := newPikPakOSSClient(params)
	bucket, _ := client.Bucket(params.Bucket)
	if signed, err := bucket.SignURL(params.Key, oss.HTTPPut, 60); err != nil || strings.Contains(signed, "vip-lixian-07.upload-a10b.mypikpak.com") || !strings.Contains(signed, "http://upload-a10b.mypikpak.com/upload_tmp%2Fobject-key") {
		t.Fatalf("signed URL = %q, err=%v", signed, err)
	}
}

func TestPlanMultipartAndSmallPutObject(t *testing.T) {
	for _, tc := range []struct {
		size, wantFirst int64
		wantParts       int
	}{
		{pikpakMultipartThreshold + 1, pikpakMultipartMinPartSize, 11},
		{423410512, 4234106, 100},
		{6 * pikpakMultipartBandSize, 10737419, 600},
	} {
		chunks, err := planPikPakMultipart(tc.size)
		var total int64
		for i, c := range chunks {
			if c.number != i+1 || c.offset != total {
				t.Fatalf("bad chunk %+v", c)
			}
			total += c.size
		}
		if err != nil || len(chunks) != tc.wantParts || chunks[0].size != tc.wantFirst || total != tc.size {
			t.Fatalf("size=%d len=%d total=%d err=%v", tc.size, len(chunks), total, err)
		}
	}
	r := bytes.NewReader([]byte("prefix-small payload"))
	_, _ = r.Seek(7, io.SeekStart)
	var got []byte
	bucket := &fakeOSSBucket{putFn: func(_ string, rd io.Reader, _ ...oss.Option) error {
		var err error
		got, err = io.ReadAll(rd)
		return err
	}}
	if err := uploadPreparedBodyToOSS(context.Background(), bucket, &s3Params{Key: "k", SecurityToken: "t"}, preparedUploadBody{reader: r, readerAt: r, start: 7}, 13); err != nil || string(got) != "small payload" {
		t.Fatalf("small PutObject got=%q err=%v", got, err)
	}
}

func TestUploadMultipartConcurrencyAndPartOrder(t *testing.T) {
	payload := bytes.Repeat([]byte("multipart-payload-"), 620000)
	var active, maxActive atomic.Int32
	var completed []oss.UploadPart
	aborts := 0
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })

	bucket := &fakeOSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, r io.Reader, _ int64, num int, _ ...oss.Option) (oss.UploadPart, error) {
			cur := active.Add(1)
			for old := maxActive.Load(); cur > old && !maxActive.CompareAndSwap(old, cur); old = maxActive.Load() {
			}
			if cur >= 2 {
				releaseOnce()
			}
			select {
			case <-release:
			case <-time.After(2 * time.Second):
				return oss.UploadPart{}, errors.New("workers did not overlap")
			}
			_, _ = io.Copy(io.Discard, r)
			active.Add(-1)
			return oss.UploadPart{PartNumber: num, ETag: fmt.Sprintf("etag-%d", num)}, nil
		},
		completeFn: func(_ oss.InitiateMultipartUploadResult, parts []oss.UploadPart, _ ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
			completed = append([]oss.UploadPart(nil), parts...)
			return oss.CompleteMultipartUploadResult{}, nil
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	if err := uploadMultipartBodyToOSS(context.Background(), bucket, &s3Params{Key: "k", SecurityToken: "t"}, preparedBytes(payload), int64(len(payload))); err != nil || maxActive.Load() < 2 || aborts != 0 || len(completed) == 0 {
		t.Fatalf("err=%v maxActive=%d aborts=%d parts=%d", err, maxActive.Load(), aborts, len(completed))
	}
	for i, p := range completed {
		if p.PartNumber != i+1 {
			t.Fatalf("part order %+v", p)
		}
	}
}

func TestUploadMultipartThroughAliyunOSSSDK(t *testing.T) {
	payload := bytes.Repeat([]byte{0x63}, int(pikpakMultipartThreshold+1))
	var mu sync.Mutex
	partData := map[int][]byte{}
	completed, aborts := false, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(ossSecurityTokenHeaderName) != "security-token" {
			t.Errorf("security token = %q", r.Header.Get(ossSecurityTokenHeaderName))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>object-key</Key><UploadId>upload-id</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			num, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			partData[num] = data
			mu.Unlock()
			w.Header().Set("ETag", fmt.Sprintf("etag-%d", num))
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "upload-id":
			completed = true
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Location>t</Location><Bucket>bucket</Bucket><Key>object-key</Key><ETag>e</ETag></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodDelete:
			aborts++
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()

	p := &s3Params{AccessKeyID: "ak", AccessKeySecret: "sk", Bucket: "bucket", Endpoint: "http://upload-test.mypikpak.net", Key: "object-key", SecurityToken: "security-token"}
	client, _ := newPikPakOSSClient(p, oss.HTTPClient(&http.Client{Transport: &rewritingTransport{base: http.DefaultTransport, target: srv.Listener.Addr().String()}}))
	bucket, _ := client.Bucket(p.Bucket)
	if err := uploadPreparedBodyToOSS(context.Background(), bucket, p, preparedBytes(payload), int64(len(payload))); err != nil {
		t.Fatal(err)
	}
	var rebuilt []byte
	for n := 1; n <= len(partData); n++ {
		rebuilt = append(rebuilt, partData[n]...)
	}
	if !completed || aborts != 0 || !bytes.Equal(rebuilt, payload) {
		t.Fatalf("completed=%v aborts=%d rebuilt=%d", completed, aborts, len(rebuilt))
	}
}

func TestUploadMultipartRetriesAndEOFCompletion(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, int(pikpakMultipartThreshold+1))
	var mu sync.Mutex
	attempts, aborts := map[int]int{}, 0
	bucket := &fakeOSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, r io.Reader, _ int64, num int, _ ...oss.Option) (oss.UploadPart, error) {
			mu.Lock()
			attempts[num]++
			retry := num == 1 && attempts[num] == 1
			mu.Unlock()
			if retry {
				return oss.UploadPart{}, &net.DNSError{Err: "temp", Name: "oss.example"}
			}
			_, _ = io.Copy(io.Discard, r)
			return oss.UploadPart{PartNumber: num, ETag: fmt.Sprintf("etag-%d", num)}, nil
		},
		completeFn: func(_ oss.InitiateMultipartUploadResult, _ []oss.UploadPart, _ ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
			return oss.CompleteMultipartUploadResult{}, io.EOF
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	if err := uploadMultipartBodyToOSS(context.Background(), bucket, &s3Params{Key: "k", SecurityToken: "t"}, preparedBytes(payload), int64(len(payload))); err != nil || attempts[1] != 2 || aborts != 0 {
		t.Fatalf("err=%v att=%v aborts=%d", err, attempts, aborts)
	}
}

func TestUploadMultipartFailureAndCancellationAbort(t *testing.T) {
	payload := bytes.Repeat([]byte{0x4f}, int(pikpakMultipartThreshold+1))
	aborts, completes := 0, 0
	bFail := &fakeOSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, _ io.Reader, _ int64, num int, _ ...oss.Option) (oss.UploadPart, error) {
			if num == 1 {
				return oss.UploadPart{}, errors.New("denied")
			}
			return oss.UploadPart{PartNumber: num, ETag: "e"}, nil
		},
		completeFn: func(_ oss.InitiateMultipartUploadResult, _ []oss.UploadPart, _ ...oss.Option) (oss.CompleteMultipartUploadResult, error) {
			completes++
			return oss.CompleteMultipartUploadResult{}, nil
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	if err := uploadMultipartBodyToOSS(context.Background(), bFail, &s3Params{Key: "k", SecurityToken: "t"}, preparedBytes(payload), int64(len(payload))); err == nil || aborts != 1 || completes != 0 {
		t.Fatalf("fail err=%v aborts=%d completes=%d", err, aborts, completes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	startOnce := sync.OnceFunc(func() { close(started) })
	aborts = 0
	bCancel := &fakeOSSBucket{
		partFn: func(_ oss.InitiateMultipartUploadResult, r io.Reader, _ int64, _ int, _ ...oss.Option) (oss.UploadPart, error) {
			startOnce()
			<-release
			_, err := r.Read(make([]byte, 1))
			return oss.UploadPart{}, err
		},
		abortFn: func(_ oss.InitiateMultipartUploadResult, _ ...oss.Option) error { aborts++; return nil },
	}
	res := make(chan error, 1)
	go func() {
		res <- uploadMultipartBodyToOSS(ctx, bCancel, &s3Params{Key: "k", SecurityToken: "t"}, preparedBytes(payload), int64(len(payload)))
	}()
	<-started
	cancel()
	close(release)
	if err := <-res; !errors.Is(err, context.Canceled) || aborts != 1 {
		t.Fatalf("cancel err=%v aborts=%d", err, aborts)
	}
}
