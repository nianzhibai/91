package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/recommend"
)

const (
	defaultShortsBatchSize   = 5
	maxShortsBatchSize       = 20
	shortsFeedLookupChunk    = 32
	shortsFeedTouchInterval  = 5 * time.Minute
	shortsLatestSnapshotSize = 100
	shortsFeedTTL            = 24 * time.Hour
	maxShortsFeedSessions    = 64
	shortsLinkPrewarmCount   = 2
	maxShortsPrewarmRequest  = 3
	// Slightly longer than proxy link resolution's hard timeout so a timed-out
	// provider call keeps occupying its global slot until the detached resolver
	// actually exits.
	shortsLinkPrewarmTimeout = 16 * time.Second
)

var errShortsFeedExpired = errors.New("shorts feed expired")
var shortsLinkPrewarmSlots = make(chan struct{}, 4)

// ShortsItemDTO is a compact feed item that can be handed directly to a video
// element. FeedCursor is the resume position immediately after this item.
// SizeBytes/DurationSeconds 让前端能算出这一条的平均码率。短视频页的
// 预加载门槛原本只按"缓冲够多少秒"判定，但带宽是按字节付的：本库平均
// ~10 Mbps，12 秒就是 ~15 MB，网速跟不上时门槛永远达不到，预载授权
// 一直发不出去，退化成没有预载的串行加载。有了码率才能把门槛换算成
// 一份固定的字节预算。任一元数据缺失时两个字段会一起省略，前端需要兜底。
type ShortsItemDTO struct {
	VideoDTO
	VideoSrc         string                `json:"videoSrc"`
	PlaybackURL      string                `json:"playbackUrl,omitempty"`
	Poster           string                `json:"poster"`
	BackgroundPoster string                `json:"backgroundPoster,omitempty"`
	SizeBytes        int64                 `json:"sizeBytes,omitempty"`
	DurationSeconds  int                   `json:"durationSeconds,omitempty"`
	FeedCursor       int                   `json:"feedCursor,omitempty"`
	Reaction         catalog.VideoReaction `json:"reaction,omitempty"`
}

type shortsFeedResponse struct {
	Items         []ShortsItemDTO `json:"items"`
	Total         int             `json:"total"`
	FeedToken     string          `json:"feedToken"`
	NextCursor    int             `json:"nextCursor"`
	RoundComplete bool            `json:"roundComplete"`
	CycleReset    bool            `json:"cycleReset,omitempty"`
}

type shortsPrewarmRequest struct {
	VideoIDs []string `json:"videoIds"`
}

type shortsPrewarmResponse struct {
	Scheduled int `json:"scheduled"`
}

// handleShortsNext serves a body-free feed endpoint. Ordered modes
// (latest/hot/liked) snapshot bounded visible ID slices; recommend and random
// persist Fisher-Yates shuffled unseen rowid sequences as packed binary blobs
// (4 or 8 bytes per video, O(N) per session). Starting a new recommend/random
// round (empty feedToken) may atomically reset the user's seen cycle when zero
// unseen eligible videos remain; later requests send only the opaque token and
// numeric cursor.
func (s *Server) handleShortsNext(w http.ResponseWriter, r *http.Request) {
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if mode == "" {
		mode = "recommend"
	}
	switch mode {
	case "recommend", "random", "latest", "hot", "liked":
	default:
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts mode"))
		return
	}

	count, err := feedQueryInt(r, "count", defaultShortsBatchSize)
	if err != nil || count < 1 {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts count"))
		return
	}
	if count > maxShortsBatchSize {
		count = maxShortsBatchSize
	}

	cursor, err := feedQueryInt(r, "cursor", 0)
	if err != nil || cursor < 0 {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts cursor"))
		return
	}

	feedToken := strings.TrimSpace(r.URL.Query().Get("feedToken"))
	if len(feedToken) > 128 {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts feed token"))
		return
	}
	afterID := strings.TrimSpace(r.URL.Query().Get("after"))
	if len(afterID) > 128 {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts after video id"))
		return
	}

	userID, hasUserID := auth.UserIDFromContext(r.Context())

	var feedEntry *shortsFeedEntry
	var snapshot *catalog.ShortsFeedSnapshot
	var cycleReset bool
	if feedToken == "" {
		if cursor != 0 {
			writeErr(w, r, http.StatusBadRequest, errors.New("shorts cursor requires a feed token"))
			return
		}
		var recentTailIDs []string
		snapshot, recentTailIDs, cycleReset, err = s.createShortsSnapshot(r.Context(), mode, userID, afterID)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
		if cycleReset {
			// Invalidate other in-memory recommend/random snapshots owned by
			// this account before storing the new cycle's snapshot so another
			// tab/device cannot replay stale Round 1 order after user_video_seen
			// was cleared.
			s.evictUserShortsFeeds(userID, true)
		}
		if snapshot.Total() > 0 {
			feedToken, err = newFeedToken()
			if err != nil {
				writeErr(w, r, http.StatusInternalServerError, err)
				return
			}
			feedEntry = s.storeShortsFeedSnapshot(feedToken, snapshot)
			if len(recentTailIDs) > 0 {
				feedEntry.setRecentTailCooldown(userID, recentTailIDs)
			}
		}
	} else {
		feedEntry, err = s.loadShortsFeedSnapshot(feedToken)
		if err != nil {
			writeErr(w, r, http.StatusGone, err)
			return
		}
		snapshot = feedEntry.ShortsFeedSnapshot
		// Reject tokens created for a different mode or account so switching
		// tabs or accounts cannot mix feed pools or leak private likes/cycles.
		if snapshot.Mode != "" && snapshot.Mode != mode {
			writeErr(w, r, http.StatusGone, errShortsFeedExpired)
			return
		}
		if snapshot.OwnerUserID > 0 && snapshot.OwnerUserID != userID {
			writeErr(w, r, http.StatusGone, errShortsFeedExpired)
			return
		}
		// Force legacy unowned (owner_user_id=0) snapshots for account-scoped
		// modes to rebuild under the authenticated user so cycle resets can
		// reliably invalidate them.
		if userID > 0 && snapshot.OwnerUserID == 0 && (catalog.IsShortsSeenFilteredMode(mode) || mode == "liked") {
			writeErr(w, r, http.StatusGone, errShortsFeedExpired)
			return
		}
		// Rebuild full-library snapshots created before the latest feed was bounded.
		if mode == "latest" && (snapshot.RowIDs != nil || len(snapshot.VideoIDs) > shortsLatestSnapshotSize) {
			writeErr(w, r, http.StatusGone, errShortsFeedExpired)
			return
		}
	}

	total := snapshot.Total()
	if cursor > total {
		writeErr(w, r, http.StatusBadRequest, errors.New("shorts cursor is outside the feed"))
		return
	}

	var videos []*catalog.Video
	var itemCursors []int
	var nextCursor int
	var reactions map[string]catalog.VideoReaction
	if snapshot.RowIDs != nil {
		usePersonalized := false
		var profile recommend.UserProfile
		if mode == "recommend" && (hasUserID || afterID != "") {
			if hasUserID {
				loadedProfile, profileErr := s.loadUserProfile(r.Context(), userID)
				if profileErr != nil {
					writeErr(w, r, http.StatusInternalServerError, profileErr)
					return
				}
				profile = loadedProfile
			}
			// Enter the hybrid recommender whenever the account has positive
			// signals, an explicit dislike to suppress, an after anchor, or an
			// already-active personalized session for this token.
			if profile.HasPositiveSignals() || len(profile.DislikedIDs) > 0 || afterID != "" || feedEntry.hasPersonalizedSession(userID) {
				usePersonalized = true
			}
		}
		if usePersonalized {
			videos, itemCursors, nextCursor, err = s.nextShortsRecommendBatch(
				r.Context(),
				feedEntry,
				userID,
				snapshot.RowIDs,
				profile,
				afterID,
				cursor,
				count,
			)
		} else {
			filterUserID := int64(0)
			if catalog.IsShortsSeenFilteredMode(mode) {
				filterUserID = userID
			}
			videos, itemCursors, nextCursor, err = s.loadShortsRowIDBatch(
				r.Context(),
				snapshot.RowIDs,
				cursor,
				count,
				mode == "hot",
				filterUserID,
			)
			if err == nil && mode == "recommend" && feedEntry != nil && len(videos) > 0 {
				feedEntry.recordColdStartBatch(userID, videos, nextCursor)
			}
		}
	} else if mode == "liked" {
		videos, itemCursors, nextCursor, reactions, err = s.loadShortsLikedFeedBatch(
			r.Context(),
			userID,
			snapshot.VideoIDs,
			cursor,
			count,
		)
	} else {
		videos, itemCursors, nextCursor, err = s.loadShortsFeedBatch(
			r.Context(),
			snapshot.VideoIDs,
			cursor,
			count,
			mode == "hot",
		)
	}
	roundComplete := nextCursor >= total
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}

	if reactions == nil && hasUserID && len(videos) > 0 && s.Catalog != nil {
		ids := make([]string, len(videos))
		for i, video := range videos {
			ids[i] = video.ID
		}
		if loadedReactions, reactionErr := s.Catalog.UserReactionsByVideoIDs(r.Context(), userID, ids); reactionErr == nil {
			reactions = loadedReactions
		}
	}

	items := s.mapShortsItemsWithReactions(r.Context(), videos, itemCursors, reactions)
	s.prewarmShortsStreamLinks(videos, r.Header)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, shortsFeedResponse{
		Items:         items,
		Total:         total,
		FeedToken:     feedToken,
		NextCursor:    nextCursor,
		RoundComplete: roundComplete,
		CycleReset:    cycleReset,
	})
}

// handleShortsPrewarm lets the shorts player request rolling-window provider
// link resolution for upcoming videos right as the active video finishes
// buffering, rather than guessing only the first 2 items of a larger batch.
func (s *Server) handleShortsPrewarm(w http.ResponseWriter, r *http.Request) {
	var body shortsPrewarmRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid prewarm payload"))
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErr(w, r, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}
	if len(body.VideoIDs) > maxShortsPrewarmRequest {
		body.VideoIDs = body.VideoIDs[:maxShortsPrewarmRequest]
	}

	scheduled := 0
	if len(body.VideoIDs) > 0 && s.Catalog != nil {
		videos, err := s.Catalog.VisibleVideosByIDs(r.Context(), body.VideoIDs)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
		scheduled = s.prewarmShortsStreamLinksLimit(videos, r.Header, maxShortsPrewarmRequest)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, shortsPrewarmResponse{Scheduled: scheduled})
}

func (s *Server) createShortsSnapshot(
	ctx context.Context,
	mode string,
	userID int64,
	afterID string,
) (*catalog.ShortsFeedSnapshot, []string, bool, error) {
	if catalog.IsShortsSeenFilteredMode(mode) {
		res, err := s.Catalog.CreateShortsUnseenSnapshot(ctx, userID, mode, afterID)
		if err != nil {
			return nil, nil, false, err
		}
		return res.Snapshot, res.RecentTailIDs, res.CycleReset, nil
	}
	if mode == "liked" {
		videoIDs, err := s.Catalog.ListUserLikedVideoIDs(ctx, userID)
		if err != nil {
			return nil, nil, false, err
		}
		return &catalog.ShortsFeedSnapshot{
			Version:     2,
			Mode:        "liked",
			OwnerUserID: userID,
			VideoIDs:    videoIDs,
		}, nil, false, nil
	}
	limit := 0
	if mode == "latest" {
		limit = shortsLatestSnapshotSize
	}
	videoIDs, err := s.Catalog.ListVideoIDs(ctx, catalog.ListParams{
		Sort: mode, LikedOnly: mode == "hot",
	}, limit)
	if err != nil {
		return nil, nil, false, err
	}
	return &catalog.ShortsFeedSnapshot{
		Version:  2,
		Mode:     mode,
		VideoIDs: videoIDs,
	}, nil, false, nil
}

// Resolve only the first couple of browser-facing stream links in the background.
// The proxy coalesces this with a real /p/stream request if playback arrives first;
// a small global semaphore prevents several clients from flooding provider APIs.
func (s *Server) prewarmShortsStreamLinks(videos []*catalog.Video, requestHeader http.Header) {
	s.prewarmShortsStreamLinksLimit(videos, requestHeader, shortsLinkPrewarmCount)
}

func (s *Server) prewarmShortsStreamLinksLimit(
	videos []*catalog.Video,
	requestHeader http.Header,
	maxCount int,
) int {
	if s.Proxy == nil || maxCount <= 0 {
		return 0
	}
	header := make(http.Header)
	if userAgent := requestHeader.Get("User-Agent"); userAgent != "" {
		header.Set("User-Agent", userAgent)
	}

	scheduled := 0
	for _, video := range videos {
		driveID, fileID, ok := videoStreamTarget(video)
		if !ok {
			continue
		}
		if s.Proxy.HasPlaybackProvider(driveID) {
			continue
		}
		select {
		case shortsLinkPrewarmSlots <- struct{}{}:
		default:
			return scheduled
		}
		scheduled++
		go func(driveID, fileID string) {
			defer func() { <-shortsLinkPrewarmSlots }()
			ctx, cancel := context.WithTimeout(
				context.Background(),
				shortsLinkPrewarmTimeout,
			)
			defer cancel()
			_ = s.Proxy.WarmStreamLink(ctx, driveID, fileID, header)
		}(driveID, fileID)
		if scheduled >= maxCount {
			return scheduled
		}
	}
	return scheduled
}

func (s *Server) shortsNow() time.Time {
	if s.shortsFeedNow != nil {
		return s.shortsFeedNow()
	}
	return time.Now()
}

// storeShortsFeed stores a legacy untyped ID-list snapshot (kept for tests covering
// pre-v2 persisted snapshots).
func (s *Server) storeShortsFeed(token string, videoIDs []string) {
	now := s.shortsNow()
	snap := &catalog.ShortsFeedSnapshot{VideoIDs: videoIDs}
	s.rememberShortsFeed(token, snap, now)
	if s.Catalog == nil {
		return
	}
	ctx := context.Background()
	if err := s.Catalog.SaveShortsFeed(ctx, token, videoIDs, now); err != nil {
		applog.Warn(ctx, "persist shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
		return
	}
	s.flushPendingShortsTouches(ctx)
	if err := s.Catalog.PruneShortsFeeds(ctx, now.Add(-shortsFeedTTL), maxShortsFeedSessions); err != nil {
		applog.Warn(ctx, "prune persisted shorts feed sessions failed", err, "component", applog.ComponentAPI, "stage", "shorts")
	}
}

func (s *Server) storeShortsFeedSnapshot(token string, snapshot *catalog.ShortsFeedSnapshot) *shortsFeedEntry {
	now := s.shortsNow()
	entry := s.rememberShortsFeed(token, snapshot, now)
	s.persistShortsFeedSnapshot(token, snapshot, now)
	return entry
}

func (s *Server) rememberShortsFeed(token string, snapshot *catalog.ShortsFeedSnapshot, now time.Time) *shortsFeedEntry {
	entry := &shortsFeedEntry{ShortsFeedSnapshot: snapshot, lastPersistedTouch: now}
	_, stored := s.shortsFeeds.put(
		token,
		entry,
		now,
		shortsFeedTTL,
		maxShortsFeedSessions,
		nil,
		nil,
	)
	return stored
}

// persistShortsFeedSnapshot 尽力而为地把快照落盘：失败只影响重启后的续播，
// 不影响当前内存会话，因此记录日志后继续。TTL 与数量上限的持久层
// 清理也在写入时顺带完成。
func (s *Server) persistShortsFeedSnapshot(token string, snapshot *catalog.ShortsFeedSnapshot, now time.Time) {
	if s.Catalog == nil {
		return
	}
	ctx := context.Background()
	if err := s.Catalog.SaveShortsFeedSnapshot(ctx, token, snapshot, now); err != nil {
		applog.Warn(ctx, "persist shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
		return
	}
	s.flushPendingShortsTouches(ctx)
	if err := s.Catalog.PruneShortsFeeds(ctx, now.Add(-shortsFeedTTL), maxShortsFeedSessions); err != nil {
		applog.Warn(ctx, "prune persisted shorts feed sessions failed", err, "component", applog.ComponentAPI, "stage", "shorts")
	}
}

func (s *Server) flushPendingShortsTouches(ctx context.Context) {
	if s.Catalog == nil {
		return
	}
	s.shortsFeeds.forEach(func(token string, entry *shortsFeedEntry) {
		if ts, ok := entry.takePendingTouch(); ok {
			if err := s.Catalog.TouchShortsFeed(ctx, token, ts); err != nil {
				applog.Warn(ctx, "flush persisted shorts feed touch failed", err, "component", applog.ComponentAPI, "stage", "shorts")
			}
		}
	})
}

func (s *Server) loadShortsFeedSnapshot(token string) (*shortsFeedEntry, error) {
	now := s.shortsNow()
	if entry, ok := s.shortsFeeds.get(token, now, shortsFeedTTL); ok && entry != nil && entry.ShortsFeedSnapshot != nil {
		// Throttle persisted last_access SQLite writes: a 24-hour TTL does not
		// require a synchronous write lock on every swipe/read.
		if entry.shouldTouch(now, shortsFeedTouchInterval) {
			s.touchPersistedShortsFeed(token, now)
		}
		return entry, nil
	}

	// 内存里没有（进程重启或被 LRU 淘汰）：尝试从持久化快照恢复同一轮次。
	snapshot := s.loadPersistedShortsFeedSnapshot(token, now)
	if snapshot == nil {
		return nil, errShortsFeedExpired
	}
	return s.rememberShortsFeed(token, snapshot, now), nil
}

// loadPersistedShortsFeedSnapshot 读取并校验持久化快照；确定过期时顺带删除，
// 读取出错时保留数据（等 TTL 清理），只当作会话失效处理。
func (s *Server) loadPersistedShortsFeedSnapshot(token string, now time.Time) *catalog.ShortsFeedSnapshot {
	if s.Catalog == nil {
		return nil
	}
	ctx := context.Background()
	snapshot, lastAccess, err := s.Catalog.LoadShortsFeedSnapshot(ctx, token)
	if err != nil {
		applog.Warn(ctx, "load persisted shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
		return nil
	}
	if snapshot == nil {
		return nil
	}
	if snapshot.Total() == 0 || now.Sub(lastAccess) >= shortsFeedTTL {
		if err := s.Catalog.DeleteShortsFeed(ctx, token); err != nil {
			applog.Warn(ctx, "delete expired shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
		}
		return nil
	}
	if err := s.Catalog.TouchShortsFeed(ctx, token, now); err != nil {
		applog.Warn(ctx, "touch persisted shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
	}
	return snapshot
}

func (s *Server) touchPersistedShortsFeed(token string, now time.Time) {
	if s.Catalog == nil {
		return
	}
	if err := s.Catalog.TouchShortsFeed(context.Background(), token, now); err != nil {
		applog.Warn(context.Background(), "touch persisted shorts feed session failed", err, "component", applog.ComponentAPI, "stage", "shorts")
	}
}

// loadShortsRowIDBatch serves a Fisher-Yates shuffled rowid snapshot using
// primary-key rowid IN lookups (zero full-table scan, zero OFFSET). Hidden,
// deleted, or (when filterUserID > 0) newly seen/disliked entries are skipped
// in place without shifting any later slot.
func shortsLookupChunkSize(remaining, attempt int) int {
	if attempt == 0 {
		if want := remaining + 3; want < shortsFeedLookupChunk {
			return max(want, 6)
		}
	}
	return shortsFeedLookupChunk
}

func (s *Server) loadShortsRowIDBatch(
	ctx context.Context,
	rowIDs *catalog.ShortsRowIDSnapshot,
	cursor int,
	count int,
	likedOnly bool,
	filterUserID int64,
) ([]*catalog.Video, []int, int, error) {
	videos := make([]*catalog.Video, 0, count)
	itemCursors := make([]int, 0, count)

	for attempt := 0; cursor < rowIDs.Count && len(videos) < count; attempt++ {
		end := cursor + shortsLookupChunkSize(count-len(videos), attempt)
		if end > rowIDs.Count {
			end = rowIDs.Count
		}
		chunk := rowIDs.SliceRowIDs(cursor, end)
		var (
			visibleByRowID map[int64]*catalog.Video
			err            error
		)
		if filterUserID > 0 {
			visibleByRowID, err = s.Catalog.VisibleVideosByRowIDsUnseen(ctx, filterUserID, chunk)
		} else {
			visibleByRowID, err = s.Catalog.VisibleVideosByRowIDs(ctx, chunk)
		}
		if err != nil {
			return nil, nil, cursor, err
		}
		for _, rowID := range chunk {
			if len(videos) >= count {
				break
			}
			cursor++
			video := visibleByRowID[rowID]
			if video == nil || (likedOnly && video.Likes <= 0) {
				continue
			}
			videos = append(videos, video)
			itemCursors = append(itemCursors, cursor)
		}
	}

	return videos, itemCursors, cursor, nil
}

// loadShortsLikedFeedBatch advances over a user's liked snapshot while
// filtering out entries that were hidden, deleted, or unliked since snapshot
// creation.
func (s *Server) loadShortsLikedFeedBatch(
	ctx context.Context,
	userID int64,
	videoIDs []string,
	cursor int,
	count int,
) ([]*catalog.Video, []int, int, map[string]catalog.VideoReaction, error) {
	videos := make([]*catalog.Video, 0, count)
	itemCursors := make([]int, 0, count)
	reactions := make(map[string]catalog.VideoReaction, count)

	for attempt := 0; cursor < len(videoIDs) && len(videos) < count; attempt++ {
		end := cursor + shortsLookupChunkSize(count-len(videos), attempt)
		if end > len(videoIDs) {
			end = len(videoIDs)
		}
		chunk := videoIDs[cursor:end]
		visible, err := s.Catalog.VisibleVideosByIDs(ctx, chunk)
		if err != nil {
			return nil, nil, cursor, nil, err
		}
		chunkReactions, err := s.Catalog.UserReactionsByVideoIDs(ctx, userID, chunk)
		if err != nil {
			return nil, nil, cursor, nil, err
		}
		visibleByID := make(map[string]*catalog.Video, len(visible))
		for _, video := range visible {
			if chunkReactions[video.ID] != catalog.VideoReactionLike {
				continue
			}
			visibleByID[video.ID] = video
		}

		for cursor < end && len(videos) < count {
			videoID := videoIDs[cursor]
			cursor++
			if video := visibleByID[videoID]; video != nil {
				videos = append(videos, video)
				itemCursors = append(itemCursors, cursor)
				reactions[video.ID] = catalog.VideoReactionLike
			}
		}
	}

	return videos, itemCursors, cursor, reactions, nil
}

// loadShortsFeedBatch advances over snapshot entries that are no longer
// eligible and records the precise resume cursor after each returned item.
func (s *Server) loadShortsFeedBatch(
	ctx context.Context,
	videoIDs []string,
	cursor int,
	count int,
	likedOnly bool,
) ([]*catalog.Video, []int, int, error) {
	videos := make([]*catalog.Video, 0, count)
	itemCursors := make([]int, 0, count)

	for attempt := 0; cursor < len(videoIDs) && len(videos) < count; attempt++ {
		end := cursor + shortsLookupChunkSize(count-len(videos), attempt)
		if end > len(videoIDs) {
			end = len(videoIDs)
		}
		visible, err := s.Catalog.VisibleVideosByIDs(ctx, videoIDs[cursor:end])
		if err != nil {
			return nil, nil, cursor, err
		}
		visibleByID := make(map[string]*catalog.Video, len(visible))
		for _, video := range visible {
			if likedOnly && video.Likes <= 0 {
				continue
			}
			visibleByID[video.ID] = video
		}

		for cursor < end && len(videos) < count {
			videoID := videoIDs[cursor]
			cursor++
			if video := visibleByID[videoID]; video != nil {
				videos = append(videos, video)
				itemCursors = append(itemCursors, cursor)
			}
		}
	}

	return videos, itemCursors, cursor, nil
}

func (s *Server) mapShortsItems(
	ctx context.Context,
	videos []*catalog.Video,
	itemCursors []int,
) []ShortsItemDTO {
	return s.mapShortsItemsWithReactions(ctx, videos, itemCursors, nil)
}

func (s *Server) mapShortsItemsWithReactions(
	ctx context.Context,
	videos []*catalog.Video,
	itemCursors []int,
	reactions map[string]catalog.VideoReaction,
) []ShortsItemDTO {
	driveLabels := make(map[string]string)
	out := make([]ShortsItemDTO, 0, len(videos))
	for index, video := range videos {
		dto := mapVideo(video, s.previewsEnabled())
		videoSrc, sizeBytes := s.videoSourceAndSize(video)
		durationSeconds := video.DurationSeconds
		if s.Proxy != nil && s.Proxy.HasPlaybackProvider(video.DriveID) {
			// Provider HLS may be re-encoded; original size is not its bitrate.
			sizeBytes, durationSeconds = 0, 0
		}
		// 大小与时长必须成对出现。任一缺失时把两者都省略，让前端明确
		// 识别为"码率未知"，而不是收到一半可用的元数据。
		if sizeBytes <= 0 || durationSeconds <= 0 {
			sizeBytes = 0
			durationSeconds = 0
		}
		if label, ok := driveLabels[video.DriveID]; ok {
			dto.SourceLabel = label
		} else {
			label := s.videoSourceLabel(ctx, video)
			driveLabels[video.DriveID] = label
			dto.SourceLabel = label
		}
		feedCursor := 0
		if index < len(itemCursors) {
			feedCursor = itemCursors[index]
		}
		poster := thumbnailURL(video)
		out = append(out, ShortsItemDTO{
			VideoDTO:         dto,
			VideoSrc:         videoSrc,
			PlaybackURL:      playbackURL(video.ID),
			Poster:           poster,
			BackgroundPoster: shortsBackgroundPosterURL(poster),
			SizeBytes:        sizeBytes,
			DurationSeconds:  durationSeconds,
			FeedCursor:       feedCursor,
			Reaction:         reactions[video.ID],
		})
	}
	return out
}

func shortsBackgroundPosterURL(poster string) string {
	if !strings.HasPrefix(poster, "/p/thumb/") {
		return ""
	}
	separator := "?"
	if strings.ContainsRune(poster, '?') {
		separator = "&"
	}
	return poster + separator + "variant=shorts-bg"
}
