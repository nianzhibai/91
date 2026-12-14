package telegramupload

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/drives/webdav"
)

type fakeCloud struct {
	files        map[string]drives.Entry
	uploads      int
	failUpload   bool
	failStat     bool
	failStream   bool
	wrongSize    bool
	directoryErr error
	listErr      error
	uploadErr    error
	statErr      error
	streamErr    error
	afterUpload  func()
	directories  map[string]string
}

func (d *fakeCloud) ID() string                 { return "cloud" }
func (d *fakeCloud) Kind() string               { return "webdav" }
func (d *fakeCloud) RootID() string             { return "root" }
func (d *fakeCloud) Init(context.Context) error { return nil }
func (d *fakeCloud) EnsureDir(_ context.Context, directory string) (string, error) {
	if d.directories != nil && d.directoryErr == nil {
		if d.directories[directory] == "" {
			d.directories[directory] = "folder-" + strconv.Itoa(len(d.directories)+1)
		}
		return d.directories[directory], nil
	}
	return "folder", d.directoryErr
}
func (d *fakeCloud) List(_ context.Context, parent string) ([]drives.Entry, error) {
	if d.listErr != nil {
		return nil, d.listErr
	}
	var entries []drives.Entry
	for _, e := range d.files {
		if e.ParentID == "" || e.ParentID == parent {
			entries = append(entries, e)
		}
	}
	return entries, nil
}
func (d *fakeCloud) Stat(_ context.Context, id string) (*drives.Entry, error) {
	if d.statErr != nil {
		return nil, d.statErr
	}
	if d.failStat {
		return nil, errors.New("not visible yet")
	}
	e, ok := d.files[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	if d.wrongSize {
		e.Size++
	}
	return &e, nil
}
func (d *fakeCloud) StreamURL(context.Context, string) (*drives.StreamLink, error) {
	if d.streamErr != nil {
		return nil, d.streamErr
	}
	if d.failStream {
		return nil, errors.New("no playback")
	}
	return &drives.StreamLink{URL: "https://example.com/video"}, nil
}
func (d *fakeCloud) Upload(_ context.Context, parent, name string, r io.Reader, size int64) (string, error) {
	d.uploads++
	if d.uploadErr != nil {
		return "", d.uploadErr
	}
	if d.failUpload {
		return "", errors.New("provider credential must not escape")
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	if int64(len(data)) != size {
		return "", errors.New("wrong bytes")
	}
	d.files[name] = drives.Entry{ID: name, Name: name, ParentID: parent, Size: size}
	if d.afterUpload != nil {
		d.afterUpload()
	}
	return name, nil
}

func fixture(t *testing.T) (Config, *catalog.Video, *fakeCloud) {
	t.Helper()
	ctx := context.Background()
	c, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.UpsertDrive(ctx, &catalog.Drive{ID: "cloud", Name: "Cloud Drive", Kind: "webdav", Status: "ok", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TelegramPaused(ctx, 123); err != nil {
		t.Fatal(err)
	}
	if err := c.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: 1, MessageID: 1, ChatID: 42, SenderID: 42}, &catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: "tg-file", UniqueID: "unique", Size: 5}, "job", "video", 100); err != nil {
		t.Fatal(err)
	}
	if err := c.TransitionRemoteUploadJob(ctx, "job", catalog.RemoteUploadQueued, catalog.RemoteUploadSaving); err != nil {
		t.Fatal(err)
	}
	v := &catalog.Video{ID: "video-tg", DriveID: "local-upload", FileID: "video.mp4", FileName: "video.mp4", Title: "video", Size: 5, Ext: "mp4"}
	if err := c.FinalizeRemoteUpload(ctx, "job", v, nil, nil); err != nil {
		t.Fatal(err)
	}
	userID, err := c.CreateUser(ctx, "tg-viewer", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetUserReaction(ctx, userID, v.ID, catalog.VideoReactionLike); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, v.FileID), []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	d := &fakeCloud{files: map[string]drives.Entry{}}
	return Config{Catalog: c, Target: d, LocalDirectory: dir, TargetDirectory: "Telegram"}, v, d
}

func moveFixtureToTelegramLibrary(t *testing.T, cfg *Config, v *catalog.Video, fileID, directory, groupKey string) string {
	t.Helper()
	ctx := context.Background()
	file, err := cfg.Catalog.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{
		FileID: fileID, JobID: "job", Directory: directory, GroupKey: groupKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	local, err := telegramstorage.Prepare(cfg.TelegramDirectory, file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(cfg.LocalDirectory, v.FileID), local); err != nil {
		t.Fatal(err)
	}
	v.DriveID, v.FileID = catalog.TelegramLocalDriveID, file.FileID
	if err := cfg.Catalog.MigrateVideoToDrive(ctx, v.ID, catalog.VideoDriveMigration{
		DriveID: v.DriveID, FileID: v.FileID, FileName: v.FileName, ParentID: directory, DirName: directory,
	}); err != nil {
		t.Fatal(err)
	}
	return local
}

func TestTransferChangesStorageAndPreservesIdentity(t *testing.T) {
	cfg, v, d := fixture(t)
	ctx := context.Background()
	if err := cfg.Catalog.UpsertVideo(ctx, &catalog.Video{ID: "ordinary", DriveID: "local-upload", FileID: "ordinary.mp4", Title: "TG", Tags: []string{"TG"}, Size: 5}); err != nil {
		t.Fatal(err)
	}
	ordinaryPath := filepath.Join(cfg.LocalDirectory, "ordinary.mp4")
	if err := os.WriteFile(ordinaryPath, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	saved, err := cfg.Catalog.GetVideo(ctx, v.ID)
	if err != nil || saved.DriveID != "cloud" || saved.FileID != destinationName(v) || saved.ParentID != "folder" || saved.Title != v.Title || saved.Likes != 1 || !slices.Contains(saved.Tags, "TG") {
		t.Fatalf("migration lost metadata: %+v %v", saved, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected local cleanup: %v", err)
	}
	ordinary, err := cfg.Catalog.GetVideo(ctx, "ordinary")
	if err != nil || ordinary.DriveID != "local-upload" {
		t.Fatal("ordinary upload was moved")
	}
	if data, err := os.ReadFile(ordinaryPath); err != nil || string(data) != "other" {
		t.Fatalf("ordinary upload file changed: %q %v", data, err)
	}
	if err := Run(ctx, cfg); err != nil || d.uploads != 1 {
		t.Fatalf("repeat uploaded again: %d %v", d.uploads, err)
	}
	if mapped, err := cfg.Catalog.TelegramVideoID(ctx, 123, "unique"); err != nil || mapped != v.ID {
		t.Fatal("Telegram deduplication mapping changed")
	}

	// Same-title long imports get distinct, length-bounded destination names.
	a := &catalog.Video{ID: "a", FileID: strings.Repeat("视", 75) + ".mp4"}
	b := *a
	b.ID = "b"
	if name := destinationName(a); name == destinationName(&b) || len(name) > 240 || !strings.HasSuffix(name, ".mp4") {
		t.Fatalf("unstable or oversized destination name: %q", name)
	}
}

func TestFailedTransfersRemainLocalAndReconcileRemoteWrite(t *testing.T) {
	for _, failure := range []string{"upload", "stat", "size", "stream"} {
		t.Run(failure, func(t *testing.T) {
			cfg, v, d := fixture(t)
			d.failUpload = failure == "upload"
			d.failStat = failure == "stat"
			d.wrongSize = failure == "size"
			d.failStream = failure == "stream"
			ctx := context.Background()
			if err := Run(ctx, cfg); err == nil || strings.Contains(err.Error(), "credential") {
				t.Fatalf("expected sanitized failure: %v", err)
			}
			saved, err := cfg.Catalog.GetVideo(ctx, v.ID)
			if err != nil || saved.DriveID != "local-upload" {
				t.Fatal("failed upload changed storage")
			}
			if _, err := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID)); err != nil {
				t.Fatal("failed upload removed local file")
			}
			d.failUpload, d.failStat, d.wrongSize, d.failStream = false, false, false, false
			if err := Run(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("successful retry did not remove local video: %v", err)
			}
			want := 1
			if failure == "upload" {
				want = 2
			}
			if d.uploads != want {
				t.Fatalf("remote-write recovery uploaded duplicate: %d", d.uploads)
			}
		})
	}
}

func TestTransferSafetyGuards(t *testing.T) {
	for _, mode := range []string{"conflict", "symlink", "cancel", "migrate"} {
		t.Run(mode, func(t *testing.T) {
			cfg, v, d := fixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "conflict":
				name := destinationName(v)
				d.files[name] = drives.Entry{ID: name, Name: name, Size: 99}
			case "symlink":
				p := filepath.Join(cfg.LocalDirectory, v.FileID)
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), p); err != nil {
					t.Skip(err)
				}
			case "cancel":
				d.afterUpload = cancel
			case "migrate":
				d.afterUpload = func() {
					if err := cfg.Catalog.MigrateVideoToDrive(ctx, v.ID, catalog.VideoDriveMigration{DriveID: "other-cloud", FileID: "other-file"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := Run(ctx, cfg); err == nil {
				t.Fatal("expected guard rejection or interruption")
			}
			if (mode == "conflict" || mode == "symlink") && d.uploads != 0 {
				t.Fatalf("unsafe upload occurred: %d", d.uploads)
			}
			if _, err := os.Lstat(filepath.Join(cfg.LocalDirectory, v.FileID)); err != nil {
				t.Fatal("local file removed on aborted transfer")
			}
			if saved, err := cfg.Catalog.GetVideo(context.Background(), v.ID); err != nil || saved.DriveID == "cloud" {
				t.Fatalf("aborted transfer migrated storage: %+v %v", saved, err)
			}
		})
	}
}

func TestTransferSharedLibraryAlbums(t *testing.T) {
	cfg, first, cloud := fixture(t)
	ctx := context.Background()
	cfg.TelegramDirectory = t.TempDir()
	cloud.directories = make(map[string]string)
	const albumA, albumB = "海边旅行-a1b2", "海边旅行-c3d4"

	firstPath := moveFixtureToTelegramLibrary(t, &cfg, first, "job.media", albumA, "a")
	// Relocate TelegramDirectory to verify storage paths are resolved relative to the configured root.
	relocated := filepath.Join(t.TempDir(), "relocated")
	if err := os.Rename(cfg.TelegramDirectory, relocated); err != nil {
		t.Fatal(err)
	}
	cfg.TelegramDirectory = relocated
	firstPath = filepath.Join(relocated, "library", albumA, "job.media")

	// Failed transfer must keep shared library source untouched.
	cloud.failStat = true
	if err := Run(ctx, cfg); err == nil {
		t.Fatal("expected stat failure")
	}
	if saved, err := cfg.Catalog.GetVideo(ctx, first.ID); err != nil || saved.DriveID != catalog.TelegramLocalDriveID {
		t.Fatalf("failed transfer changed source: %+v %v", saved, err)
	}
	if _, err := os.Stat(firstPath); err != nil {
		t.Fatal("failed transfer removed shared library file")
	}
	cloud.failStat = false

	videoIDs := []string{first.ID}
	for i, directory := range []string{albumA, albumB} {
		id := "album-video-" + strconv.Itoa(i)
		if err := cfg.Catalog.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, ChatID: 42, SenderID: 42, MessageID: int64(i + 10), UpdateID: int64(i + 10)}, &catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: id, UniqueID: id, Size: 5}, id, id, 100); err != nil {
			t.Fatal(err)
		}
		file, err := cfg.Catalog.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: id + ".media", JobID: id, Directory: directory, GroupKey: directory})
		if err != nil {
			t.Fatal(err)
		}
		local, err := telegramstorage.Prepare(cfg.TelegramDirectory, file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(local, []byte("video"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Catalog.TransitionRemoteUploadJob(ctx, id, catalog.RemoteUploadQueued, catalog.RemoteUploadSaving); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Catalog.FinalizeRemoteUpload(ctx, id, &catalog.Video{ID: id, DriveID: catalog.TelegramLocalDriveID, FileID: file.FileID, FileName: id + ".mp4", Title: id, Size: 5}, nil, nil); err != nil {
			t.Fatal(err)
		}
		videoIDs = append(videoIDs, id)
	}

	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if len(cloud.directories) != 2 || cloud.directories["Telegram/"+albumA] == cloud.directories["Telegram/"+albumB] {
		t.Fatalf("albums were uploaded to the same folder: %v", cloud.directories)
	}
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatal("successful transfer retained shared library file")
	}
	for i, id := range videoIDs {
		video, err := cfg.Catalog.GetVideo(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		directory := albumA
		if i == 2 {
			directory = albumB
		}
		if video.ParentID != cloud.directories["Telegram/"+directory] || video.DirName != directory || video.DriveID != "cloud" {
			t.Fatalf("migration lost album directory: %+v", video)
		}
	}
	if collection, err := cfg.Catalog.ListVisibleVideosByDirectory(ctx, "cloud", cloud.directories["Telegram/"+albumA]); err != nil || len(collection) != 2 {
		t.Fatalf("migrated album collection = %d, err=%v", len(collection), err)
	}
	if err := Run(ctx, cfg); err != nil || cloud.uploads != 3 {
		t.Fatalf("repeat sweep uploaded again: uploads=%d err=%v", cloud.uploads, err)
	}
}

func TestTransferProxyRoutesCloudRequestsAndRejectsInvalidProxy(t *testing.T) {
	t.Run("invalid_proxy", func(t *testing.T) {
		cfg, v, cloud := fixture(t)
		cfg.UploadProxy = "ftp://user:private_password@proxy.example"
		err := Run(context.Background(), cfg)
		if err == nil || strings.Contains(err.Error(), "private_password") || cloud.uploads != 0 {
			t.Fatalf("expected sanitized invalid proxy error: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID)); err != nil {
			t.Fatal("invalid proxy removed local file")
		}
	})

	for _, mode := range []string{"proxy", "default", "failed_proxy"} {
		t.Run(mode, func(t *testing.T) {
			cfg, v, _ := fixture(t)
			var originCalls, proxyCalls, mkdirCalls, uploadCalls atomic.Int32
			var folderExists, uploaded atomic.Bool
			filePath := "/Telegram/" + destinationName(v)
			dav := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestPath := strings.TrimSuffix(r.URL.Path, "/")
				switch r.Method {
				case "MKCOL":
					mkdirCalls.Add(1)
					folderExists.Store(true)
					w.WriteHeader(http.StatusCreated)
				case http.MethodPut:
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != "video" || requestPath != filePath {
						t.Errorf("unexpected upload: path=%s bytes=%q err=%v", requestPath, body, err)
					}
					uploadCalls.Add(1)
					uploaded.Store(true)
					w.WriteHeader(http.StatusCreated)
				case "PROPFIND":
					if (requestPath == "/Telegram" && !folderExists.Load()) || (requestPath == filePath && !uploaded.Load()) {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					resourceType := "<d:collection/>"
					if requestPath == filePath {
						resourceType = ""
					}
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusMultiStatus)
					fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>%s</d:href><d:propstat><d:prop><d:resourcetype>%s</d:resourcetype><d:getcontentlength>5</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, r.URL.Path, resourceType)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originCalls.Add(1)
				if r.Header.Get("Proxy-Authorization") != "" {
					t.Error("proxy credentials leaked to origin")
				}
				dav.ServeHTTP(w, r)
			}))
			t.Cleanup(origin.Close)
			originURL, _ := url.Parse(origin.URL)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxyCalls.Add(1)
				if !r.URL.IsAbs() || r.URL.Host != originURL.Host {
					t.Errorf("unexpected proxy target: %s", r.URL)
				}
				if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:private_password")) {
					t.Error("missing proxy authentication")
				}
				if mode == "failed_proxy" {
					http.Error(w, "private_password", http.StatusBadGateway)
					return
				}
				dav.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			proxyURL, _ := url.Parse(proxy.URL)
			proxyURL.User = url.UserPassword("user", "private_password")
			if mode != "default" {
				cfg.UploadProxy = proxyURL.String()
			}
			cfg.Target = webdav.New(webdav.Config{ID: "cloud", BaseURL: origin.URL})
			ctx := context.Background()
			if _, err := cfg.Target.List(ctx, "/"); err != nil {
				t.Fatal(err)
			}
			err := Run(ctx, cfg)
			if mode == "failed_proxy" {
				if err == nil || strings.Contains(err.Error(), "private_password") || uploaded.Load() {
					t.Fatalf("expected sanitized proxy failure: %v", err)
				}
			} else if err != nil || mkdirCalls.Load() != 1 || uploadCalls.Load() != 1 {
				t.Fatalf("transfer failed: %v", err)
			}
			if mode == "default" {
				if proxyCalls.Load() != 0 || originCalls.Load() <= 1 {
					t.Fatal("empty proxy did not use default transport")
				}
			} else if proxyCalls.Load() == 0 || originCalls.Load() != 1 {
				t.Fatal("configured transfer bypassed its proxy")
			}
			saved, err := cfg.Catalog.GetVideo(ctx, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, fileErr := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID))
			if mode == "failed_proxy" {
				if saved.DriveID != v.DriveID || fileErr != nil {
					t.Fatal("proxy failure changed storage or removed local file")
				}
			} else if saved.DriveID != "cloud" || !errors.Is(fileErr, os.ErrNotExist) {
				t.Fatal("successful upload did not migrate storage and clean up")
			}
			beforeOrigin, beforeProxy := originCalls.Load(), proxyCalls.Load()
			if _, err := cfg.Target.List(ctx, "/"); err != nil {
				t.Fatal(err)
			}
			if originCalls.Load() != beforeOrigin+1 || proxyCalls.Load() != beforeProxy {
				t.Fatal("transfer proxy affected later ordinary drive requests")
			}
		})
	}
}
