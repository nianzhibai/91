package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestSeedVideosRegistersAndPurgesOnlyItsExactRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for index, id := range []string{"template", "load_test-real"} {
		if err := cat.UpsertVideo(context.Background(), &catalog.Video{
			ID: id, DriveID: "drive", FileID: "file-" + id,
			FileName: id + ".mp4", Title: id, Size: int64(100 + index*100),
			PublishedAt: now, CreatedAt: now.Add(time.Duration(index) * time.Second), UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}

	seeded, err := seedVideos(dbPath, 3, "load_test", false)
	if err != nil || seeded.inserted != 3 || seeded.total != 5 || seeded.listable != 5 {
		t.Fatalf("seed result = %#v, err=%v", seeded, err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var pendingSeedRows int
	if err := db.QueryRow(`
SELECT COUNT(*) FROM videos
 WHERE id IN (SELECT video_id FROM dev_seed_video_rows WHERE namespace = 'load_test')
   AND COALESCE(fingerprint_status, 'pending') = 'pending'`).Scan(&pendingSeedRows); err != nil || pendingSeedRows != 0 {
		t.Fatalf("pending seed fingerprints = %d, err=%v", pendingSeedRows, err)
	}

	purged, err := seedVideos(dbPath, 0, "load_test", true)
	if err != nil || purged.purged != 3 || purged.total != 2 || purged.listable != 2 {
		t.Fatalf("purge result = %#v, err=%v", purged, err)
	}

	var realRows, registryRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM videos WHERE id = 'load_test-real'`).Scan(&realRows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM dev_seed_video_rows WHERE namespace = 'load_test'`).Scan(&registryRows); err != nil {
		t.Fatal(err)
	}
	if realRows != 1 || registryRows != 0 {
		t.Fatalf("real rows = %d, registry rows = %d", realRows, registryRows)
	}
}

func TestSeedVideosRejectsUnsafeNamespaceAndMissingTemplate(t *testing.T) {
	if _, err := seedVideos(filepath.Join(t.TempDir(), "missing.db"), 1, "load%", false); err == nil {
		t.Fatal("accepted unsafe namespace")
	}

	dbPath := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := seedVideos(dbPath, 2, "load_test", false); err == nil {
		t.Fatal("accepted seeding without template")
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM videos`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("video rows after rollback = %d, err=%v", rows, err)
	}
}
