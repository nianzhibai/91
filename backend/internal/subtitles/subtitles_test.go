package subtitles

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestDurationCompatibleAndLookupKey(t *testing.T) {
	for _, tt := range []struct {
		video, sub int
		want       bool
	}{
		{0, 900, true},
		{900, 0, true},
		{300, 330, true},
		{300, 331, false},
		{3600, 3672, true},
		{3600, 3673, false},
		{10000, 10120, true},
		{10000, 10121, false},
	} {
		if got := DurationCompatible(tt.video, tt.sub); got != tt.want {
			t.Errorf("DurationCompatible(%d, %d) = %v, want %v", tt.video, tt.sub, got, tt.want)
		}
	}

	fileIDDigest := sha1.Sum([]byte("file-1"))
	fileNameDigest := sha1.Sum([]byte("movie.mp4"))
	for _, tt := range []struct {
		req     Request
		want    string
		wantErr bool
	}{
		{Request{ContentHash: " 0123456789abcdef0123456789abcdef01234567 ", SampledSHA256: "sampled", FileID: "file-1"}, "0123456789ABCDEF0123456789ABCDEF01234567", false},
		{Request{ContentHash: " md5-value ", SampledSHA256: "sampled"}, "md5-value", false},
		{Request{SampledSHA256: " sampled-value ", FileID: "file-1"}, "sampled-value", false},
		{Request{FileID: "file-1", FileName: "movie.mp4"}, strings.ToUpper(hex.EncodeToString(fileIDDigest[:])), false},
		{Request{FileName: "movie.mp4"}, strings.ToUpper(hex.EncodeToString(fileNameDigest[:])), false},
		{Request{}, "", true},
	} {
		got, err := subtitleLookupKey(tt.req)
		if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
			t.Errorf("subtitleLookupKey(%+v) = %q, %v; want %q err=%v", tt.req, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestGuangYaPanClientRequestsFixedEndpointAnonymously(t *testing.T) {
	const gcid = "0123456789abcdef0123456789abcdef01234567"
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != guangYaPanSubtitlePath {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		for name, values := range r.Header {
			lower := strings.ToLower(name)
			if lower == "authorization" || lower == "cookie" || lower == "did" || lower == "dt" ||
				strings.Contains(lower, "device") || strings.Contains(lower, "account") || strings.Contains(lower, "client-id") {
				t.Fatalf("anonymous request leaked header %s=%q", name, values)
			}
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 3 || body["gcid"] != strings.ToUpper(gcid) || body["name"] != "HND-970.mp4" || body["duration"] != float64(257) {
			t.Fatalf("request body = %#v", body)
		}
		writeSubtitleJSON(t, w, map[string]any{
			"code": 0,
			"data": map[string]any{"list": []map[string]any{
				{"gcid": gcid, "source": 1, "name": "简体中文", "duration": 257000, "languages": []string{"zh-CN"}, "url": "https://sub.example/HND-970.srt?token=signed"},
				{"cid": "online-2", "source": 2, "name": "English", "ext": ".vtt", "duration": 257, "languages": []string{"", "en"}, "url": "https://sub.example/HND-970.vtt"},
				{"cid": "empty-url", "ext": "srt"},
			}},
		})
	}))
	defer server.Close()

	jar, _ := cookiejar.New(nil)
	serverURL, _ := url.Parse(server.URL)
	jar.SetCookies(serverURL, []*http.Cookie{{Name: "account_session", Value: "must-not-leak"}})
	client := NewGuangYaPanClient(GuangYaPanConfig{BaseURL: server.URL, HTTPClient: &http.Client{Jar: jar}})
	subs, err := client.Subtitles(context.Background(), Request{
		FileID: "file-1", FileName: "HND-970.mp4", ContentHash: gcid, DurationSeconds: 257,
	})
	if err != nil || calls != 1 || len(subs) != 2 {
		t.Fatalf("calls=%d subs=%#v err=%v", calls, subs, err)
	}
	if subs[0].ID != gcid || subs[0].Ext != "srt" || subs[0].Language != "zh-CN" || subs[0].SourceLabel != "inner" || subs[0].DurationSeconds != 257 ||
		subs[1].ID != "online-2" || subs[1].Ext != "vtt" || subs[1].Language != "en" || subs[1].SourceLabel != "online" {
		t.Fatalf("parsed subs = %#v", subs)
	}
}

func TestGuangYaPanClientLookupOrderAndFiltering(t *testing.T) {
	t.Run("stops_on_first_compatible_alias_hit", func(t *testing.T) {
		var names []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			name, _ := body["name"].(string)
			names = append(names, name)
			var list []map[string]any
			if name == "MIMK-284" {
				list = []map[string]any{
					{"cid": "correct", "name": "MIMK-284.srt", "ext": "srt", "duration": 9295000, "url": "https://sub.example/MIMK-284.srt"},
					{"cid": "wrong-duration", "name": "DLDSS-493.srt", "ext": "srt", "duration": 8695000, "url": "https://sub.example/DLDSS-493.srt"},
				}
			}
			writeSubtitleJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"list": list}})
		}))
		defer server.Close()
		subs, err := NewGuangYaPanClient(GuangYaPanConfig{BaseURL: server.URL}).Subtitles(context.Background(), Request{
			FileID: "file-1", FileName: "www.example@MIMK-284.mp4", LookupNames: []string{"MIMK-284"}, SampledSHA256: "sampled-hash", DurationSeconds: 9336,
		})
		if err != nil || !reflect.DeepEqual(names, []string{"MIMK-284"}) || !reflect.DeepEqual(subtitleIDsForTest(subs), []string{"correct"}) {
			t.Fatalf("names=%v subs=%v err=%v", names, subs, err)
		}
	})

	t.Run("falls_back_to_filename_and_zero_duration", func(t *testing.T) {
		var reqs []map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			reqs = append(reqs, body)
			var list []map[string]any
			if body["name"] == "HND-970" && body["duration"] == float64(0) {
				list = []map[string]any{
					{"cid": "unknown", "ext": "srt", "duration": 0, "url": "https://sub.example/unknown.srt"},
					{"cid": "close", "ext": "ass", "duration": 7220000, "url": "https://sub.example/close.ass"},
					{"cid": "wrong", "ext": "srt", "duration": 6800000, "url": "https://sub.example/wrong.srt"},
				}
			}
			writeSubtitleJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"list": list}})
		}))
		defer server.Close()
		subs, err := NewGuangYaPanClient(GuangYaPanConfig{BaseURL: server.URL}).Subtitles(context.Background(), Request{
			FileID: "file-1", FileName: "long HND-970.mp4", LookupNames: []string{"HND-970"}, SampledSHA256: "sampled-hash", DurationSeconds: 7256,
		})
		if err != nil || len(reqs) != 3 || !reflect.DeepEqual(subtitleIDsForTest(subs), []string{"unknown", "close"}) {
			t.Fatalf("reqs=%#v subs=%v err=%v", reqs, subs, err)
		}
		wantNames := []string{"HND-970", "long HND-970.mp4", "HND-970"}
		wantDur := []float64{7256, 7256, 0}
		for i := range reqs {
			if reqs[i]["name"] != wantNames[i] || reqs[i]["duration"] != wantDur[i] || reqs[i]["gcid"] != "sampled-hash" {
				t.Fatalf("request %d = %#v", i, reqs[i])
			}
		}
	})
}

func TestGuangYaPanClientReturnsUpstreamFailures(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
	}{
		{http.StatusTooManyRequests, `{"code":429,"msg":"limited"}`},
		{http.StatusBadGateway, `{"code":0}`},
		{http.StatusOK, `{`},
		{http.StatusOK, `{"code":503,"msg":"busy"}`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte(tt.body))
		}))
		_, err := NewGuangYaPanClient(GuangYaPanConfig{BaseURL: server.URL}).Subtitles(context.Background(), Request{FileID: "file-1", FileName: "movie.mp4"})
		server.Close()
		if err == nil {
			t.Fatalf("status=%d body=%q succeeded, want error", tt.status, tt.body)
		}
	}
}

func subtitleIDsForTest(subs []Subtitle) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = s.ID
	}
	return out
}

func writeSubtitleJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Fatal(err)
	}
}
