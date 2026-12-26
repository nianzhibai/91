package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

type resetPasswordFixture struct {
	root, configPath, dbPath string
	cat                      *catalog.Catalog
	id, otherID              int64
	originalHash             string
}

func newResetPasswordFixture(t *testing.T) resetPasswordFixture {
	t.Helper()
	root := t.TempDir()
	dbPath := filepath.Join(root, "91.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	hash, err := auth.HashPassword("old-password")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := cat.CreateUser(ctx, "test_owner", hash, "admin")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := cat.CreateUser(ctx, "test_viewer", hash, "user")
	if err != nil {
		t.Fatal(err)
	}
	for token, userID := range map[string]int64{"target-session": id, "other-session": otherID} {
		if err := cat.CreateSession(ctx, token, time.Hour, userID); err != nil {
			t.Fatal(err)
		}
	}
	if err := cat.BanLoginIP(ctx, "203.0.113.90", "preserved ban"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.RecordLoginAttempt(ctx, "203.0.113.91", false, time.Now(), 30*time.Minute, 3); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "custom-config.yaml")
	data, _ := yaml.Marshal(map[string]any{
		"server":  map[string]any{"listen": "127.0.0.1:0"},
		"storage": map[string]any{"data_dir": root},
	})
	writeTestFile(t, configPath, string(data))
	return resetPasswordFixture{root, configPath, dbPath, cat, id, otherID, hash}
}

func resetPasswordFromOutput(t *testing.T, output string) string {
	t.Helper()
	_, remainder, found := strings.Cut(output, "New password: ")
	if !found {
		t.Fatal("successful reset did not display a password")
	}
	password, _, _ := strings.Cut(remainder, "\n")
	if len(password) != 12 {
		t.Fatalf("generated length=%d", len(password))
	}
	var upper, lower, digit bool
	for _, ch := range password {
		switch {
		case ch >= 'A' && ch <= 'Z':
			upper = true
		case ch >= 'a' && ch <= 'z':
			lower = true
		case ch >= '0' && ch <= '9':
			digit = true
		default:
			t.Fatal("generated password contains a forbidden character")
		}
	}
	if !upper || !lower || !digit || strings.Count(output, password) != 1 {
		t.Fatal("password classes or display count incorrect")
	}
	return password
}

func TestResetPasswordCommandWorksOnlineAndPreservesProtection(t *testing.T) {
	ctx := context.Background()
	for _, interactive := range []bool{false, true} {
		t.Run(fmt.Sprintf("interactive=%v", interactive), func(t *testing.T) {
			f := newResetPasswordFixture(t)
			t.Setenv("VIDEO_CONFIG", f.configPath)
			before, _ := os.ReadFile(f.configPath)
			args := []string{"--user-id", strconv.FormatInt(f.id, 10)}
			if interactive {
				args = nil
			}
			var output, errOut bytes.Buffer
			if err := runResetPasswordCommand(args, strings.NewReader(fmt.Sprintf("%d\n", f.id)), &output, &errOut); err != nil {
				t.Fatal(err)
			}
			password := resetPasswordFromOutput(t, output.String())
			if errOut.Len() != 0 {
				t.Fatal("password reset wrote to stderr")
			}
			user, err := f.cat.GetUserByID(ctx, f.id)
			if err != nil || bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password)) != nil || user.Username != "test_owner" || user.Role != "admin" || user.Banned {
				t.Fatalf("updated user = %+v err=%v", user, err)
			}
			if other, err := f.cat.GetUserByID(ctx, f.otherID); err != nil || other.Password != f.originalHash {
				t.Fatal("other user's password changed")
			}
			for _, token := range []string{"target-session", "other-session"} {
				if valid, _, err := f.cat.ValidateSession(ctx, token); err != nil || valid != (token == "other-session") {
					t.Fatalf("token=%s valid=%v err=%v", token, valid, err)
				}
			}
			if banned, err := f.cat.IsLoginIPBanned(ctx, "203.0.113.90"); err != nil || !banned {
				t.Fatal("reset cleared IP ban")
			}
			for i := range 2 {
				if banned, err := f.cat.RecordLoginAttempt(ctx, "203.0.113.91", false, time.Now(), 30*time.Minute, 3); err != nil || banned != (i == 1) {
					t.Fatalf("failure counters changed: banned=%v err=%v", banned, err)
				}
			}
			if after, _ := os.ReadFile(f.configPath); !bytes.Equal(before, after) {
				t.Fatal("reset rewrote configuration")
			}
			assertPathExists(t, filepath.Join(f.root, "previews"), false)

			a := &auth.Authenticator{Catalog: f.cat}
			req := httptest.NewRequest("POST", "/api/auth/login", nil)
			if role, err := a.UserLogin(httptest.NewRecorder(), req, user.Username, password); err != nil || role != "admin" {
				t.Fatalf("new-password login role=%q err=%v", role, err)
			}
			if role, err := a.UserLogin(httptest.NewRecorder(), req, user.Username, "old-password"); err != nil || role != "" {
				t.Fatalf("old-password login role=%q err=%v", role, err)
			}
		})
	}

	t.Run("does not unban account", func(t *testing.T) {
		f := newResetPasswordFixture(t)
		if err := f.cat.SetUserBanned(ctx, f.id, true); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runResetPasswordCommand([]string{"--config", f.configPath, "--user-id", strconv.FormatInt(f.id, 10)}, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if u, err := f.cat.GetUserByID(ctx, f.id); err != nil || !u.Banned {
			t.Fatal("password reset unbanned account")
		}
	})
}

func TestResetPasswordCommandRejectsInvalidInputWithoutChanges(t *testing.T) {
	f := newResetPasswordFixture(t)
	t.Setenv("VIDEO_CONFIG", f.configPath)
	for _, args := range [][]string{{"--user-id", "0"}, {"--user-id", "-1"}, {"--user-id", ""}, {"--user-id", "invalid"}, {"--user-id", "9999"}, {"--password", "custom-secret"}, {"custom-secret"}, nil} {
		var out, errOut bytes.Buffer
		if err := runResetPasswordCommand(args, strings.NewReader(""), &out, &errOut); err == nil {
			t.Fatalf("accepted arguments %v", args)
		}
		if strings.Contains(out.String(), "New password:") || strings.Contains(errOut.String(), "custom-secret") {
			t.Fatal("failed command leaked password")
		}
	}
	if u, err := f.cat.GetUserByID(context.Background(), f.id); err != nil || u.Password != f.originalHash {
		t.Fatal("invalid input changed password")
	}
}

func TestResetPasswordCommandRefusesMissingOrLegacyDatabase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfgPath := filepath.Join(root, "missing-config.yaml")
	if err := runResetPasswordCommand([]string{"--config", cfgPath}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("accepted missing config")
	}
	assertPathExists(t, cfgPath, false)

	data, _ := yaml.Marshal(map[string]any{"storage": map[string]string{"data_dir": root}})
	writeTestFile(t, cfgPath, string(data))
	if err := runResetPasswordCommand([]string{"--config", cfgPath}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("accepted missing database")
	}
	assertPathExists(t, filepath.Join(root, "91.db"), false)

	f := newResetPasswordFixture(t)
	if err := f.cat.Close(); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(f.root, "video-site.db")
	if err := os.Rename(f.dbPath, legacy); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(legacy)
	if err := runResetPasswordCommand([]string{"--config", f.configPath, "--user-id", strconv.FormatInt(f.id, 10)}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("accepted legacy unmigrated database")
	}
	if after, _ := os.ReadFile(legacy); !bytes.Equal(before, after) {
		t.Fatal("reset modified legacy database")
	}
	assertPathExists(t, f.dbPath, false)
}

type resetOutputFailure struct{}

func (resetOutputFailure) Write([]byte) (int, error) { return 0, errors.New("output closed") }

func TestResetPasswordCommandAtomicityAndOutputFailure(t *testing.T) {
	t.Parallel()
	t.Run("hides password on tx abort", func(t *testing.T) {
		f := newResetPasswordFixture(t)
		db, err := sql.Open("sqlite", f.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, execErr := db.Exec(`CREATE TRIGGER reject_delete BEFORE DELETE ON admin_sessions BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
		_ = db.Close()
		if execErr != nil {
			t.Fatal(execErr)
		}
		var out bytes.Buffer
		if err := runResetPasswordCommand([]string{"--config", f.configPath, "--user-id", strconv.FormatInt(f.id, 10)}, strings.NewReader(""), &out, io.Discard); err == nil || out.Len() != 0 {
			t.Fatalf("err=%v output=%q", err, out.String())
		}
		if u, err := f.cat.GetUserByID(context.Background(), f.id); err != nil || u.Password != f.originalHash {
			t.Fatal("aborted reset changed password")
		}
	})

	t.Run("reports committed state on output failure", func(t *testing.T) {
		f := newResetPasswordFixture(t)
		err := runResetPasswordCommand([]string{"--config", f.configPath, "--user-id", strconv.FormatInt(f.id, 10)}, strings.NewReader(""), resetOutputFailure{}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "committed") {
			t.Fatalf("error = %v", err)
		}
		if u, err := f.cat.GetUserByID(context.Background(), f.id); err != nil || u.Password == f.originalHash {
			t.Fatal("output failure did not match committed DB state")
		}
	})
}

type resetSelectionReader struct {
	beforeRead func()
	reader     io.Reader
}

func (r *resetSelectionReader) Read(p []byte) (int, error) {
	if r.beforeRead != nil {
		r.beforeRead()
		r.beforeRead = nil
	}
	return r.reader.Read(p)
}

func TestResetPasswordCommandRestoreAndReplacementGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("rechecks pending restore after selection with separate db_dir", func(t *testing.T) {
		f := newResetPasswordFixture(t)
		dataDir := t.TempDir()
		data, _ := yaml.Marshal(map[string]any{"storage": map[string]string{"data_dir": dataDir, "db_dir": filepath.Dir(f.dbPath)}})
		writeTestFile(t, f.configPath, string(data))
		input := &resetSelectionReader{
			reader:     strings.NewReader(fmt.Sprintf("%d\n", f.id)),
			beforeRead: func() { writeTestFile(t, backup.PendingMarkerPath(dataDir), "{}") },
		}
		var out bytes.Buffer
		if err := runResetPasswordCommand([]string{"--config", f.configPath}, input, &out, io.Discard); err == nil || strings.Contains(out.String(), "New password:") {
			t.Fatalf("accepted pending restore: err=%v out=%q", err, out.String())
		}
		if u, err := f.cat.GetUserByID(ctx, f.id); err != nil || u.Password != f.originalHash {
			t.Fatal("pending restore changed password")
		}
	})

	t.Run("rejects replaced database file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows holds open SQLite handles")
		}
		f := newResetPasswordFixture(t)
		if err := f.cat.Close(); err != nil {
			t.Fatal(err)
		}
		input := &resetSelectionReader{
			reader: strings.NewReader(fmt.Sprintf("%d\n", f.id)),
			beforeRead: func() {
				orig, err := os.ReadFile(f.dbPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(f.dbPath, f.dbPath+".previous"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.dbPath, orig, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		}
		var out bytes.Buffer
		if err := runResetPasswordCommand([]string{"--config", f.configPath}, input, &out, io.Discard); err == nil || strings.Contains(out.String(), "New password:") {
			t.Fatalf("accepted replaced DB: err=%v out=%q", err, out.String())
		}
		current, err := catalog.OpenExisting(ctx, f.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer current.Close()
		if u, err := current.GetUserByID(ctx, f.id); err != nil || u.Password != f.originalHash {
			t.Fatal("reset modified replacement database")
		}
	})

	t.Run("fails while restore write barrier is held", func(t *testing.T) {
		f := newResetPasswordFixture(t)
		barrier, err := f.cat.BeginWriteBarrier(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer barrier.Close()
		var out bytes.Buffer
		if err := runResetPasswordCommand([]string{"--config", f.configPath, "--user-id", strconv.FormatInt(f.id, 10)}, strings.NewReader(""), &out, io.Discard); err == nil || out.Len() != 0 {
			t.Fatalf("reset succeeded under write barrier: err=%v out=%d", err, out.Len())
		}
		if u, err := f.cat.GetUserByID(ctx, f.id); err != nil || u.Password != f.originalHash {
			t.Fatal("write barrier did not protect password")
		}
	})
}
