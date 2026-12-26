package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func recordFailedLogin(t *testing.T, c *Catalog, ip string, now time.Time) bool {
	t.Helper()
	banned, err := c.RecordLoginAttempt(context.Background(), ip, false, now, 30*time.Minute, 3)
	if err != nil {
		t.Fatal(err)
	}
	return banned
}

func loginFailureCount(t *testing.T, c *Catalog, ip string) int {
	t.Helper()
	var count int
	if err := c.db.QueryRow(`SELECT COALESCE((SELECT failure_count FROM login_failures WHERE ip = ?), 0)`, ip).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestUsersAndBanCRUD(t *testing.T) {
	t.Parallel()
	c, ctx := openTestCatalog(t)

	id1, err := c.CreateUser(ctx, "user1", "pass1", "user")
	if err != nil || id1 == 0 {
		t.Fatalf("create user1: id=%d err=%v", id1, err)
	}
	id2, err := c.CreateUser(ctx, "user2", "pass2", "admin")
	if err != nil {
		t.Fatal(err)
	}
	u, err := c.GetUserByUsername(ctx, "user1")
	if err != nil || u.Username != "user1" || u.Role != "user" {
		t.Fatalf("get user1 = %+v err=%v", u, err)
	}
	users, err := c.ListUsers(ctx)
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers = %d err=%v", len(users), err)
	}
	admins, err := c.ListAdmins(ctx)
	if err != nil || len(admins) != 1 || admins[0].Username != "user2" || admins[0].Password != "pass2" {
		t.Fatalf("ListAdmins = %#v err=%v", admins, err)
	}
	if err := c.SetUserBanned(ctx, id1, true); err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetUserByID(ctx, id1); err != nil || !got.Banned {
		t.Fatalf("banned user = %+v err=%v", got, err)
	}
	if err := c.BanLoginIP(ctx, "1.2.3.4", "test ban"); err != nil {
		t.Fatal(err)
	}
	if ips, err := c.ListBannedLoginIPs(ctx); err != nil || len(ips) != 1 {
		t.Fatalf("banned IPs = %v err=%v", ips, err)
	}
	if err := c.UnbanLoginIP(ctx, "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	if banned, err := c.IsLoginIPBanned(ctx, "1.2.3.4"); err != nil || banned {
		t.Fatalf("unbanned IP still banned=%v err=%v", banned, err)
	}
	// Mutations on missing users must return sql.ErrNoRows.
	for name, err := range map[string]error{
		"SetUserBanned":      c.SetUserBanned(ctx, id2+404, true),
		"UpdateUserPassword": c.UpdateUserPassword(ctx, id2+404, "hash"),
		"DeleteUser":         c.DeleteUser(ctx, id2+404),
	} {
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s missing user err = %v, want sql.ErrNoRows", name, err)
		}
	}
}

func TestAdminSetupLifecycleAndBackfill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	c := openTestCatalogAt(t, path)

	if required, err := c.AdminSetupRequired(ctx); err != nil || !required {
		t.Fatalf("initial setup required=%v err=%v", required, err)
	}
	if err := c.InitializeAdmin(ctx, "owner", "hashed-password"); err != nil {
		t.Fatal(err)
	}
	u, err := c.GetUserByUsername(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetUserBanned(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	if required, err := c.AdminSetupRequired(ctx); err != nil || required {
		t.Fatalf("banned admin setup required=%v err=%v", required, err)
	}
	if err := c.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()

	c = openTestCatalogAt(t, path)
	if required, err := c.AdminSetupRequired(ctx); err != nil || required {
		t.Fatalf("restarted setup after deleting all users: required=%v err=%v", required, err)
	}
	if err := c.InitializeAdmin(ctx, "replacement", "hash"); !errors.Is(err, ErrAdminAlreadyInitialized) {
		t.Fatalf("reinitialization err=%v, want ErrAdminAlreadyInitialized", err)
	}

	// Pre-migration databases with existing users backfill the setup marker on Open.
	for _, role := range []string{"admin", "user"} {
		t.Run("backfill/"+role, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "legacy.db")
			c1 := openTestCatalogAt(t, p)
			execSQL(t, c1, `INSERT INTO users (username, password, role, banned, created_at) VALUES ('legacy', 'hash', '`+role+`', 1, 0)`)
			_ = c1.Close()
			c2 := openTestCatalogAt(t, p)
			execSQL(t, c2, `DELETE FROM users`)
			if required, err := c2.AdminSetupRequired(ctx); err != nil || required {
				t.Fatalf("backfilled setup required=%v err=%v", required, err)
			}
		})
	}
}

func TestInitializeAdminIsAtomicAndSerialized(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("rolls back on marker failure", func(t *testing.T) {
		c, _ := openTestCatalog(t)
		execSQL(t, c, `CREATE TRIGGER reject_setup_marker BEFORE INSERT ON settings BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		if err := c.InitializeAdmin(ctx, "owner", "hash"); err == nil {
			t.Fatal("setup succeeded despite marker failure")
		}
		if count, err := c.CountUsers(ctx); err != nil || count != 0 {
			t.Fatalf("partial setup users=%d err=%v", count, err)
		}
		if required, err := c.AdminSetupRequired(ctx); err != nil || !required {
			t.Fatalf("failed setup required=%v err=%v", required, err)
		}
		execSQL(t, c, `DROP TRIGGER reject_setup_marker`)
		if err := c.InitializeAdmin(ctx, "owner", "hash"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("concurrent setup creates one account", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "catalog.db")
		first := openTestCatalogAt(t, path)
		second := openTestCatalogAt(t, path)
		start := make(chan struct{})
		results := make(chan error, 2)
		for i, c := range []*Catalog{first, second} {
			go func(c *Catalog, name string) {
				<-start
				results <- c.InitializeAdmin(ctx, name, "hash")
			}(c, []string{"first", "second"}[i])
		}
		close(start)
		successes := 0
		for range 2 {
			if err := <-results; err == nil {
				successes++
			} else if !errors.Is(err, ErrAdminAlreadyInitialized) {
				t.Fatal(err)
			}
		}
		if successes != 1 {
			t.Fatalf("successful setups=%d, want 1", successes)
		}
		if count, err := first.CountUsers(ctx); err != nil || count != 1 {
			t.Fatalf("users=%d err=%v", count, err)
		}
	})
}

func TestPasswordResetRevokesSessionsAtomicallyAndBlocksStaleLogin(t *testing.T) {
	t.Parallel()
	c, ctx := openTestCatalog(t)
	id, err := c.CreateUser(ctx, "owner", "old-hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := c.CreateUser(ctx, "viewer", "other-hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	for token, uid := range map[string]int64{"target-1": id, "target-2": id, "other": otherID} {
		if err := c.CreateSession(ctx, token, time.Hour, uid); err != nil {
			t.Fatal(err)
		}
	}
	if created, err := c.CreateVerifiedUserSession(ctx, "verified-before", expires, id, "old-hash"); err != nil || !created {
		t.Fatalf("verified session before reset: created=%v err=%v", created, err)
	}

	// Failure during session revocation must roll back the password update.
	execSQL(t, c, `CREATE TRIGGER reject_session_delete BEFORE DELETE ON admin_sessions BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if err := c.UpdateUserPassword(ctx, id, "rolled-back"); err == nil {
		t.Fatal("reset succeeded despite failed revocation")
	}
	if u, _ := c.GetUserByID(ctx, id); u.Password != "old-hash" {
		t.Fatalf("failed reset changed password to %q", u.Password)
	}
	execSQL(t, c, `DROP TRIGGER reject_session_delete`)

	// Check callback executes inside writer reservation and aborts password update on error.
	var dbPath string
	if err := c.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	otherConn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer otherConn.Close()
	denied := errors.New("maintenance denied")
	if err := c.UpdateUserPasswordWithCheck(ctx, id, "denied-hash", func() error {
		if _, err := otherConn.Exec(`UPDATE users SET password = 'race' WHERE id = ?`, id); err == nil {
			t.Error("check ran without writer reservation")
		}
		return denied
	}); !errors.Is(err, denied) {
		t.Fatalf("check err = %v, want %v", err, denied)
	}

	// Successful password reset revokes only target user sessions and invalidates old hash.
	if err := c.UpdateUserPassword(ctx, id, "new-hash"); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"target-1", "target-2", "verified-before", "other"} {
		valid, _, err := c.ValidateSession(ctx, token)
		if err != nil || valid != (token == "other") {
			t.Fatalf("token=%s valid=%v err=%v", token, valid, err)
		}
	}
	if created, err := c.CreateVerifiedUserSession(ctx, "stale-login", expires, id, "old-hash"); err != nil || created {
		t.Fatalf("stale-hash session created=%v err=%v", created, err)
	}
	if created, err := c.CreateVerifiedUserSession(ctx, "new-login", expires, id, "new-hash"); err != nil || !created {
		t.Fatalf("new-hash session created=%v err=%v", created, err)
	}
	if err := c.SetUserBanned(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if created, err := c.CreateVerifiedUserSession(ctx, "banned-login", expires, id, "new-hash"); err != nil || created {
		t.Fatalf("banned session created=%v err=%v", created, err)
	}
}

func TestLoginProtectionWindowBanUnbanAndReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	first := openTestCatalogAt(t, path)
	second := openTestCatalogAt(t, path)

	// Shared failure counter persists across pools and reopen.
	const ip = "203.0.113.10"
	now := time.Unix(1700000000, 0)
	if recordFailedLogin(t, first, ip, now) || recordFailedLogin(t, second, ip, now) || !recordFailedLogin(t, first, ip, now) {
		t.Fatal("expected ban on 3rd shared failure")
	}
	_ = second.Close()
	reopened := openTestCatalogAt(t, path)
	if banned, err := reopened.IsLoginIPBanned(ctx, ip); err != nil || !banned || loginFailureCount(t, reopened, ip) != 3 {
		t.Fatalf("reopen lost ban/count: banned=%v count=%d err=%v", banned, loginFailureCount(t, reopened, ip), err)
	}
	// Unban clears failures so next failure does not immediately re-ban.
	if err := reopened.UnbanLoginIP(ctx, ip); err != nil {
		t.Fatal(err)
	}
	if loginFailureCount(t, reopened, ip) != 0 || recordFailedLogin(t, reopened, ip, now) {
		t.Fatal("unban did not reset failure count")
	}

	// Failure window boundary: inclusive at 30m, reset past 30m.
	for _, elapsed := range []time.Duration{30 * time.Minute, 30*time.Minute + time.Millisecond} {
		c, _ := openTestCatalog(t)
		recordFailedLogin(t, c, "203.0.113.11", now)
		recordFailedLogin(t, c, "203.0.113.11", now)
		banned := recordFailedLogin(t, c, "203.0.113.11", now.Add(elapsed))
		if want := elapsed == 30*time.Minute; banned != want {
			t.Fatalf("elapsed=%s banned=%v, want %v", elapsed, banned, want)
		}
	}

	// Successful login clears only unbanned IP failures and cannot bypass an active ban.
	c, _ := openTestCatalog(t)
	recordFailedLogin(t, c, "203.0.113.12", now)
	recordFailedLogin(t, c, "203.0.113.13", now)
	if banned, err := c.RecordLoginAttempt(ctx, "203.0.113.12", true, now, 30*time.Minute, 3); err != nil || banned {
		t.Fatalf("successful login banned=%v err=%v", banned, err)
	}
	if loginFailureCount(t, c, "203.0.113.12") != 0 || loginFailureCount(t, c, "203.0.113.13") != 1 {
		t.Fatal("successful login cleared wrong failures")
	}
	if err := c.BanLoginIP(ctx, "203.0.113.13", "ban"); err != nil {
		t.Fatal(err)
	}
	if banned, err := c.RecordLoginAttempt(ctx, "203.0.113.13", true, now, 30*time.Minute, 3); err != nil || !banned || loginFailureCount(t, c, "203.0.113.13") != 1 {
		t.Fatalf("successful login bypassed ban or cleared failures: banned=%v err=%v", banned, err)
	}

	// ResetLoginProtection clears all bans/failures while preserving users, sessions, and setup marker.
	uid, err := c.CreateUser(ctx, "owner", "pw", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CreateSession(ctx, "keep-session", time.Hour, uid); err != nil {
		t.Fatal(err)
	}
	if err := c.ResetLoginProtection(ctx); err != nil {
		t.Fatal(err)
	}
	if ips, err := c.ListBannedLoginIPs(ctx); err != nil || len(ips) != 0 {
		t.Fatalf("remaining bans=%v err=%v", ips, err)
	}
	if valid, gotUID, err := c.ValidateSession(ctx, "keep-session"); err != nil || !valid || gotUID != uid {
		t.Fatalf("reset lost session: valid=%v uid=%d err=%v", valid, gotUID, err)
	}
}

func TestLoginFailureBanAndResetAreAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("failure and ban commit together", func(t *testing.T) {
		c, _ := openTestCatalog(t)
		const ip = "203.0.113.15"
		now := time.Now()
		recordFailedLogin(t, c, ip, now)
		recordFailedLogin(t, c, ip, now)
		execSQL(t, c, `CREATE TRIGGER reject_ban BEFORE INSERT ON banned_login_ips BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		if _, err := c.RecordLoginAttempt(ctx, ip, false, now, 30*time.Minute, 3); err == nil {
			t.Fatal("expected ban failure")
		}
		if loginFailureCount(t, c, ip) != 2 {
			t.Fatalf("failed tx changed count to %d", loginFailureCount(t, c, ip))
		}
		if banned, _ := c.IsLoginIPBanned(ctx, ip); banned {
			t.Fatal("failed tx banned IP")
		}
	})

	for _, op := range []string{"reset", "unban"} {
		t.Run(op+" rolls back on failure", func(t *testing.T) {
			c, _ := openTestCatalog(t)
			const ip = "203.0.113.16"
			for range 3 {
				recordFailedLogin(t, c, ip, time.Now())
			}
			execSQL(t, c, `CREATE TRIGGER reject_clear BEFORE DELETE ON login_failures BEGIN SELECT RAISE(ABORT, 'injected'); END`)
			var err error
			if op == "reset" {
				err = c.ResetLoginProtection(ctx)
			} else {
				err = c.UnbanLoginIP(ctx, ip)
			}
			if err == nil {
				t.Fatalf("%s should fail", op)
			}
			if banned, _ := c.IsLoginIPBanned(ctx, ip); !banned || loginFailureCount(t, c, ip) != 3 {
				t.Fatalf("failed %s partially cleared state", op)
			}
		})
	}
}

func TestConcurrentLoginFailuresAndCancellation(t *testing.T) {
	t.Parallel()
	c, ctx := openTestCatalog(t)
	now := time.Now()

	// Canceled context must not mutate login failure state.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.RecordLoginAttempt(canceled, "203.0.113.21", false, now, 30*time.Minute, 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err=%v", err)
	}
	if loginFailureCount(t, c, "203.0.113.21") != 0 {
		t.Fatal("canceled attempt incremented failure count")
	}

	// Concurrent failures are counted accurately without lost updates.
	const attempts = 12
	const ip = "203.0.113.20"
	start := make(chan struct{})
	results := make(chan error, attempts)
	for range attempts {
		go func() {
			<-start
			_, err := c.RecordLoginAttempt(ctx, ip, false, now, 30*time.Minute, attempts)
			results <- err
		}()
	}
	close(start)
	for range attempts {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if count := loginFailureCount(t, c, ip); count != attempts {
		t.Fatalf("count=%d, want %d", count, attempts)
	}
	if banned, err := c.IsLoginIPBanned(ctx, ip); err != nil || !banned {
		t.Fatalf("banned=%v err=%v", banned, err)
	}
	// Further attempts after ban must not inflate count.
	if _, err := c.RecordLoginAttempt(ctx, ip, false, now, 30*time.Minute, attempts); err != nil {
		t.Fatal(err)
	}
	if count := loginFailureCount(t, c, ip); count != attempts {
		t.Fatalf("banned request changed count to %d", count)
	}
}
