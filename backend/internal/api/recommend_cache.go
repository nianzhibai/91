package api

import (
	"context"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/recommend"
)

const recommendTagStatsTTL = 30 * time.Second

type ttlCacheEntry[V any] struct {
	value   V
	expires time.Time
	version uint64
}

// ttlCacheToken identifies the observed version of one key together with the
// cache's global invalidation epoch so mutations to key B never abort an
// in-flight cold rebuild for key A.
type ttlCacheToken struct {
	globalEpoch uint64
	keyVersion  uint64
}

// ttlCache is a bounded, TTL-pruned in-memory cache with per-key optimistic
// versioning:
//   - setIfVersion drops stale async rebuilds only when that key (or the whole
//     cache via invalidateAll) changed mid-flight.
//   - updateCAS applies an in-place transform only when the entry's version still
//     matches the observed baseVersion, invalidating the key on concurrent races
//     so an incremental update can never double-count data already included in a
//     concurrent full rebuild.
type ttlCache[K comparable, V any] struct {
	mu          sync.RWMutex
	globalEpoch uint64
	nextSeq     uint64
	keyVersions map[K]uint64
	entries     map[K]ttlCacheEntry[V]
}

func (c *ttlCache[K, V]) get(key K, now time.Time) (value V, entryVersion uint64, token ttlCacheToken, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	token = ttlCacheToken{
		globalEpoch: c.globalEpoch,
		keyVersion:  c.keyVersions[key],
	}
	entry, exists := c.entries[key]
	if !exists || !now.Before(entry.expires) {
		var zero V
		return zero, 0, token, false
	}
	return entry.value, entry.version, token, true
}

// snapshotVersion observes whether key is warm and returns its entry version
// without mutating cache state. Callers take this snapshot BEFORE persisting a
// write to SQLite so any concurrent rebuild that observes the new DB state
// advances the entry version and causes updateCAS to invalidate instead of
// double-counting.
func (c *ttlCache[K, V]) snapshotVersion(key K, now time.Time) (entryVersion uint64, warm bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, exists := c.entries[key]
	if !exists || !now.Before(entry.expires) {
		return 0, false
	}
	return entry.version, true
}

func (c *ttlCache[K, V]) setIfVersion(
	key K,
	value V,
	expected ttlCacheToken,
	now time.Time,
	ttl time.Duration,
	maxEntries int,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.globalEpoch != expected.globalEpoch || c.keyVersions[key] != expected.keyVersion {
		return
	}
	if c.entries == nil {
		c.entries = make(map[K]ttlCacheEntry[V])
	}
	if c.keyVersions == nil {
		c.keyVersions = make(map[K]uint64)
	}
	if maxEntries > 0 && (len(c.entries) >= maxEntries || len(c.keyVersions) > maxEntries*8) {
		c.pruneLocked(now, maxEntries)
	}
	c.nextSeq++
	c.keyVersions[key] = c.nextSeq
	c.entries[key] = ttlCacheEntry[V]{
		value:   value,
		expires: now.Add(ttl),
		version: c.nextSeq,
	}
}

func (c *ttlCache[K, V]) updateCAS(key K, expectedEntryVersion uint64, now time.Time, mutate func(V) V) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keyVersions == nil {
		c.keyVersions = make(map[K]uint64)
	}
	c.nextSeq++
	c.keyVersions[key] = c.nextSeq
	entry, exists := c.entries[key]
	if !exists || !now.Before(entry.expires) || entry.version != expectedEntryVersion {
		delete(c.entries, key)
		return false
	}
	c.entries[key] = ttlCacheEntry[V]{
		value:   mutate(entry.value),
		expires: entry.expires,
		version: c.nextSeq,
	}
	return true
}

func (c *ttlCache[K, V]) invalidateKey(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keyVersions == nil {
		c.keyVersions = make(map[K]uint64)
	}
	c.nextSeq++
	c.keyVersions[key] = c.nextSeq
	delete(c.entries, key)
	if len(c.keyVersions) > max(len(c.entries)*8, 4096) {
		c.globalEpoch++
		compacted := make(map[K]uint64, len(c.entries))
		for k, entry := range c.entries {
			compacted[k] = entry.version
		}
		c.keyVersions = compacted
	}
}

func (c *ttlCache[K, V]) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.globalEpoch++
	c.entries = nil
	c.keyVersions = nil
}

func (c *ttlCache[K, V]) pruneLocked(now time.Time, maxEntries int) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
	for maxEntries > 0 && len(c.entries) >= maxEntries {
		var oldestKey K
		var oldestExpires time.Time
		first := true
		for key, entry := range c.entries {
			if first || entry.expires.Before(oldestExpires) {
				oldestKey = key
				oldestExpires = entry.expires
				first = false
			}
		}
		if first {
			break
		}
		delete(c.entries, oldestKey)
	}
	// Keep keyVersions strictly bounded over long uptimes with many distinct
	// evicted keys by bumping globalEpoch and retaining only live entries.
	if maxEntries > 0 && len(c.keyVersions) > maxEntries*8 {
		c.globalEpoch++
		compacted := make(map[K]uint64, len(c.entries)+1)
		for key, entry := range c.entries {
			compacted[key] = entry.version
		}
		c.keyVersions = compacted
	}
}

type tagStatsFlight struct {
	done  chan struct{}
	stats recommend.TagStats
	err   error
}

// recommendCache owns recommendation-specific read caches independently from the
// public /api/tags HTTP response cache.
type recommendCache struct {
	tagStatsMu       sync.Mutex
	tagStatsVersion  uint64
	tagStats         recommend.TagStats
	tagStatsUntil    time.Time
	tagStatsInflight *tagStatsFlight
	tagStatsFlightV  uint64

	userProfiles ttlCache[int64, recommend.UserProfile]
	dirProfiles  ttlCache[string, recommend.DirProfile]
}

func (c *recommendCache) refreshTagStatsSingleflight(
	ctx context.Context,
	expectedVersion uint64,
	load func(context.Context) (recommend.TagStats, error),
) (recommend.TagStats, error) {
	if err := ctx.Err(); err != nil {
		return recommend.TagStats{}, err
	}
	c.tagStatsMu.Lock()
	if c.tagStatsInflight != nil && c.tagStatsFlightV == expectedVersion {
		flight := c.tagStatsInflight
		c.tagStatsMu.Unlock()
		select {
		case <-flight.done:
			return flight.stats, flight.err
		case <-ctx.Done():
			return recommend.TagStats{}, ctx.Err()
		}
	}
	flight := &tagStatsFlight{done: make(chan struct{})}
	c.tagStatsInflight = flight
	c.tagStatsFlightV = expectedVersion
	c.tagStatsMu.Unlock()

	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	stats, err := load(loadCtx)
	cancel()
	flight.stats = stats
	flight.err = err
	close(flight.done)

	c.tagStatsMu.Lock()
	if c.tagStatsInflight == flight {
		c.tagStatsInflight = nil
	}
	c.tagStatsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return recommend.TagStats{}, err
	}
	return stats, err
}

func (c *recommendCache) getTagStats(now time.Time) (stats recommend.TagStats, version uint64, ok bool) {
	c.tagStatsMu.Lock()
	defer c.tagStatsMu.Unlock()
	version = c.tagStatsVersion
	if c.tagStatsUntil.IsZero() || !now.Before(c.tagStatsUntil) {
		return recommend.TagStats{}, version, false
	}
	return c.tagStats, version, true
}

func (c *recommendCache) setTagStatsIfVersion(stats recommend.TagStats, expectedVersion uint64, now time.Time) {
	c.tagStatsMu.Lock()
	defer c.tagStatsMu.Unlock()
	if c.tagStatsVersion != expectedVersion {
		return
	}
	c.tagStats = stats
	c.tagStatsUntil = now.Add(recommendTagStatsTTL)
}

func (c *recommendCache) invalidateCatalog() {
	c.tagStatsMu.Lock()
	c.tagStatsVersion++
	c.tagStats = recommend.TagStats{}
	c.tagStatsUntil = time.Time{}
	c.tagStatsMu.Unlock()

	c.dirProfiles.invalidateAll()
}
