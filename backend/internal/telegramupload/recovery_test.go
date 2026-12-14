package telegramupload

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
)

func interruptAfterMigration(t *testing.T, cfg Config) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg.OnMigrated = func(*catalog.Video) { cancel() }
	if err := Run(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption after source switch, got %v", err)
	}
	jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("missing durable cleanup: %+v %v", jobs, err)
	}
}

func reopenCleanupCatalog(t *testing.T, cfg *Config) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restart.db")
	if err := cfg.Catalog.BackupTo(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Catalog.Close(); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
	cfg.Catalog = cat
	return path
}

func TestCleanupResumesCommittedTransferAfterRestart(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "local-upload", true: "telegram-library"}[shared], func(t *testing.T) {
			cfg, v, cloud := fixture(t)
			path := filepath.Join(cfg.LocalDirectory, v.FileID)
			if shared {
				cfg.TelegramDirectory = t.TempDir()
				path = moveFixtureToTelegramLibrary(t, &cfg, v, "job.media", "", "")
			}
			interruptAfterMigration(t, cfg)
			if saved, err := cfg.Catalog.GetVideo(context.Background(), v.ID); err != nil || saved.DriveID != "cloud" {
				t.Fatalf("source switch not committed: %+v %v", saved, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("interruption removed local source: %v", err)
			}
			if shared {
				offline := cfg.TelegramDirectory + ".offline"
				if err := os.Rename(cfg.TelegramDirectory, offline); err != nil {
					t.Fatal(err)
				}
				if err := Cleanup(context.Background(), cfg); err == nil {
					t.Fatal("unavailable library was treated as deleted")
				}
				if jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100); err != nil || len(jobs) != 1 {
					t.Fatalf("unavailable library lost cleanup task: %+v %v", jobs, err)
				}
				if err := os.Rename(offline, cfg.TelegramDirectory); err != nil {
					t.Fatal(err)
				}
			}
			reopenCleanupCatalog(t, &cfg)
			for range 2 {
				if err := Run(context.Background(), cfg); err != nil {
					t.Fatal(err)
				}
			}
			if cloud.uploads != 1 {
				t.Fatalf("cleanup uploaded again: %d", cloud.uploads)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cleanup retained source: %v", err)
			}
			if jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100); err != nil || len(jobs) != 0 {
				t.Fatalf("completed cleanup retained: %+v %v", jobs, err)
			}
		})
	}
}

func TestCleanupRetriesDatabaseFailureAfterFileDeletion(t *testing.T) {
	cfg, v, cloud := fixture(t)
	interruptAfterMigration(t, cfg)
	path := reopenCleanupCatalog(t, &cfg)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER reject_cleanup BEFORE DELETE ON telegram_upload_cleanups BEGIN SELECT RAISE(FAIL,'injected cleanup failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(context.Background(), cfg); err == nil {
		t.Fatal("cleanup database failure was hidden")
	}
	if _, err := os.Stat(filepath.Join(cfg.LocalDirectory, v.FileID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source was not deleted before failure: %v", err)
	}
	if jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100); err != nil || len(jobs) != 1 || jobs[0].Attempts != 1 || !strings.Contains(jobs[0].LastError, "injected cleanup failure") {
		t.Fatalf("failure not retained: %+v %v", jobs, err)
	}
	if _, err := db.Exec(`DROP TRIGGER reject_cleanup`); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100); err != nil || len(jobs) != 0 || cloud.uploads != 1 {
		t.Fatalf("cleanup retry did not finish: %+v uploads=%d %v", jobs, cloud.uploads, err)
	}
}

func TestCleanupPreservesReplacedAndReferencedSources(t *testing.T) {
	for _, mode := range []string{"replaced", "referenced", "changed", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			cfg, v, cloud := fixture(t)
			interruptAfterMigration(t, cfg)
			path := filepath.Join(cfg.LocalDirectory, v.FileID)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "replaced", "symlink":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if mode == "symlink" {
					if err := os.Symlink(path+".original", path); err != nil {
						t.Skip(err)
					}
				} else {
					if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
				}
			case "referenced":
				if err := cfg.Catalog.UpsertVideo(context.Background(), &catalog.Video{ID: "new-owner", DriveID: v.DriveID, FileID: v.FileID, Title: "new", Size: v.Size}); err != nil {
					t.Fatal(err)
				}
			case "changed":
				if err := os.Chtimes(path, info.ModTime(), info.ModTime().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if err := Cleanup(context.Background(), cfg); err == nil {
				t.Fatal("changed source was accepted")
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("changed source removed: %v", err)
			}
			if jobs, err := cfg.Catalog.ListTelegramUploadCleanups(context.Background(), "", 100); err != nil || len(jobs) != 1 || jobs[0].Attempts != 1 || jobs[0].LastError == "" || cloud.uploads != 1 {
				t.Fatalf("unsafe cleanup result: %+v uploads=%d %v", jobs, cloud.uploads, err)
			}
		})
	}
}

func TestTransferErrorClassificationAndSecretRedaction(t *testing.T) {
	for _, stage := range []string{"directory", "upload", "verify", "playback"} {
		for _, kind := range []string{"rate-limit", "auth"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				cfg, v, cloud := fixture(t)
				cause := errors.New("provider rejected request")
				var providerErr error = &drives.ProviderError{Kind: drives.ProviderErrorAuth, Err: cause}
				if kind == "rate-limit" {
					providerErr = &drives.RateLimitError{Provider: "test", RetryAfter: 17 * time.Second, Err: cause}
				}
				switch stage {
				case "directory":
					cloud.directoryErr = providerErr
				case "upload":
					cloud.uploadErr = providerErr
				case "verify":
					cloud.statErr = providerErr
				case "playback":
					cloud.streamErr = providerErr
				}
				ctx := context.Background()
				if err := cfg.Catalog.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: 2, MessageID: 2, ChatID: 42, SenderID: 42}, &catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: "other", UniqueID: "other", Size: 5}, "other-job", "other", 100); err != nil {
					t.Fatal(err)
				}
				if err := cfg.Catalog.TransitionRemoteUploadJob(ctx, "other-job", catalog.RemoteUploadQueued, catalog.RemoteUploadSaving); err != nil {
					t.Fatal(err)
				}
				other := &catalog.Video{ID: "zz-video", DriveID: "local-upload", FileID: "other.mp4", FileName: "other.mp4", Title: "other", Size: 5, Ext: "mp4"}
				if err := cfg.Catalog.FinalizeRemoteUpload(ctx, "other-job", other, nil, nil); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfg.LocalDirectory, other.FileID), []byte("other"), 0600); err != nil {
					t.Fatal(err)
				}
				err := Run(ctx, cfg)
				if !errors.Is(err, cause) {
					t.Fatalf("cause discarded: %v", err)
				}
				if kind == "rate-limit" {
					if delay, limited := drives.RateLimitRetryAfter(err); !limited || delay != 17*time.Second {
						t.Fatalf("rate limit discarded: delay=%s limited=%t err=%v", delay, limited, err)
					}
					if stage != "directory" && cloud.uploads != 1 {
						t.Fatalf("sweep continued after rate limit: uploads=%d", cloud.uploads)
					}
				} else {
					var auth *drives.ProviderError
					if !errors.As(err, &auth) || auth.Kind != drives.ProviderErrorAuth {
						t.Fatalf("auth classification discarded: %v", err)
					}
				}
				if saved, err := cfg.Catalog.GetVideo(ctx, v.ID); err != nil || saved.DriveID != v.DriveID {
					t.Fatalf("failed transfer changed source: %+v %v", saved, err)
				}
			})
		}
	}

	t.Run("redacts secrets in error and diagnostic logs", func(t *testing.T) {
		cfg, v, cloud := fixture(t)
		cause := errors.New("HTTP 503 access_token=PRIVATE_TOKEN https://user:PRIVATE_PASSWORD@example.com/upload?token=PRIVATE_QUERY")
		cloud.uploadErr = cause
		var output bytes.Buffer
		rt, err := applog.OpenRuntime(applog.RuntimeConfig{ConsoleWriter: &output, ConsoleFormat: applog.ConsoleFormatJSON, Level: applog.LevelDebug})
		if err != nil {
			t.Fatal(err)
		}
		previous := slog.Default()
		slog.SetDefault(rt.Logger())
		t.Cleanup(func() { slog.SetDefault(previous) })

		err = Run(context.Background(), cfg)
		if !errors.Is(err, cause) || strings.Contains(err.Error(), "PRIVATE_") || strings.Contains(output.String(), "PRIVATE_") {
			t.Fatalf("secrets exposed or cause lost: err=%v logs=%s", err, output.String())
		}
		found := false
		for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
			var entry applog.Record
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}
			if entry.VideoID == v.ID && entry.Stage == "upload" && strings.Contains(entry.Error, "HTTP 503") && strings.Contains(entry.Error, "REDACTED") {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing redacted upload diagnostic: %s", output.String())
		}
	})
}
