package catalog

import (
	"context"
	"database/sql"
	"time"
)

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	Password  string `json:"-"`
	Role      string `json:"role"`
	Banned    bool   `json:"banned"`
	CreatedAt int64  `json:"createdAt"`
}

func (c *Catalog) CreateUser(ctx context.Context, username, hashedPassword, role string) (int64, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := createUser(ctx, tx, username, hashedPassword, role)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (c *Catalog) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	u := &User{}
	err := c.db.QueryRowContext(ctx,
		`SELECT id, username, password, role, banned, created_at FROM users WHERE username = ? COLLATE NOCASE`,
		username).Scan(&u.ID, &u.Username, &u.Password, &u.Role, &u.Banned, &u.CreatedAt)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (c *Catalog) GetUserByID(ctx context.Context, id int64) (*User, error) {
	u := &User{}
	err := c.db.QueryRowContext(ctx,
		`SELECT id, username, password, role, banned, created_at FROM users WHERE id = ?`,
		id).Scan(&u.ID, &u.Username, &u.Password, &u.Role, &u.Banned, &u.CreatedAt)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (c *Catalog) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT id, username, role, banned, created_at FROM users ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.Banned, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListAdmins returns every administrator, including the stored password hash,
// for internal operations that must preserve target-environment credentials.
func (c *Catalog) ListAdmins(ctx context.Context) ([]*User, error) {
	rows, err := c.db.QueryContext(ctx, `
SELECT id, username, password, role, banned, created_at
  FROM users
 WHERE role = 'admin'
 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		if err := rows.Scan(
			&u.ID,
			&u.Username,
			&u.Password,
			&u.Role,
			&u.Banned,
			&u.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (c *Catalog) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count)
	return count, err
}

func (c *Catalog) CountAdmins(ctx context.Context) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin'`).Scan(&count)
	return count, err
}

func (c *Catalog) CountActiveAdmins(ctx context.Context) (int, error) {
	var count int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND banned = 0`).Scan(&count)
	return count, err
}

func (c *Catalog) SetUserBanned(ctx context.Context, id int64, banned bool) error {
	val := 0
	if banned {
		val = 1
	}
	res, err := c.db.ExecContext(ctx,
		`UPDATE users SET banned = ? WHERE id = ?`, val, id)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	c.authEpoch.Add(1)
	return err
}

func (c *Catalog) DeleteUser(ctx context.Context, id int64) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
UPDATE videos
   SET likes = MAX(likes - CASE WHEN r.reaction = 'like' THEN 1 ELSE 0 END, 0),
       dislikes = MAX(dislikes - CASE WHEN r.reaction = 'dislike' THEN 1 ELSE 0 END, 0),
       last_liked_at = CASE
         WHEN r.reaction = 'like' AND likes - 1 <= 0 THEN 0
         ELSE last_liked_at
       END,
       updated_at = ?
  FROM user_video_reactions AS r
 WHERE videos.id = r.video_id
   AND r.user_id = ?
   AND r.reaction != 'none'`, now, id); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM admin_sessions WHERE user_id = ?`,
		`DELETE FROM user_video_reactions WHERE user_id = ?`,
		`DELETE FROM user_video_events WHERE user_id = ?`,
		`DELETE FROM user_video_seen WHERE user_id = ?`,
		`DELETE FROM shorts_feed_sessions WHERE owner_user_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.authEpoch.Add(1)
	c.catalogVersion.Add(1)
	return nil
}

func (c *Catalog) UpdateUserPassword(ctx context.Context, id int64, hashedPassword string) error {
	return c.UpdateUserPasswordWithCheck(ctx, id, hashedPassword, nil)
}

// UpdateUserPasswordWithCheck changes the password and revokes sessions in one
// transaction. Maintenance callers can check filesystem state while the SQLite
// writer reservation prevents a restore from capturing an older password.
func (c *Catalog) UpdateUserPasswordWithCheck(ctx context.Context, id int64, hashedPassword string, check func() error) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE users SET password = ? WHERE id = ?`, hashedPassword, id)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.authEpoch.Add(1)
	return nil
}

type BannedIP struct {
	IP        string `json:"ip"`
	Reason    string `json:"reason"`
	CreatedAt int64  `json:"createdAt"`
}

func (c *Catalog) ListBannedLoginIPs(ctx context.Context) ([]BannedIP, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT ip, reason, created_at FROM banned_login_ips ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BannedIP
	for rows.Next() {
		var item BannedIP
		if err := rows.Scan(&item.IP, &item.Reason, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (c *Catalog) UnbanLoginIP(ctx context.Context, ip string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM banned_login_ips WHERE ip = ?`, ip)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM login_failures WHERE ip = ?`, ip); err != nil {
		return err
	}
	return tx.Commit()
}
