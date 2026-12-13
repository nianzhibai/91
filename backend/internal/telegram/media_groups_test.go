package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/videoname"
)

func albumVideo(id int64, caption string) update {
	u := videoUpdate(id, 42)
	u.Message.MediaGroupID, u.Message.Caption, u.Message.Video.Name = "album", caption, ""
	u.Message.Video.FileID, u.Message.Video.UniqueID = fmt.Sprintf("file-%d", id), fmt.Sprintf("unique-%d", id)
	return u
}

func albumPhoto(id int64, caption string) update {
	u := albumVideo(id, caption)
	u.Message.Video, u.Message.Photo = nil, []media{{FileID: "photo", UniqueID: "photo-unique", Size: 50}}
	return u
}

func flushTestAlbum(t *testing.T, s *Service) {
	t.Helper()
	must(t, s.flushMediaGroups(context.Background(), time.Now().Add(mediaGroupQuietPeriod)))
}

func albumJobs(t *testing.T, cat *catalog.Catalog) map[string]*catalog.RemoteUploadJob {
	t.Helper()
	jobs, err := cat.ListImportJobs(context.Background(), "telegram", "", 0, 30)
	must(t, err)
	byFile := make(map[string]*catalog.RemoteUploadJob, len(jobs))
	for _, job := range jobs {
		src, err := catalog.DecodeTelegramSource(job)
		must(t, err)
		byFile[src.UniqueID] = job
	}
	return byFile
}

func TestMediaGroupPhotoCaptionNamesVideosBeforeAdmission(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	var photo update
	must(t, json.Unmarshal([]byte(`{"update_id":25,"message":{"message_id":25,"chat":{"id":42,"type":"private"},"from":{"id":42},"media_group_id":"album","caption":"海边旅行\n#旅行","photo":[{"file_id":"photo","file_unique_id":"photo-unique","file_size":50}]}}`), &photo))
	updates := []update{albumVideo(28, ""), albumVideo(26, ""), photo, albumVideo(27, "")}
	for i := range updates {
		updates[i].ID = int64(100 + i)
		must(t, s.accept(ctx, updates[i]))
	}
	must(t, s.flushMediaGroups(ctx, time.Now().Add(-mediaGroupQuietPeriod)))
	if len(albumJobs(t, cat)) != 0 {
		t.Fatal("videos queued before quiet period elapsed")
	}
	if _, err := cat.ClaimNextImportJob(ctx, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("incomplete album claimable: %v", err)
	}
	flushTestAlbum(t, s)
	jobs := albumJobs(t, cat)
	if len(jobs) != 3 {
		t.Fatalf("jobs=%v, want 3", jobs)
	}
	for id := int64(26); id <= 28; id++ {
		job := jobs[fmt.Sprintf("unique-%d", id)]
		if job == nil || job.RequestedTitle != fmt.Sprintf("海边旅行 #旅行 - %d", id-25) || job.State != "queued" {
			t.Fatalf("msg %d: %+v", id, job)
		}
		if src, err := catalog.DecodeTelegramSource(job); err != nil || src.MediaGroupID != "album" || src.MediaGroupDate == 0 {
			t.Fatalf("album meta = %+v err=%v", src, err)
		}
	}
	if rs, err := cat.PendingTelegramReceipts(ctx, s.BotID()); err != nil || len(rs) != 1 || rs[0].MessageID != 26 || len(rs[0].JobIDs) != 3 {
		t.Fatalf("shared receipt = %+v err=%v", rs, err)
	}
	for _, u := range updates {
		must(t, s.accept(ctx, u))
	}
	flushTestAlbum(t, s)
	if len(albumJobs(t, cat)) != 3 {
		t.Fatal("redelivery duplicated jobs")
	}
}

func TestMediaGroupRestartAndAuthRevocation(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	must(t, s.accept(ctx, albumVideo(2, "")))
	restarted := New(s.cfg, s.token, cat, s.uploadDir, s.reserve)
	restarted.botID = s.BotID()
	must(t, restarted.accept(ctx, albumPhoto(1, "重启后说明")))
	flushTestAlbum(t, restarted)
	if job := albumJobs(t, cat)["unique-2"]; job == nil || job.RequestedTitle != "重启后说明" {
		t.Fatalf("restarted job = %+v", job)
	}

	// Revoked sender after buffering must neither import nor buffer further updates.
	s2, cat2 := testService(t)
	must(t, s2.accept(ctx, albumPhoto(1, "说明")))
	must(t, s2.accept(ctx, albumVideo(2, "")))
	s2.cfg.AllowedUserIDs = nil
	flushTestAlbum(t, s2)
	if len(albumJobs(t, cat2)) != 0 {
		t.Fatal("revoked album imported")
	}
	if rs, err := cat2.PendingTelegramReceipts(ctx, s2.BotID()); err != nil || len(rs) != 0 {
		t.Fatalf("revoked sender received receipts: %v %v", rs, err)
	}
	must(t, s2.accept(ctx, albumVideo(3, "")))
	if groups, err := cat2.PendingTelegramMediaGroups(ctx, s2.BotID(), time.Now().Add(time.Hour)); err != nil || len(groups) != 0 {
		t.Fatalf("unauthorized update buffered: %v %v", groups, err)
	}
}

func TestMediaGroupRejectsWholeGroupAtomically(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		size  int64
	}{{"queue full", 1, 5}, {"too large", 100, 6}, {"size unknown", 100, 0}} {
		s, cat := testService(t)
		s.cfg.MaxPendingJobs, s.cfg.MaxFileSizeBytes = tc.limit, 5
		ctx := context.Background()
		last := albumVideo(3, "")
		last.Message.Video.Size = tc.size
		updates := []update{albumPhoto(1, "说明"), albumVideo(2, ""), last}
		for _, u := range updates {
			must(t, s.accept(ctx, u))
		}
		flushTestAlbum(t, s)
		if len(albumJobs(t, cat)) != 0 {
			t.Fatalf("%s: partially queued", tc.name)
		}
		if rs, err := cat.PendingTelegramReceipts(ctx, s.BotID()); err != nil || len(rs) != 1 || rs[0].JobID != "" || len(rs[0].JobIDs) != 0 {
			t.Fatalf("%s: receipt=%+v err=%v", tc.name, rs, err)
		}
		for _, u := range updates {
			must(t, s.accept(ctx, u))
		}
		if groups, _ := cat.PendingTelegramMediaGroups(ctx, s.BotID(), time.Now().Add(time.Hour)); len(groups) != 0 {
			t.Fatalf("%s: rejected messages re-staged", tc.name)
		}
	}
}

func TestMediaGroupLongTitlesAndDocumentFallback(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	for _, u := range []update{albumPhoto(1, strings.Repeat("很长的说明", 60)), albumVideo(2, ""), albumVideo(3, "")} {
		must(t, s.accept(ctx, u))
	}
	flushTestAlbum(t, s)
	jobs := albumJobs(t, cat)
	for id := 2; id <= 3; id++ {
		job := jobs[fmt.Sprintf("unique-%d", id)]
		if job == nil || len(job.RequestedTitle) > 120 || !strings.HasSuffix(job.RequestedTitle, fmt.Sprintf(" - %d", id-1)) {
			t.Fatalf("truncated title = %+v", job)
		}
		must(t, videoname.ValidateUploadTitle(job.RequestedTitle, ".mp4"))
	}

	s2, cat2 := testService(t)
	doc := albumVideo(2, "")
	doc.Message.Document, doc.Message.Video = doc.Message.Video, nil
	doc.Message.Document.Name = "原文件.mp4"
	must(t, s2.accept(ctx, albumPhoto(1, "")))
	must(t, s2.accept(ctx, doc))
	flushTestAlbum(t, s2)
	if job := albumJobs(t, cat2)["unique-2"]; job == nil || job.RequestedTitle != "原文件" {
		t.Fatalf("doc fallback = %+v", job)
	}
}

func TestMediaGroupDirectoriesIsolateAlbumsAndSenders(t *testing.T) {
	src := catalog.TelegramSource{BotID: 123, SenderID: 42, MediaGroupID: "album/../untrusted", MediaGroupTitle: "海边旅行\n下一行", MediaGroupDate: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC).Unix()}
	dir, key := mediaGroupStorage(src)
	if !strings.HasPrefix(dir, "海边旅行-") || filepath.Base(dir) != dir || key == "" {
		t.Fatalf("unsafe album dir: %q", dir)
	}
	src.MediaGroupTitle = ""
	dateDir, sameKey := mediaGroupStorage(src)
	if !strings.HasPrefix(dateDir, "2030-01-02_03-04-05-") || sameKey != key {
		t.Fatalf("date fallback dir: %q", dateDir)
	}
	src.SenderID++
	if d, k := mediaGroupStorage(src); d == dateDir || k == key {
		t.Fatal("different senders shared directory")
	}
	src.BotID++
	if d, _ := mediaGroupStorage(src); d == dateDir {
		t.Fatal("different bots shared directory")
	}
	src.MediaGroupID = ""
	if d, k := mediaGroupStorage(src); d != "" || k != "" {
		t.Fatal("single video acquired album directory")
	}

	s, cat := testService(t)
	ctx := context.Background()
	for _, u := range []update{albumVideo(1, "海边旅行\n说明"), albumVideo(2, ""), videoUpdate(4, 42)} {
		must(t, s.accept(ctx, u))
	}
	flushTestAlbum(t, s)
	jobs := albumJobs(t, cat)
	fetchDir := func(svc *Service, unique string) string {
		t.Helper()
		file, err := svc.Fetch(ctx, jobs[unique], func(string, int64, int64) error { return nil })
		must(t, err)
		if data, err := os.ReadFile(file.Path); err != nil || string(data) != "video" {
			t.Fatalf("downloaded bytes: %v", err)
		}
		return filepath.Dir(file.Path)
	}
	firstDir := fetchDir(s, "unique-1")
	restarted := New(s.cfg, s.token, cat, s.uploadDir, s.reserve)
	restarted.botID, restarted.client = s.BotID(), &fakeTransport{}
	decoded, _ := catalog.DecodeTelegramSource(jobs["unique-2"])
	decoded.MediaGroupTitle = "后到的新说明"
	raw, _ := json.Marshal(decoded)
	jobs["unique-2"].SourcePayload = string(raw)
	if fetchDir(restarted, "unique-2") != firstDir || fetchDir(restarted, "unique-1") != firstDir ||
		fetchDir(restarted, "unique") != filepath.Join(s.cfg.LocalFilesRoot, "library") {
		t.Fatal("album directory isolation failed across restart/retry/single")
	}
}
