package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteWriteTransactionsReserveWriterBeforeReading(t *testing.T) {
	t.Parallel()
	for _, commit := range []bool{true, false} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "catalog.db")
			cat := openTestCatalogAt(t, path)
			seedTestVideos(t, cat, &Video{ID: "video", Title: "original", FileName: "video.mp4"})

			other, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()

			writer, err := cat.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			var title string
			if err := writer.QueryRowContext(ctx, `SELECT title FROM videos WHERE id = 'video'`).Scan(&title); err != nil {
				t.Fatal(err)
			}
			if _, err := other.ExecContext(ctx, `UPDATE videos SET title = 'competing' WHERE id = 'video'`); err == nil {
				t.Fatal("another writer committed after the transaction read its snapshot")
			} else {
				var sqliteErr *sqlite.Error
				if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_BUSY {
					t.Fatalf("competing write error = %v, want SQLITE_BUSY", err)
				}
			}

			// Read-only transactions must retain WAL snapshot reads while the writer runs.
			reader, err := cat.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatalf("begin concurrent reader: %v", err)
			}
			defer reader.Rollback()
			if err := reader.QueryRowContext(ctx, `SELECT title FROM videos WHERE id = 'video'`).Scan(&title); err != nil || title != "original" {
				t.Fatalf("read before write: title=%q err=%v", title, err)
			}
			if _, err := writer.ExecContext(ctx, `UPDATE videos SET title = 'updated' WHERE id = 'video'`); err != nil {
				t.Fatalf("write after reading: %v", err)
			}
			want := "original"
			if commit {
				err = writer.Commit()
				want = "updated"
			} else {
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatalf("finish writer: %v", err)
			}
			if err := reader.QueryRowContext(ctx, `SELECT title FROM videos WHERE id = 'video'`).Scan(&title); err != nil || title != "original" {
				t.Fatalf("read snapshot after write: title=%q err=%v", title, err)
			}
			if err := other.QueryRowContext(ctx, `SELECT title FROM videos WHERE id = 'video'`).Scan(&title); err != nil || title != want {
				t.Fatalf("read committed state: title=%q err=%v, want %q", title, err, want)
			}
			if _, err := other.ExecContext(ctx, `UPDATE videos SET title = 'next writer' WHERE id = 'video'`); err != nil {
				t.Fatalf("writer reservation was not released: %v", err)
			}
		})
	}
}

func TestReplaceAutoVideoTagsConcurrencyCancellationAndManualLock(t *testing.T) {
	t.Parallel()
	t.Run("waits for concurrent writer", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		seedTestVideos(t, cat, &Video{ID: "video", Title: "ordinary", FileName: "video.mp4"})
		for _, label := range []string{"old-auto", "new-auto"} {
			if _, err := cat.EnsureTag(ctx, label, "user"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := cat.ReplaceAutoVideoTags(ctx, "video", []TagAssignment{{Label: "old-auto", Source: "auto"}}); err != nil {
			t.Fatal(err)
		}
		barrier, err := cat.BeginWriteBarrier(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer barrier.Close()

		type outcome struct {
			changed bool
			err     error
		}
		finished := make(chan outcome, 1)
		go func() {
			changed, err := cat.ReplaceAutoVideoTags(ctx, "video", []TagAssignment{{Label: "new-auto", Source: "auto", Evidence: "title"}})
			finished <- outcome{changed, err}
		}()

		select {
		case res := <-finished:
			t.Fatalf("tag replacement finished while writer lock held: %+v", res)
		case <-time.After(100 * time.Millisecond):
		}
		if v := loadStoredVideo(t, cat, "video"); !slices.Equal(v.Tags, []string{"old-auto"}) {
			t.Fatalf("read during pending tag write: %+v", v.Tags)
		}
		if err := barrier.Close(); err != nil {
			t.Fatal(err)
		}
		if res := <-finished; res.err != nil || !res.changed {
			t.Fatalf("after barrier release: %+v", res)
		}
		if v := loadStoredVideo(t, cat, "video"); !slices.Equal(v.Tags, []string{"new-auto"}) {
			t.Fatalf("tags after replacement: %+v", v.Tags)
		}
	})

	t.Run("cancellation releases connection", func(t *testing.T) {
		cat, ctx := openTestCatalog(t)
		seedTestVideos(t, cat, &Video{ID: "video", Title: "ordinary", FileName: "video.mp4"})
		if _, err := cat.EnsureTag(ctx, "new-auto", "user"); err != nil {
			t.Fatal(err)
		}
		cat.db.SetMaxOpenConns(2)
		barrier, err := cat.BeginWriteBarrier(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer barrier.Close()

		waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		assignments := []TagAssignment{{Label: "new-auto", Source: "auto"}}
		if changed, err := cat.ReplaceAutoVideoTags(waitCtx, "video", assignments); err == nil || changed || !errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("canceled replacement: changed=%t err=%v ctx=%v", changed, err, waitCtx.Err())
		}
		if err := barrier.Close(); err != nil {
			t.Fatal(err)
		}
		if v := loadStoredVideo(t, cat, "video"); len(v.Tags) != 0 {
			t.Fatalf("canceled replacement changed tags: %+v", v.Tags)
		}
		if changed, err := cat.ReplaceAutoVideoTags(ctx, "video", assignments); err != nil || !changed {
			t.Fatalf("replacement after cancellation: changed=%t err=%v", changed, err)
		}
	})

	t.Run("checks manual lock inside transaction", func(t *testing.T) {
		cat, ctx := openTestCatalog(t)
		seedTestVideos(t, cat, &Video{ID: "video", Title: "ordinary", FileName: "video.mp4"})
		if _, err := cat.EnsureTag(ctx, "new-auto", "user"); err != nil {
			t.Fatal(err)
		}
		tx, err := cat.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE videos SET tags_manual = 1 WHERE id = 'video'`); err != nil {
			t.Fatal(err)
		}
		if changed, err := replaceAutoVideoTagsTx(ctx, tx, "video", []TagAssignment{{Label: "new-auto", Source: "auto"}}); err != nil || changed {
			t.Fatalf("replacement ignored tx manual lock: changed=%t err=%v", changed, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM video_tags WHERE video_id = 'video'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("manual video gained automatic assignments: count=%d err=%v", count, err)
		}
	})
}

func TestCanceledSQLiteQueryAndPoolHealth(t *testing.T) {
	t.Parallel()
	cat, _ := openTestCatalog(t)
	cat.db.SetMaxOpenConns(1)
	cat.db.SetMaxIdleConns(1)

	type poolHealthConn interface {
		driver.SessionResetter
		driver.Validator
	}
	conn, err := cat.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Raw(func(raw any) error {
		h, ok := raw.(poolHealthConn)
		if !ok || !h.IsValid() {
			return errors.New("sqlite conn missing valid pool health checks")
		}
		return nil
	}); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	_ = conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(5*time.Millisecond, cancel)
	var sum int64
	err = cat.db.QueryRowContext(ctx, `
WITH RECURSIVE numbers(n) AS (
  VALUES(0)
  UNION ALL
  SELECT n + 1 FROM numbers WHERE n < 100000000
)
SELECT sum(n) FROM numbers`).Scan(&sum)
	timer.Stop()
	cancel()
	if err == nil {
		t.Fatal("long-running query completed before cancellation")
	}

	var got int
	if err := cat.db.QueryRowContext(context.Background(), `SELECT 1`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("query after cancellation = %d, err=%v", got, err)
	}
}

func TestOpenExistingAndSiblingDatabaseIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Opening a new catalog path must never touch or rename a sibling database.
	dir := t.TempDir()
	legacy := filepath.Join(dir, "video-site.db")
	old := openTestCatalogAt(t, legacy)
	if _, err := old.CreateUser(ctx, "existing-owner", "hash", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	fresh := openTestCatalogAt(t, filepath.Join(dir, "91.db"))
	if _, err := fresh.GetUserByUsername(ctx, "existing-owner"); err == nil {
		t.Fatal("opened sibling database instead of requested file")
	}
	if after, err := os.ReadFile(legacy); err != nil || string(after) != string(before) {
		t.Fatalf("opening another database changed sibling: %v", err)
	}

	// OpenExisting rejects missing paths without creating them.
	missing := filepath.Join(t.TempDir(), "missing.db")
	if c, err := OpenExisting(ctx, missing); err == nil {
		_ = c.Close()
		t.Fatal("opened missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing database was created: %v", err)
	}

	// OpenExisting handles special characters in paths and skips schema migration.
	special := filepath.Join(t.TempDir(), "accounts #100% & 数据.db")
	raw, err := sql.Open("sqlite", special)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE existing_only (value TEXT); INSERT INTO existing_only VALUES ('original')`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_ = raw.Close()

	c, err := OpenExisting(ctx, special)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var tableCount int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tableCount); err != nil || tableCount != 1 {
		t.Fatalf("OpenExisting created tables: count=%d err=%v", tableCount, err)
	}
	if _, err := c.ListUsers(ctx); err == nil {
		t.Fatal("OpenExisting silently created users table")
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE existing_only SET value = 'updated'`); err != nil {
		t.Fatal(err)
	}
	var val string
	if err := c.db.QueryRowContext(ctx, `SELECT value FROM existing_only`).Scan(&val); err != nil || val != "updated" {
		t.Fatalf("value=%q err=%v, want updated", val, err)
	}
}
