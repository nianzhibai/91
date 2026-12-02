package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const publicReadBenchmarkVideoCount = 20_000

var publicReadBenchmarkWriteSequence atomic.Int64

// BenchmarkCatalogPublicReads20K keeps the performance investigation in
// docs/PERFORMANCE_OPTIMIZATION.md reproducible. Run it with:
//
//	go test ./internal/catalog -run '^$' -bench BenchmarkCatalogPublicReads20K -benchmem -count 5
//
// The fixture is deterministic: every video has all three deduplication keys,
// every twentieth video has the benchmark tag, and every thumbnail is ready.
func BenchmarkCatalogPublicReads20K(b *testing.B) {
	ctx := context.Background()
	cat, ids := newPublicReadBenchmarkCatalog(b, publicReadBenchmarkVideoCount)

	b.Run("list_latest_with_total", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := cat.ListVideos(ctx, ListParams{
				Sort:                  "latest",
				PreferReadyThumbnails: true,
				Page:                  1,
				PageSize:              24,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("list_latest_without_total", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := cat.ListVideos(ctx, ListParams{
				Sort:                  "latest",
				PreferReadyThumbnails: true,
				SkipTotal:             true,
				Page:                  1,
				PageSize:              24,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("list_tag_with_total", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := cat.ListVideos(ctx, ListParams{
				Tag:      "benchmark",
				Sort:     "latest",
				Page:     1,
				PageSize: 24,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("recommendation_tag_candidates_48", func(b *testing.B) {
		b.ReportAllocs()
		rng := rand.New(rand.NewPCG(1, 2))
		for i := 0; i < b.N; i++ {
			if _, err := cat.RecallRecommendationsByTags(
				ctx,
				[]string{"benchmark"},
				ids[:4],
				true,
				24,
				24,
				rng,
				RecallUserFilter{},
			); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("recommendation_global_candidates_48", func(b *testing.B) {
		b.ReportAllocs()
		rng := rand.New(rand.NewPCG(3, 4))
		for i := 0; i < b.N; i++ {
			if _, err := cat.RecallRecommendationsRandom(
				ctx,
				ids[:4],
				true,
				48,
				rng,
			); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("list_keyword_sparse_with_total", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := cat.ListVideos(ctx, ListParams{
				Keyword:  "Video 0199",
				Sort:     "latest",
				Page:     1,
				PageSize: 24,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("count_visible", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := cat.CountVisibleVideos(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("latest_96", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := cat.ListVisibleVideoIDsLatest(ctx, 96); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("thumbnail_readiness", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := cat.ListVisibleVideoIDsByThumbnailReadiness(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("visible_chunk_32", func(b *testing.B) {
		b.ReportAllocs()
		chunk := ids[:32]
		for i := 0; i < b.N; i++ {
			if _, err := cat.VisibleVideosByIDs(ctx, chunk); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("visible_summary_chunk_32", func(b *testing.B) {
		b.ReportAllocs()
		chunk := ids[:32]
		for i := 0; i < b.N; i++ {
			if _, err := cat.VisibleVideoSummariesByIDs(ctx, chunk); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("upsert_existing_unchanged_dedup_keys", func(b *testing.B) {
		video, err := cat.GetVideo(ctx, ids[0])
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := cat.UpsertVideo(ctx, video); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("upsert_new_unique", func(b *testing.B) {
		sequenceEnd := publicReadBenchmarkWriteSequence.Add(int64(b.N))
		sequenceStart := sequenceEnd - int64(b.N)
		createdAt := time.UnixMilli(1_900_000_000_000)
		videos := make([]Video, b.N)
		for i := range videos {
			sequence := sequenceStart + int64(i)
			id := fmt.Sprintf("benchmark-write-%012d", sequence)
			videos[i] = Video{
				ID:                 id,
				DriveID:            "benchmark-drive",
				FileID:             id + "-file",
				FileName:           id + ".mp4",
				ContentHash:        id + "-hash",
				SampledSHA256:      id + "-sample",
				FingerprintStatus:  "ready",
				Title:              id,
				Size:               2_000_000 + sequence,
				Ext:                "mp4",
				ThumbnailURL:       "/p/thumb/" + id,
				ThumbnailUpdatedAt: createdAt,
				PublishedAt:        createdAt,
				CreatedAt:          createdAt,
			}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := range videos {
			if err := cat.UpsertVideo(ctx, &videos[i]); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func newPublicReadBenchmarkCatalog(b *testing.B, count int) (*Catalog, []string) {
	b.Helper()
	cat, err := Open(filepath.Join(b.TempDir(), "catalog.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := cat.Close(); err != nil {
			b.Error(err)
		}
	})

	ctx := context.Background()
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()

	now := int64(1_800_000_000_000)
	result, err := tx.ExecContext(ctx, `
INSERT INTO tags (label, match_rules, source, created_at, updated_at)
VALUES ('benchmark', '{}', 'user', ?, ?)
`, now, now)
	if err != nil {
		b.Fatal(err)
	}
	tagID, err := result.LastInsertId()
	if err != nil {
		b.Fatal(err)
	}

	insertVideo, err := tx.PrepareContext(ctx, `
INSERT INTO videos (
  id, drive_id, file_id, file_name, content_hash, sampled_sha256,
  fingerprint_status, title, author, tags, duration_seconds, size_bytes,
  ext, thumbnail_url, thumbnail_updated_at, thumbnail_status,
  preview_status, published_at, created_at, updated_at
)
VALUES (?, 'benchmark-drive', ?, ?, ?, ?, 'ready', ?, 'benchmark', ?, 600, ?,
        'mp4', ?, ?, 'ready', 'pending', ?, ?, ?)
`)
	if err != nil {
		b.Fatal(err)
	}
	defer insertVideo.Close()

	insertTag, err := tx.PrepareContext(ctx, `
INSERT INTO video_tags (video_id, tag_id, source, evidence, created_at)
VALUES (?, ?, 'manual', 'benchmark fixture', ?)
`)
	if err != nil {
		b.Fatal(err)
	}
	defer insertTag.Close()

	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("video-%06d", i)
		ids = append(ids, id)
		publishedAt := now - int64(i*1_000)
		tags := "[]"
		if i%20 == 0 {
			tags = `["benchmark"]`
		}
		if _, err := insertVideo.ExecContext(
			ctx,
			id,
			fmt.Sprintf("file-%06d", i),
			fmt.Sprintf("video-%06d.mp4", i),
			fmt.Sprintf("hash-%06d", i),
			fmt.Sprintf("sample-%06d", i),
			fmt.Sprintf("Benchmark Video %06d", i),
			tags,
			int64(1_000_000+i),
			"/p/thumb/"+id,
			publishedAt,
			publishedAt,
			publishedAt,
			publishedAt,
		); err != nil {
			b.Fatal(err)
		}
		if i%20 == 0 {
			if _, err := insertTag.ExecContext(ctx, id, tagID, publishedAt); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return cat, ids
}

const broadTagBenchmarkVideoCount = 100_000

// BenchmarkCatalogRecommendationBroadTag100K measures recommendation tag recall
// on a 100K-video catalog where a broad tag covers 50% (50K) of all videos and
// a niche tag covers 0.5% (500). Run it with:
//
//	go test ./internal/catalog -run '^$' -bench BenchmarkCatalogRecommendationBroadTag100K -benchmem -benchtime 5x
func BenchmarkCatalogRecommendationBroadTag100K(b *testing.B) {
	ctx := context.Background()
	cat, ids := newBroadTagBenchmarkCatalog(b, broadTagBenchmarkVideoCount)

	b.Run("broad_tag_50pct_48", func(b *testing.B) {
		b.ReportAllocs()
		rng := rand.New(rand.NewPCG(11, 12))
		for i := 0; i < b.N; i++ {
			items, err := cat.RecallRecommendationsByTags(
				ctx, []string{"broad"}, ids[:4], true, 24, 24, rng, RecallUserFilter{},
			)
			if err != nil {
				b.Fatal(err)
			}
			if len(items) != 48 {
				b.Fatalf("broad_tag_50pct_48 returned %d items, want 48", len(items))
			}
		}
	})

	b.Run("niche_tag_0_5pct_48", func(b *testing.B) {
		b.ReportAllocs()
		rng := rand.New(rand.NewPCG(13, 14))
		for i := 0; i < b.N; i++ {
			items, err := cat.RecallRecommendationsByTags(
				ctx, []string{"niche"}, ids[:4], true, 24, 24, rng, RecallUserFilter{},
			)
			if err != nil {
				b.Fatal(err)
			}
			if len(items) != 48 {
				b.Fatalf("niche_tag_0_5pct_48 returned %d items, want 48", len(items))
			}
		}
	})

	b.Run("random_global_48", func(b *testing.B) {
		b.ReportAllocs()
		rng := rand.New(rand.NewPCG(15, 16))
		for i := 0; i < b.N; i++ {
			items, err := cat.RecallRecommendationsRandom(ctx, ids[:4], true, 48, rng)
			if err != nil {
				b.Fatal(err)
			}
			if len(items) != 48 {
				b.Fatalf("random_global_48 returned %d items, want 48", len(items))
			}
		}
	})
}

func newBroadTagBenchmarkCatalog(b *testing.B, count int) (*Catalog, []string) {
	b.Helper()
	cat, err := Open(filepath.Join(b.TempDir(), "catalog-100k.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := cat.Close(); err != nil {
			b.Error(err)
		}
	})

	ctx := context.Background()
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()

	now := int64(1_800_000_000_000)
	insertTagDef := func(label string) int64 {
		res, err := tx.ExecContext(ctx, `
INSERT INTO tags (label, match_rules, source, created_at, updated_at)
VALUES (?, '{}', 'user', ?, ?)`, label, now, now)
		if err != nil {
			b.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			b.Fatal(err)
		}
		return id
	}
	broadTagID := insertTagDef("broad")
	nicheTagID := insertTagDef("niche")

	insertVideo, err := tx.PrepareContext(ctx, `
INSERT INTO videos (
  id, drive_id, file_id, file_name, content_hash, sampled_sha256,
  fingerprint_status, title, author, tags, duration_seconds, size_bytes,
  ext, thumbnail_url, thumbnail_updated_at, thumbnail_status,
  preview_status, published_at, created_at, updated_at
)
VALUES (?, 'benchmark-drive', ?, ?, ?, ?, 'ready', ?, 'author', ?, 600, ?,
        'mp4', ?, ?, 'ready', 'pending', ?, ?, ?)`)
	if err != nil {
		b.Fatal(err)
	}
	defer insertVideo.Close()

	insertTag, err := tx.PrepareContext(ctx, `
INSERT INTO video_tags (video_id, tag_id, source, evidence, created_at)
VALUES (?, ?, 'manual', 'benchmark fixture', ?)`)
	if err != nil {
		b.Fatal(err)
	}
	defer insertTag.Close()

	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("v100k-%06d", i)
		ids = append(ids, id)
		publishedAt := now - int64(i*1_000)
		hasBroad := i%2 == 0
		hasNiche := i%200 == 0
		tagsJSON := "[]"
		switch {
		case hasBroad && hasNiche:
			tagsJSON = `["broad","niche"]`
		case hasBroad:
			tagsJSON = `["broad"]`
		case hasNiche:
			tagsJSON = `["niche"]`
		}
		if _, err := insertVideo.ExecContext(
			ctx,
			id,
			fmt.Sprintf("f100k-%06d", i),
			fmt.Sprintf("v100k-%06d.mp4", i),
			fmt.Sprintf("h100k-%06d", i),
			fmt.Sprintf("s100k-%06d", i),
			fmt.Sprintf("Video %06d", i),
			tagsJSON,
			int64(1_000_000+i),
			"/p/thumb/"+id,
			publishedAt,
			publishedAt,
			publishedAt,
			publishedAt,
		); err != nil {
			b.Fatal(err)
		}
		if hasBroad {
			if _, err := insertTag.ExecContext(ctx, id, broadTagID, publishedAt); err != nil {
				b.Fatal(err)
			}
		}
		if hasNiche {
			if _, err := insertTag.ExecContext(ctx, id, nicheTagID, publishedAt); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return cat, ids
}
