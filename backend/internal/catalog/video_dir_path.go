package catalog

import (
	"context"
	"strings"
)

// videos.dir_path is the "/"-joined chain of directories between the drive's
// scan root and the video, stored so keyword search can match folder names
// without decoding JSON per row. The scan root itself is excluded: every video
// on the drive lives under it, so its name says nothing about any one video and
// would make a search for it match the whole library.
//
// Directory names reach videos through scans, patches, drive migrations and
// backup restores, so SQLite triggers derive the column on every write instead
// of each writer maintaining it. Scanned rows carry ancestor_dir_names, whose
// first entry is the scan root. Rows without that chain (scanned before it was
// recorded, or Telegram library files) fall back to dir_name unless the video
// sits directly in the drive root, where dir_name names the root.
func videoDirPathSQL(row string) string {
	chain := `CASE WHEN json_valid(` + row + `.ancestor_dir_names) THEN ` + row + `.ancestor_dir_names ELSE '[]' END`
	return `CASE
	WHEN json_array_length(` + chain + `) > 0 THEN COALESCE((
		SELECT group_concat(value, '/' ORDER BY key)
		  FROM json_each(` + chain + `)
		 WHERE key > 0 AND type = 'text' AND value != ''
	), '')
	WHEN ` + row + `.parent_id IN (SELECT root_id FROM drives WHERE drives.id = ` + row + `.drive_id)
	  OR (` + row + `.drive_id = '` + TelegramLocalDriveID + `' AND ` + row + `.parent_id = '` + TelegramLibraryRootID + `') THEN ''
	ELSE COALESCE(` + row + `.dir_name, '')
END`
}

// videoPathSQL is the searchable full path: directory chain plus file name.
const videoPathSQL = `CASE WHEN videos.dir_path = '' THEN COALESCE(videos.file_name, '')
	ELSE videos.dir_path || '/' || COALESCE(videos.file_name, '') END`

// addVideoDirPathColumn runs before any videos table rebuild, which copies
// dir_path along with the other current columns.
func (c *Catalog) addVideoDirPathColumn(ctx context.Context) error {
	added, err := c.addColumnIfMissingReportNew(ctx, "videos", "dir_path", "TEXT NOT NULL DEFAULT ''")
	if err != nil || !added {
		return err
	}
	_, err = c.db.ExecContext(ctx, `UPDATE videos SET dir_path = `+videoDirPathSQL("videos"))
	return err
}

// ensureVideoDirPathTriggers creates or updates the dir_path triggers only
// when their definition differs from sqlite_master, avoiding DDL writes on
// every startup while keeping older/rebuilt schemas current.
func (c *Catalog) ensureVideoDirPathTriggers(ctx context.Context) error {
	dirExpr := videoDirPathSQL("NEW")
	sync := `UPDATE videos SET dir_path = ` + dirExpr + ` WHERE id = NEW.id AND dir_path != ` + dirExpr + `;`
	insertSQL := `CREATE TRIGGER sync_video_dir_path_on_insert AFTER INSERT ON videos WHEN NEW.dir_path = '' AND (COALESCE(NEW.ancestor_dir_names, '') != '' OR COALESCE(NEW.dir_name, '') != '') BEGIN ` + sync + ` END`
	updateSQL := `CREATE TRIGGER sync_video_dir_path_on_update AFTER UPDATE OF ancestor_dir_names, dir_name, parent_id, drive_id ON videos BEGIN ` + sync + ` END`

	existing := map[string]string{}
	rows, err := c.db.QueryContext(ctx, `SELECT name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'trigger' AND name IN ('sync_video_dir_path_on_insert', 'sync_video_dir_path_on_update')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			return err
		}
		existing[name] = def
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	_ = rows.Close()

	if existing["sync_video_dir_path_on_insert"] == insertSQL && existing["sync_video_dir_path_on_update"] == updateSQL {
		return nil
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`DROP TRIGGER IF EXISTS sync_video_dir_path_on_insert`,
		`DROP TRIGGER IF EXISTS sync_video_dir_path_on_update`,
		insertSQL,
		updateSQL,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// computeVideoDirPath derives videos.dir_path in Go for rows with a stored
// ancestor_dir_names chain so normal UpsertVideo inserts avoid firing a
// post-insert UPDATE trigger. Returns ("", false) when the fallback depends on
// drives.root_id so the SQLite trigger derives it authoritatively.
func computeVideoDirPath(v *Video) (string, bool) {
	if len(v.AncestorDirNames) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, seg := range v.AncestorDirNames[1:] {
		if seg == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('/')
		}
		b.WriteString(seg)
	}
	return b.String(), true
}
