package api

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives/localstorage"
	"github.com/nianzhibai/91/backend/internal/drives/localupload"
	"github.com/nianzhibai/91/backend/internal/httpapi"
	"github.com/nianzhibai/91/backend/internal/localpath"
	"github.com/nianzhibai/91/backend/internal/natural"
	"github.com/nianzhibai/91/backend/internal/persistence"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/subtitles"
	"github.com/nianzhibai/91/backend/internal/tagging"
	"github.com/nianzhibai/91/backend/internal/videoname"
)

const localUploadDriveID = localupload.DriveID

var allowedUploadExtensions = map[string]struct{}{
	".avi":  {},
	".mkv":  {},
	".mov":  {},
	".mp4":  {},
	".webm": {},
}

const maxSubtitleBytes = 20 << 20

type Server struct {
	Catalog         *catalog.Catalog
	Proxy           *proxy.Proxy
	SubtitleClient  subtitles.Client
	LocalDir        string
	UploadDir       string
	OnVideoUploaded func(*catalog.Video)
	RemoteUploads   RemoteUploadService
	// OnHideVideo 处理前台「不再展示」。隐藏机制已废弃，改走拉黑逻辑：
	// 删除库中记录 + 本地封面/预览，保留网盘源文件，并写黑名单墓碑
	// （扫盘不再入库）。未注入时回退为旧的 hidden 标记。
	OnHideVideo func(ctx context.Context, videoID string) error

	tagCacheMu       sync.Mutex
	tagCacheUntil    time.Time
	tagCache         []TagDTO
	tagCacheVersion  uint64
	tagCacheInflight *tagListFlight
	tagCacheFlightV  uint64

	driveMetaMu      sync.RWMutex
	driveMetaVersion uint64
	driveMetaAt      time.Time
	driveMetaKinds   map[string]string // driveID -> kind
	driveMetaLoaded  bool

	collectionCacheMu      sync.RWMutex
	collectionCacheVersion uint64
	collectionCache        map[collectionCacheKey]*cachedDirectoryCollection

	shortsFeeds    feedSessionStore[struct{}, *shortsFeedEntry]
	shortsFeedNow  func() time.Time
	recommendCache recommendCache

	videoFeeds   feedSessionStore[videoFeedSnapshotKey, []string]
	videoFeedNow func() time.Time

	homeRecommendationMu       sync.Mutex
	homeRecommendationSessions map[string]*homeRecommendationSession
	homeRecommendationNow      func() time.Time
	homeLatestSnapshotMu       sync.Mutex
	homeLatestSnapshot         []string
	homeLatestSnapshotUntil    time.Time

	readinessCacheMu       sync.Mutex
	readinessCacheValid    bool
	readinessCacheVersion  uint64
	readinessCacheUntil    time.Time
	readinessCacheReady    []string
	readinessCachePending  []string
	readinessCacheInflight *readinessSnapshotFlight
	readinessCacheFlightV  uint64

	// shareNow is injectable so one-time share expiry behavior can be tested
	// without sleeping. Production leaves it nil and uses time.Now.
	shareNow func() time.Time

	// GetTheme 返回当前生效的主题（"dark" | "light"）。前台 /api/settings/theme 用，
	// 不需要登录。无注入时返回 "dark"。
	GetTheme func() string
	// PreviewEnabled reads the global preview switch. While it is off no
	// response links a preview and preview files are not served. Nil enables.
	PreviewEnabled func() bool
	// SearchMatchDirectory reads the global switch controlling whether keyword
	// search also matches video directory paths. Nil defaults to false.
	SearchMatchDirectory func() bool

	subtitleCacheMu  sync.Mutex
	subtitleCache    map[string]subtitleCacheEntry
	subtitleCacheNow func() time.Time
}

// InvalidateTagCache makes catalog mutations visible to the public tag list
// and recommendation caches immediately instead of waiting for TTL expiry.
func (s *Server) InvalidateTagCache() {
	if s == nil {
		return
	}
	s.tagCacheMu.Lock()
	s.tagCacheVersion++
	s.tagCache = nil
	s.tagCacheUntil = time.Time{}
	s.tagCacheMu.Unlock()

	s.recommendCache.invalidateCatalog()
}

// InvalidateUserProfile drops any cached recommendation profile for userID
// (e.g. after account deletion or reaction removal).
func (s *Server) InvalidateUserProfile(userID int64) {
	if s == nil || userID <= 0 {
		return
	}
	s.recommendCache.userProfiles.invalidateKey(userID)
}

// InvalidateUserState drops both the cached recommendation profile and any
// in-memory shorts feed snapshots owned by userID (called on account deletion).
func (s *Server) InvalidateUserState(userID int64) {
	if s == nil || userID <= 0 {
		return
	}
	s.InvalidateUserProfile(userID)
	s.evictUserShortsFeeds(userID, false)
}

type subtitleCacheEntry struct {
	videoID string
	subs    []subtitles.Subtitle
	expires time.Time
	created time.Time
}

type tagListFlight struct {
	done chan struct{}
	out  []TagDTO
	err  error
}

type readinessSnapshotFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	ready   []string
	pending []string
	err     error
}

const driveMetaCacheTTL = 5 * time.Second

// lookupDriveKind returns (kind, exists, hasAnyDrives, err) using a short-TTL
// catalog-versioned snapshot so hot read paths (detail, playback, HLS, shorts)
// avoid querying drives and JSON-unmarshaling credentials on every request.
func (s *Server) lookupDriveKind(ctx context.Context, driveID string) (kind string, exists bool, hasAnyDrives bool, err error) {
	if s.Catalog == nil {
		return "", false, false, nil
	}
	ver := s.Catalog.CatalogVersion()
	now := time.Now()
	s.driveMetaMu.RLock()
	if s.driveMetaLoaded && s.driveMetaVersion == ver && now.Sub(s.driveMetaAt) < driveMetaCacheTTL {
		kind, exists = s.driveMetaKinds[driveID]
		hasAnyDrives = len(s.driveMetaKinds) > 0
		s.driveMetaMu.RUnlock()
		return kind, exists, hasAnyDrives, nil
	}
	s.driveMetaMu.RUnlock()

	drives, err := s.Catalog.ListDrives(ctx)
	if err != nil {
		return "", false, false, err
	}
	kinds := make(map[string]string, len(drives))
	for _, d := range drives {
		kinds[d.ID] = d.Kind
	}
	if s.Catalog.CatalogVersion() == ver {
		s.driveMetaMu.Lock()
		s.driveMetaVersion = ver
		s.driveMetaAt = now
		s.driveMetaKinds = kinds
		s.driveMetaLoaded = true
		s.driveMetaMu.Unlock()
	}
	kind, exists = kinds[driveID]
	return kind, exists, len(kinds) > 0, nil
}

const (
	homePageSize = 12
)

var subtitleHTTPClient = &http.Client{Timeout: 30 * time.Second}

// VideoDTO 是返回给前端的视频对象，字段名跟前端 VideoItem 对齐
type VideoDTO struct {
	ID              string   `json:"id"`
	Href            string   `json:"href"`
	Title           string   `json:"title"`
	Thumbnail       string   `json:"thumbnail"`
	PreviewSrc      string   `json:"previewSrc"`
	PreviewDuration int      `json:"previewDuration"`
	PreviewStrategy string   `json:"previewStrategy"`
	Duration        string   `json:"duration"`
	DurationSeconds int      `json:"durationSeconds"`
	Badges          []string `json:"badges"`
	SourceLabel     string   `json:"sourceLabel,omitempty"`
	Author          string   `json:"author"`
	Views           int      `json:"views"`
	Favorites       int      `json:"favorites"`
	Comments        int      `json:"comments"`
	Likes           int      `json:"likes"`
	Dislikes        int      `json:"dislikes"`
	PublishedAt     string   `json:"publishedAt"`
	Tags            []string `json:"tags,omitempty"`
}

type VideoListDTO struct {
	Items []VideoDTO `json:"items"`
	Total int        `json:"total"`
	Page  int        `json:"page"`
	Size  int        `json:"size"`
}

// VideoCardDTO is the compact transport used by infinite listing feeds. The
// omitted tag, storage and processing fields are loaded by the video detail
// endpoint when the user actually opens a card. Displayed counters travel with
// the feed so rendering a card does not require a detail request.
type VideoCardDTO struct {
	ID              string   `json:"id"`
	Href            string   `json:"href"`
	Title           string   `json:"title"`
	Thumbnail       string   `json:"thumbnail"`
	PreviewSrc      string   `json:"previewSrc"`
	PreviewDuration int      `json:"previewDuration"`
	PreviewStrategy string   `json:"previewStrategy"`
	Duration        string   `json:"duration"`
	DurationSeconds int      `json:"durationSeconds"`
	Badges          []string `json:"badges"`
	Author          string   `json:"author"`
	Views           int      `json:"views"`
	Favorites       int      `json:"favorites"`
	Comments        int      `json:"comments"`
	Likes           int      `json:"likes"`
	Dislikes        int      `json:"dislikes"`
	PublishedAt     string   `json:"publishedAt"`
}

type TagDTO struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type VideoDetailDTO struct {
	VideoDTO
	VideoSrc            string                `json:"videoSrc"`
	PlaybackURL         string                `json:"playbackUrl,omitempty"`
	MediaType           string                `json:"mediaType,omitempty"`
	Poster              string                `json:"poster"`
	EmbedURL            string                `json:"embedUrl"`
	Points              int                   `json:"points,omitempty"`
	AuthorProfile       AuthorProfile         `json:"authorProfile"`
	CollectionCandidate bool                  `json:"collectionCandidate,omitempty"`
	Reaction            catalog.VideoReaction `json:"reaction,omitempty"`
	CommentsList        []Comment             `json:"commentsList"`
}

type VideoCollectionSummary struct {
	Name         string `json:"name"`
	Total        int    `json:"total"`
	CurrentIndex int    `json:"currentIndex"`
}

type VideoCollectionDTO struct {
	VideoCollectionSummary
	Items []VideoCollectionItemDTO `json:"items"`
}

// VideoCollectionItemDTO stays compact for the mobile sheet. Desktop callers
// can explicitly request PreviewSrc without pulling reactions, tags, badges or
// the rest of VideoDTO for every item in a large provider directory.
type VideoCollectionItemDTO struct {
	ID        string `json:"id"`
	Href      string `json:"href"`
	Title     string `json:"title"`
	Thumbnail string `json:"thumbnail"`
	// PreviewSrc is present exactly when the caller asked for previews, and is
	// empty while the global preview switch is off.
	PreviewSrc      *string `json:"previewSrc,omitempty"`
	Duration        string  `json:"duration"`
	DurationSeconds int     `json:"durationSeconds"`
	Views           int     `json:"views"`
	PublishedAt     string  `json:"publishedAt"`
}

type SubtitleDTO struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Language string `json:"language,omitempty"`
	Ext      string `json:"ext"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Source   string `json:"source"`
}

type AuthorProfile struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Href   string   `json:"href"`
	Badges []string `json:"badges"`
}

type Comment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
	Likes     int    `json:"likes,omitempty"`
}

// RegisterRoutes 挂载前台 REST 路由。前台接口需要登录态。
func (s *Server) RegisterRoutes(r chi.Router, a *auth.Authenticator) {
	// 公开端点：拿当前生效的主题。登录页本身要在挂前就能读，所以单独挂在
	// 鉴权组之外。只暴露 theme 一个字段，避免泄露其他设置。
	r.With(applog.QuietRequestLog).Get("/api/settings/theme", s.handleGetTheme)
	r.With(applog.QuietRequestLog).Get("/api/settings/preview", s.handleGetPreviewSettings)

	// 一次性分享的领取和媒体路由必须公开，但每个媒体请求都会再次校验
	// HttpOnly 分享会话，并且只能访问该分享绑定的单个视频。
	r.Post("/api/share/consume", s.handleConsumeVideoShare)
	r.Get("/api/share/{shareID}/subtitles", s.handleSharedVideoSubtitles)
	r.Get("/api/share/{shareID}/playback", s.handleSharedVideoPlayback)
	r.Post("/api/share/{shareID}/playback/prepare", s.handleSharedVideoPlayback)
	r.Post("/api/share/{shareID}/view", s.handleSharedVideoView)
	r.Get("/p/share/{shareID}/stream", s.handleSharedVideoStream)
	r.Get("/p/share/{shareID}/playback/{sourceID}", s.handleSharedVideoPlaybackFile)
	r.Head("/p/share/{shareID}/playback/{sourceID}", s.handleSharedVideoPlaybackFile)
	r.Get("/p/share/{shareID}/hls/{sessionID}/{resource}", s.handleSharedVideoHLS)
	r.Head("/p/share/{shareID}/hls/{sessionID}/{resource}", s.handleSharedVideoHLS)
	r.Get("/p/share/{shareID}/preview", s.handleSharedVideoPreview)
	r.Get("/p/share/{shareID}/thumb", s.handleSharedVideoThumb)
	r.Get("/p/share/{shareID}/subtitle/{index}", s.handleSharedSubtitleFile)

	r.Group(func(r chi.Router) {
		r.Use(a.Required)
		r.Get("/api/home", s.handleHome)
		r.Get("/api/home/latest", s.handleHomeLatest)
		r.Get("/api/list", s.handleList)
		r.Get("/api/feed", s.handleVideoFeed)
		r.Get("/api/video/{id}", s.handleVideoDetail)
		r.Get("/api/video/{id}/playback", s.handleVideoPlayback)
		r.Post("/api/video/{id}/playback/prepare", s.handleVideoPlayback)
		r.Get("/api/video/{id}/recommendations", s.handleVideoRecommendations)
		r.Get("/api/video/{id}/collection/summary", s.handleVideoCollectionSummary)
		r.Get("/api/video/{id}/collection", s.handleVideoCollection)
		r.Get("/api/video/{id}/subtitles", s.handleVideoSubtitles)
		r.Post("/api/video/{id}/share", s.handleCreateVideoShare)
		r.Put("/api/video/{id}/reaction", s.handleSetVideoReaction)
		r.Post("/api/video/{id}/like", s.handleLike)
		r.Delete("/api/video/{id}/like", s.handleUnlike)
		r.Post("/api/video/{id}/view", s.handleView)
		r.Get("/api/tags", s.handleTags)
		r.Get("/api/shorts/next", s.handleShortsNext)
		r.Post("/api/shorts/events", s.handleShortsEvents)
		r.Post("/api/shorts/prewarm", s.handleShortsPrewarm)
		r.Get("/api/shorts/seen/stats", s.handleShortsSeenStats)
		r.Post("/api/shorts/seen/reset", s.handleShortsSeenReset)

		// 代理路由同样需要鉴权，防止绕过
		r.Get("/p/stream/{driveID}/*", s.handleStream)
		r.Get("/p/playback/{id}/{sourceID}", s.handleVideoPlaybackFile)
		r.Head("/p/playback/{id}/{sourceID}", s.handleVideoPlaybackFile)
		r.Get("/p/hls/{id}/{sessionID}/{resource}", s.handleVideoHLS)
		r.Head("/p/hls/{id}/{sessionID}/{resource}", s.handleVideoHLS)
		r.Get("/p/subtitle/{id}/{index}", s.handleSubtitleFile)
		r.Get("/p/upload/{videoID}", s.handleUploadedVideo)
		r.Get("/p/preview/{videoID}", s.handlePreview)
		r.Get("/p/thumb/{videoID}", s.handleThumb)
	})
}

// RegisterAdminRoutes mounts library management routes relative to
// /admin/api. The caller applies the administrator check.
func (s *Server) RegisterAdminRoutes(r chi.Router) {
	r.Put("/videos/{id}/tags", s.handleUpdateVideoTags)
	r.Post("/videos/{id}/hide", s.handleHideVideo)
	r.With(applog.QuietRequestLog).Get("/upload/tags", s.handleUploadTags)
	r.Post("/upload", s.handleUploadVideo)
	r.Post("/upload/remote", s.handleCreateRemoteUpload)
	r.With(applog.QuietRequestLog).Get("/upload/remote", s.handleListRemoteUploads)
	r.Post("/upload/remote/{jobId}/cancel", s.handleCancelRemoteUpload)
}

// handleGetTheme 返回当前生效的主题。无需登录。响应永远是
// {"theme": "dark" | "light"}。
func (s *Server) handleGetTheme(w http.ResponseWriter, r *http.Request) {
	theme := "dark"
	if s.GetTheme != nil {
		if v := s.GetTheme(); v == "light" || v == "dark" {
			theme = v
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"theme": theme})
}

func (s *Server) previewsEnabled() bool {
	return s.PreviewEnabled == nil || s.PreviewEnabled()
}

func (s *Server) searchMatchDirectory() bool {
	return s != nil && s.SearchMatchDirectory != nil && s.SearchMatchDirectory()
}

func (s *Server) handleGetPreviewSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"previewEnabled": s.previewsEnabled()})
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	count, err := homeRecommendationCount(r)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}

	recommendationSession, persistentSession := s.homeSessionFromContext(r.Context())
	recommendationSession.requestMu.Lock()
	defer recommendationSession.requestMu.Unlock()

	items, roundVideoIDs, roundCursor, err := s.nextHomeRecommendationBatch(
		r.Context(),
		recommendationSession,
		count,
	)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	recommendationSession.roundVideoIDs = roundVideoIDs
	recommendationSession.roundCursor = roundCursor
	if persistentSession {
		s.touchHomeRecommendationSession(recommendationSession)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, mapVideos(items, s.previewsEnabled()))
}

func (s *Server) handleHomeLatest(w http.ResponseWriter, r *http.Request) {
	count, err := homeRecommendationCount(r)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}

	session, persistentSession := s.homeSessionFromContext(r.Context())
	session.latestRequestMu.Lock()
	defer session.latestRequestMu.Unlock()

	items, latestVideoIDs, latestCursor, err := s.nextHomeLatestBatch(
		r.Context(),
		session,
		count,
	)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	session.latestVideoIDs = latestVideoIDs
	session.latestCursor = latestCursor
	if persistentSession {
		s.touchHomeRecommendationSession(session)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, mapVideos(items, s.previewsEnabled()))
}

func (s *Server) homeSessionFromContext(ctx context.Context) (*homeRecommendationSession, bool) {
	if identity, ok := auth.SessionIdentityFromContext(ctx); ok {
		return s.homeRecommendationSession(identity), true
	}
	return &homeRecommendationSession{}, false
}

func homeRecommendationCount(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("count"))
	if raw == "" {
		return homePageSize, nil
	}
	count, err := strconv.Atoi(raw)
	if err != nil || count < 1 || count > homePageSize {
		return 0, errors.New("invalid home recommendation count")
	}
	return count, nil
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	params := s.publicListParams(r)
	items, total, err := s.Catalog.ListVideos(r.Context(), params)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, VideoListDTO{
		Items: mapVideos(items, s.previewsEnabled()),
		Total: total,
		Page:  params.Page,
		Size:  params.PageSize,
	})
}

// publicListParams is shared by the paginated compatibility endpoint and the
// snapshot feed so both expose the same filters and ordering semantics.
func (s *Server) publicListParams(r *http.Request) catalog.ListParams {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("size"))
	if size <= 0 {
		size = 24
	}
	sortKey := strings.TrimSpace(q.Get("sort"))
	switch sortKey {
	case "", catalog.SortRelevance, catalog.SortLatest, catalog.SortHot, catalog.SortRecent:
	default:
		sortKey = ""
	}
	return catalog.ListParams{
		Keyword:               strings.TrimSpace(q.Get("q")),
		MatchDirectory:        s.searchMatchDirectory(),
		Tag:                   strings.TrimSpace(q.Get("tag")),
		Sort:                  sortKey,
		Page:                  page,
		PageSize:              size,
		SkipTotal:             strings.EqualFold(q.Get("count"), "false"),
		PreferReadyThumbnails: sortKey == "" || sortKey == catalog.SortLatest,
	}
}

func (s *Server) handleVideoDetail(w http.ResponseWriter, r *http.Request) {
	id := routeParam(r, "id")
	v, err := s.availableVideo(r.Context(), id)
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	dto := mapVideo(v, s.previewsEnabled())
	dto.SourceLabel = s.videoSourceLabel(r.Context(), v)

	var userReaction catalog.VideoReaction
	if userID, ok := auth.UserIDFromContext(r.Context()); ok && s.Catalog != nil {
		if loaded, err := s.Catalog.UserReactionByVideoID(r.Context(), userID, v.ID); err == nil && loaded != catalog.VideoReactionNone {
			userReaction = loaded
		}
	}

	detail := VideoDetailDTO{
		VideoDTO:    dto,
		VideoSrc:    s.videoSource(v),
		PlaybackURL: playbackURL(v.ID),
		MediaType:   playbackMediaType(v),
		Poster:      thumbnailURL(v),
		EmbedURL:    fmt.Sprintf(`<iframe src="/embed/%s" width="640" height="360" frameborder="0" allowfullscreen></iframe>`, pathSegment(v.ID)),
		AuthorProfile: AuthorProfile{
			ID:     "author-" + v.Author,
			Name:   v.Author,
			Href:   "/author/" + v.Author,
			Badges: []string{},
		},
		CollectionCandidate: strings.TrimSpace(v.ParentID) != "",
		Reaction:            userReaction,
		CommentsList:        []Comment{},
	}
	// Reactions and editable metadata must stay fresh across detail navigations.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleVideoRecommendations(w http.ResponseWriter, r *http.Request) {
	v, err := s.availableVideo(r.Context(), routeParam(r, "id"))
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	related, err := s.pickRelatedVideos(r.Context(), v, 6)
	if err != nil {
		writeServiceUnavailable(w, r, "load video recommendations", err)
		return
	}
	// Recommendations are randomized per uncached request. Keep their cache
	// policy independent from the core detail resource.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, mapVideoSummaries(related, s.previewsEnabled()))
}

func (s *Server) handleVideoCollectionSummary(w http.ResponseWriter, r *http.Request) {
	v, err := s.availableVideo(r.Context(), routeParam(r, "id"))
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	summary, err := s.videoCollectionSummary(r.Context(), v)
	if err != nil {
		writeServiceUnavailable(w, r, "load video collection summary", err)
		return
	}
	if summary == nil {
		summary = &VideoCollectionSummary{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleVideoCollection(w http.ResponseWriter, r *http.Request) {
	v, err := s.availableVideo(r.Context(), routeParam(r, "id"))
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	summary, items, err := s.videoCollection(r.Context(), v)
	if err != nil {
		writeServiceUnavailable(w, r, "load video collection", err)
		return
	}
	if summary == nil {
		summary = &VideoCollectionSummary{}
		items = []*catalog.Video{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, VideoCollectionDTO{
		VideoCollectionSummary: *summary,
		Items: mapVideoCollectionItems(
			items,
			r.URL.Query().Get("preview") == "1",
			s.previewsEnabled(),
		),
	})
}

// videoCollection builds the complete directory-backed collection only for
// collection UIs. The detail endpoint never calls this full-object path.
func (s *Server) videoCollection(ctx context.Context, current *catalog.Video) (*VideoCollectionSummary, []*catalog.Video, error) {
	if current == nil || strings.TrimSpace(current.ParentID) == "" {
		return nil, nil, nil
	}
	items, err := s.Catalog.ListVisibleVideosByDirectory(ctx, current.DriveID, current.ParentID)
	if err != nil {
		return nil, nil, err
	}
	if len(items) < 2 {
		return nil, items, nil
	}
	type keyedItem struct {
		video *catalog.Video
		key   natural.Key
	}
	keyed := make([]keyedItem, len(items))
	for i, item := range items {
		if item != nil {
			keyed[i] = keyedItem{
				video: item,
				key:   natural.NewKey(item.FileName, item.Title, item.ID, item.CreatedAt),
			}
		}
	}
	sort.SliceStable(keyed, func(i, j int) bool {
		if keyed[i].video == nil || keyed[j].video == nil {
			return keyed[i].video != nil
		}
		return keyed[i].key.Compare(keyed[j].key) < 0
	})
	for i := range keyed {
		items[i] = keyed[i].video
	}
	currentIndex := 0
	for index, item := range items {
		if item != nil && item.ID == current.ID {
			currentIndex = index + 1
			break
		}
	}
	if currentIndex == 0 {
		return nil, items, nil
	}
	name := strings.TrimSpace(current.DirName)
	if name == "" {
		for _, item := range items {
			if item != nil && strings.TrimSpace(item.DirName) != "" {
				name = strings.TrimSpace(item.DirName)
				break
			}
		}
	}
	if name == "" {
		name = "同目录视频"
	}
	return &VideoCollectionSummary{
		Name:         name,
		Total:        len(items),
		CurrentIndex: currentIndex,
	}, items, nil
}

type collectionCacheKey struct {
	driveID  string
	parentID string
}

type cachedDirectoryCollection struct {
	total            int
	indexByID        map[string]int // videoID -> 1-based natural position
	firstNonEmptyDir string
}

const maxCollectionCacheEntries = 256

func (s *Server) lookupDirectoryCollection(
	ctx context.Context,
	driveID, parentID string,
) (*cachedDirectoryCollection, error) {
	ver := s.Catalog.CatalogVersion()
	key := collectionCacheKey{driveID: driveID, parentID: parentID}

	s.collectionCacheMu.RLock()
	if s.collectionCacheVersion == ver && s.collectionCache != nil {
		if entry, ok := s.collectionCache[key]; ok {
			s.collectionCacheMu.RUnlock()
			return entry, nil
		}
	}
	s.collectionCacheMu.RUnlock()

	items, err := s.Catalog.ListVisibleVideoCollectionOrderByDirectory(ctx, driveID, parentID)
	if err != nil {
		return nil, err
	}
	var entry *cachedDirectoryCollection
	if len(items) >= 2 {
		type keyedItem struct {
			id      string
			dirName string
			key     natural.Key
		}
		keyed := make([]keyedItem, len(items))
		for i, item := range items {
			keyed[i] = keyedItem{
				id:      item.ID,
				dirName: item.DirName,
				key:     natural.NewKey(item.FileName, item.Title, item.ID, item.CreatedAt),
			}
		}
		slices.SortFunc(keyed, func(a, b keyedItem) int {
			return a.key.Compare(b.key)
		})
		indexByID := make(map[string]int, len(keyed))
		firstDir := ""
		for i, item := range keyed {
			indexByID[item.id] = i + 1
			if firstDir == "" {
				if dirName := strings.TrimSpace(item.dirName); dirName != "" {
					firstDir = dirName
				}
			}
		}
		entry = &cachedDirectoryCollection{
			total:            len(keyed),
			indexByID:        indexByID,
			firstNonEmptyDir: firstDir,
		}
	}

	// Only cache when CatalogVersion did not change while querying.
	if s.Catalog.CatalogVersion() == ver {
		s.collectionCacheMu.Lock()
		if s.collectionCacheVersion != ver || s.collectionCache == nil {
			s.collectionCache = make(map[collectionCacheKey]*cachedDirectoryCollection, 16)
			s.collectionCacheVersion = ver
		} else if len(s.collectionCache) >= maxCollectionCacheEntries {
			clear(s.collectionCache)
		}
		s.collectionCache[key] = entry
		s.collectionCacheMu.Unlock()
	}
	return entry, nil
}

// videoCollectionSummary keeps collection ordering work outside the video
// detail request and hydrates only the fields needed for the summary.
func (s *Server) videoCollectionSummary(ctx context.Context, current *catalog.Video) (*VideoCollectionSummary, error) {
	if current == nil || strings.TrimSpace(current.ParentID) == "" {
		return nil, nil
	}
	entry, err := s.lookupDirectoryCollection(ctx, current.DriveID, current.ParentID)
	if err != nil || entry == nil {
		return nil, err
	}
	currentIndex, ok := entry.indexByID[current.ID]
	if !ok {
		return nil, nil
	}
	name := strings.TrimSpace(current.DirName)
	if name == "" {
		name = entry.firstNonEmptyDir
	}
	if name == "" {
		name = "同目录视频"
	}
	return &VideoCollectionSummary{
		Name:         name,
		Total:        entry.total,
		CurrentIndex: currentIndex,
	}, nil
}

func (s *Server) handleTags(w http.ResponseWriter, r *http.Request) {
	if err := r.Context().Err(); err != nil {
		return
	}
	now := time.Now()
	s.tagCacheMu.Lock()
	cacheVersion := s.tagCacheVersion
	if s.tagCache != nil && now.Before(s.tagCacheUntil) {
		out := make([]TagDTO, len(s.tagCache))
		copy(out, s.tagCache)
		s.tagCacheMu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
		return
	}
	if s.tagCacheInflight != nil && s.tagCacheFlightV == cacheVersion {
		flight := s.tagCacheInflight
		s.tagCacheMu.Unlock()
		select {
		case <-flight.done:
		case <-r.Context().Done():
			return
		}
		if flight.err != nil {
			writeErr(w, r, http.StatusInternalServerError, flight.err)
			return
		}
		out := make([]TagDTO, len(flight.out))
		copy(out, flight.out)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
		return
	}
	flight := &tagListFlight{done: make(chan struct{})}
	s.tagCacheInflight = flight
	s.tagCacheFlightV = cacheVersion
	s.tagCacheMu.Unlock()

	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	stats, err := s.Catalog.ListTags(loadCtx)
	cancel()
	var out []TagDTO
	if err == nil {
		out = make([]TagDTO, 0, len(stats))
		for _, stat := range stats {
			out = append(out, TagDTO{ID: stat.Label, Label: stat.Label, Count: stat.Count})
		}
	}
	flight.out = out
	flight.err = err
	close(flight.done)

	s.tagCacheMu.Lock()
	if s.tagCacheInflight == flight {
		s.tagCacheInflight = nil
	}
	if err == nil && cacheVersion == s.tagCacheVersion {
		cached := make([]TagDTO, len(out))
		copy(cached, out)
		s.tagCache = cached
		s.tagCacheUntil = now.Add(30 * time.Second)
	}
	s.tagCacheMu.Unlock()

	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUploadTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.Catalog.ListUserSelectableTags(r.Context())
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	out := make([]TagDTO, 0, len(tags))
	for _, tag := range tags {
		out = append(out, TagDTO{ID: tag.Label, Label: tag.Label, Count: tag.Count})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

type updateVideoTagsReq struct {
	Tags []string `json:"tags"`
}

func (s *Server) handleUpdateVideoTags(w http.ResponseWriter, r *http.Request) {
	id := routeParam(r, "id")
	var body updateVideoTagsReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}
	if err := s.Catalog.SetManualVideoTags(r.Context(), id, body.Tags); err != nil {
		if errors.Is(err, catalog.ErrUnknownTag) {
			writeErr(w, r, http.StatusBadRequest, err)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	s.InvalidateTagCache()
	v, err := s.Catalog.GetVideo(r.Context(), id)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, mapVideo(v, s.previewsEnabled()))
}

func (s *Server) handleLike(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		writeErr(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	id := routeParam(r, "id")
	mutation := s.beginUserProfileMutation(userID, s.shortsNow())
	result, err := s.Catalog.SetUserReaction(r.Context(), userID, id, catalog.VideoReactionLike)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, r, http.StatusNotFound, err)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	s.applyUserProfileReaction(r.Context(), userID, mutation, id, result.Previous, result.Reaction)
	writeJSON(w, http.StatusOK, map[string]any{"likes": result.Likes})
}

type setVideoReactionReq struct {
	// Deprecated: accepted for backward compatibility with older frontends and
	// ignored. Reactions are persisted per authenticated account.
	VisitID  string                `json:"visitId,omitempty"`
	Reaction catalog.VideoReaction `json:"reaction"`
}

func (s *Server) handleSetVideoReaction(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		writeErr(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	var body setVideoReactionReq
	decoder := json.NewDecoder(io.LimitReader(r.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErr(w, r, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}

	id := routeParam(r, "id")
	mutation := s.beginUserProfileMutation(userID, s.shortsNow())
	result, err := s.Catalog.SetUserReaction(r.Context(), userID, id, body.Reaction)
	if err != nil {
		switch {
		case errors.Is(err, catalog.ErrInvalidVideoReaction),
			errors.Is(err, catalog.ErrInvalidVideoReactionUserID):
			writeErr(w, r, http.StatusBadRequest, err)
		case errors.Is(err, sql.ErrNoRows):
			writeErr(w, r, http.StatusNotFound, err)
		default:
			writeErr(w, r, http.StatusInternalServerError, err)
		}
		return
	}
	s.applyUserProfileReaction(r.Context(), userID, mutation, id, result.Previous, result.Reaction)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

// handleUnlike clears the authenticated account's like without erasing a
// stored dislike suppression.
func (s *Server) handleUnlike(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		writeErr(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	id := routeParam(r, "id")
	mutation := s.beginUserProfileMutation(userID, s.shortsNow())
	result, err := s.Catalog.ClearUserLike(r.Context(), userID, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, r, http.StatusNotFound, err)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	s.applyUserProfileReaction(r.Context(), userID, mutation, id, result.Previous, result.Reaction)
	writeJSON(w, http.StatusOK, map[string]any{"likes": result.Likes})
}

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	id := routeParam(r, "id")
	views, err := s.Catalog.IncrementView(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, r, http.StatusNotFound, err)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": views})
}

func (s *Server) handleHideVideo(w http.ResponseWriter, r *http.Request) {
	id := routeParam(r, "id")
	var err error
	if s.OnHideVideo != nil {
		// 走拉黑逻辑：删记录 + 删本地封面/预览 + 写墓碑，保留网盘源文件。
		err = s.OnHideVideo(r.Context(), id)
	} else {
		err = s.Catalog.DeleteVideoGroup(r.Context(), id, catalog.VideoDeletionOptions{}, time.Time{}, nil, nil)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, r, http.StatusNotFound, err)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	s.InvalidateTagCache()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUploadVideo(w http.ResponseWriter, r *http.Request) {
	if s.LocalDir == "" {
		writeErr(w, r, http.StatusInternalServerError, errors.New("local storage is not configured"))
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, errors.New("video file is required"))
		return
	}
	defer file.Close()

	originalName := filepath.Base(strings.TrimSpace(header.Filename))
	ext := strings.ToLower(filepath.Ext(originalName))
	if _, ok := allowedUploadExtensions[ext]; !ok {
		writeErr(w, r, http.StatusBadRequest, fmt.Errorf("unsupported video extension: %s", ext))
		return
	}

	tags, err := s.canonicalUploadTags(r.Context(), uploadTagValues(r))
	if err != nil {
		status := http.StatusInternalServerError
		if isUploadTagValidationError(err) {
			status = http.StatusBadRequest
		}
		writeErr(w, r, status, err)
		return
	}

	now := time.Now()
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = uploadTitleFromFileName(originalName)
	}
	if err := videoname.ValidateUploadTitle(title, ext); err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}

	uploadID, err := newUploadID(now)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	storedName := videoname.UploadFileName(title, ext, uploadID, false)
	dst, err := s.localUploadFilePath(storedName)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}

	if _, statErr := os.Lstat(dst); statErr == nil {
		storedName = videoname.UploadFileName(title, ext, uploadID, true)
		dst, err = s.localUploadFilePath(storedName)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
	} else if !os.IsNotExist(statErr) {
		writeErr(w, r, http.StatusInternalServerError, statErr)
		return
	}
	partPath := dst + ".part"
	out, err := os.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		storedName = videoname.UploadFileName(title, ext, uploadID, true)
		dst, err = s.localUploadFilePath(storedName)
		if err == nil {
			partPath = dst + ".part"
			out, err = os.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		}
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	title = videoname.TitleFromFileName(storedName)
	size, copyErr := io.Copy(out, file)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusInternalServerError, copyErr)
		return
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusInternalServerError, closeErr)
		return
	}
	if size <= 0 {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusBadRequest, errors.New("uploaded video is empty"))
		return
	}
	if err := os.Chmod(partPath, 0o644); err != nil {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}

	// The potentially long request-body copy above writes an excluded .part
	// file. Only publication of the final file and its catalog rows needs to be
	// atomic with respect to a backup snapshot.
	persistence.RLock()
	mutationLocked := true
	defer func() {
		if mutationLocked {
			persistence.RUnlock()
		}
	}()
	if _, err := os.Lstat(dst); err == nil {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusConflict, errors.New("目标视频文件已存在，请重试"))
		return
	} else if !os.IsNotExist(err) {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	if err := os.Rename(partPath, dst); err != nil {
		_ = os.Remove(partPath)
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}

	video := &catalog.Video{
		ID:            localUploadDriveID + "-" + uploadID,
		DriveID:       localUploadDriveID,
		FileID:        storedName,
		FileName:      storedName,
		Title:         title,
		Size:          size,
		Ext:           strings.TrimPrefix(ext, "."),
		PreviewStatus: "pending",
		PublishedAt:   now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.Catalog.UpsertVideo(r.Context(), video); err != nil {
		_ = os.Remove(dst)
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	if len(tags) > 0 {
		if err := s.Catalog.SetManualVideoTags(r.Context(), video.ID, tags); err != nil {
			_ = os.Remove(dst)
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
		s.InvalidateTagCache()
		if saved, err := s.Catalog.GetVideo(r.Context(), video.ID); err == nil {
			video = saved
		}
	}
	persistence.RUnlock()
	mutationLocked = false
	if s.OnVideoUploaded != nil {
		s.OnVideoUploaded(video)
	}
	writeJSON(w, http.StatusCreated, mapVideo(video, s.previewsEnabled()))
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	driveID := routeParam(r, "driveID")
	fileID := routeWildcardParam(r, "*")
	s.Proxy.ServeStream(w, r, driveID, fileID)
}

func (s *Server) handleVideoSubtitles(w http.ResponseWriter, r *http.Request) {
	v, ok := s.visibleVideo(w, r, routeParam(r, "id"))
	if !ok {
		return
	}
	subs, err := s.loadVideoSubtitles(r.Context(), v)
	if err != nil {
		writeErr(w, r, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, mapSubtitles(v.ID, subs))
}

func (s *Server) handleSubtitleFile(w http.ResponseWriter, r *http.Request) {
	v, ok := s.visibleVideo(w, r, routeParam(r, "id"))
	if !ok {
		return
	}
	index, err := strconv.Atoi(routeParam(r, "index"))
	if err != nil || index < 0 {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid subtitle index"))
		return
	}
	s.serveSubtitleSelection(w, r, v, index)
}

func (s *Server) visibleVideo(w http.ResponseWriter, r *http.Request, id string) (*catalog.Video, bool) {
	v, err := s.videoByPublicID(r.Context(), id)
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return nil, false
	}
	if v.Hidden {
		writeErr(w, r, http.StatusNotFound, sql.ErrNoRows)
		return nil, false
	}
	return v, true
}

func (s *Server) handleUploadedVideo(w http.ResponseWriter, r *http.Request) {
	videoID := routeParam(r, "videoID")
	v, err := s.videoByPublicID(r.Context(), videoID)
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	if v.Hidden || v.DriveID != localUploadDriveID {
		http.NotFound(w, r)
		return
	}
	s.serveUploadedVideo(w, r, v)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	videoID := routeParam(r, "videoID")
	v, err := s.videoByPublicID(r.Context(), videoID)
	if err != nil {
		writeCatalogLookupError(w, r, err)
		return
	}
	s.servePreviewVideo(w, r, v)
}

func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	videoID := routeParam(r, "videoID")
	if s.Catalog != nil {
		resolvedID, err := s.Catalog.ResolveVideoID(r.Context(), videoID)
		if err != nil {
			writeCatalogLookupError(w, r, err)
			return
		}
		videoID = resolvedID
	}
	s.serveVideoThumb(w, r, videoID)
}

// ---------- helpers ----------

// mapVideo links the teaser only when previews is true, which callers derive
// from the global preview switch.
func mapVideo(v *catalog.Video, previews bool) VideoDTO {
	badges := v.Badges
	if badges == nil {
		badges = []string{}
	}
	tags := v.Tags
	if tags == nil {
		tags = []string{}
	}
	return VideoDTO{
		ID:              v.ID,
		Href:            "/video/" + pathSegment(v.ID),
		Title:           v.Title,
		Thumbnail:       thumbnailURL(v),
		PreviewSrc:      previewSrc(v.ID, v.PreviewUpdatedAt, previews),
		PreviewDuration: 12,
		PreviewStrategy: "teaser-file",
		Duration:        formatDuration(v.DurationSeconds),
		DurationSeconds: v.DurationSeconds,
		Badges:          badges,
		Author:          v.Author,
		Views:           v.Views,
		Favorites:       v.Favorites,
		Comments:        v.Comments,
		Likes:           v.Likes,
		Dislikes:        v.Dislikes,
		PublishedAt:     v.PublishedAt.Format("2006-01-02"),
		Tags:            tags,
	}
}

func (s *Server) loadVideoSubtitles(ctx context.Context, v *catalog.Video) ([]subtitles.Subtitle, error) {
	if v == nil || s.SubtitleClient == nil {
		return []subtitles.Subtitle{}, nil
	}
	request := subtitles.Request{
		FileID:          v.FileID,
		FileName:        v.FileName,
		LookupNames:     subtitleLookupAliases(v),
		ContentHash:     v.ContentHash,
		SampledSHA256:   v.SampledSHA256,
		DurationSeconds: v.DurationSeconds,
	}
	cacheKey := subtitleCacheKey(v, request)
	if subs, ok := s.cachedSubtitles(cacheKey); ok {
		return subs, nil
	}
	subs, err := s.SubtitleClient.Subtitles(ctx, request)
	if err != nil {
		// Subtitle lookup is best effort. Authentication changes, timeouts, rate
		// limits, and malformed upstream responses must never interrupt playback.
		subs = []subtitles.Subtitle{}
	}
	subs = filterSupportedSubtitles(subs, v.DurationSeconds)
	s.cacheSubtitles(cacheKey, v.ID, subs)
	return cloneSubtitles(subs), nil
}

func subtitleLookupAliases(v *catalog.Video) []string {
	if v == nil {
		return nil
	}
	for _, candidate := range []string{v.FileName, v.ID, v.Title} {
		if code := tagging.FindSubtitleAVCode(candidate); code != "" {
			return []string{code}
		}
	}
	return nil
}

func subtitleCacheKey(v *catalog.Video, req subtitles.Request) string {
	return strings.Join([]string{
		v.ID, v.DriveID, req.FileID, req.FileName,
		strings.Join(req.LookupNames, "\x1f"), req.ContentHash, req.SampledSHA256,
		strconv.Itoa(req.DurationSeconds),
	}, "\x00")
}

func (s *Server) subtitleNow() time.Time {
	if s.subtitleCacheNow != nil {
		return s.subtitleCacheNow()
	}
	return time.Now()
}

func (s *Server) cachedSubtitles(key string) ([]subtitles.Subtitle, bool) {
	now := s.subtitleNow()
	s.subtitleCacheMu.Lock()
	defer s.subtitleCacheMu.Unlock()
	entry, ok := s.subtitleCache[key]
	if !ok || !now.Before(entry.expires) {
		if ok {
			delete(s.subtitleCache, key)
		}
		return nil, false
	}
	return cloneSubtitles(entry.subs), true
}

func (s *Server) cacheSubtitles(key, videoID string, subs []subtitles.Subtitle) {
	now := s.subtitleNow()
	ttl := 5 * time.Minute
	if len(subs) == 0 {
		ttl = time.Minute
	}
	s.subtitleCacheMu.Lock()
	defer s.subtitleCacheMu.Unlock()
	if s.subtitleCache == nil {
		s.subtitleCache = make(map[string]subtitleCacheEntry)
	}
	for existingKey, entry := range s.subtitleCache {
		if !now.Before(entry.expires) {
			delete(s.subtitleCache, existingKey)
		}
	}
	if len(s.subtitleCache) >= 2048 {
		var oldestKey string
		var oldest time.Time
		for existingKey, entry := range s.subtitleCache {
			if oldestKey == "" || entry.created.Before(oldest) {
				oldestKey, oldest = existingKey, entry.created
			}
		}
		delete(s.subtitleCache, oldestKey)
	}
	s.subtitleCache[key] = subtitleCacheEntry{videoID: videoID, subs: cloneSubtitles(subs), expires: now.Add(ttl), created: now}
}

func (s *Server) invalidateSubtitleCache(videoID string) {
	s.subtitleCacheMu.Lock()
	defer s.subtitleCacheMu.Unlock()
	for key, entry := range s.subtitleCache {
		if entry.videoID == videoID {
			delete(s.subtitleCache, key)
		}
	}
}

func cloneSubtitles(subs []subtitles.Subtitle) []subtitles.Subtitle {
	out := make([]subtitles.Subtitle, len(subs))
	copy(out, subs)
	return out
}

func filterSupportedSubtitles(subs []subtitles.Subtitle, videoDuration int) []subtitles.Subtitle {
	out := make([]subtitles.Subtitle, 0, len(subs))
	for _, sub := range subs {
		if subtitlePlayerType(sub.Ext) == "" {
			continue
		}
		if strings.TrimSpace(sub.URL) == "" {
			continue
		}
		if !subtitles.DurationCompatible(videoDuration, sub.DurationSeconds) {
			continue
		}
		out = append(out, sub)
	}
	sort.SliceStable(out, func(i, j int) bool {
		iGroup, iDelta := subtitleDurationOrder(out[i].DurationSeconds, videoDuration)
		jGroup, jDelta := subtitleDurationOrder(out[j].DurationSeconds, videoDuration)
		if iGroup != jGroup {
			return iGroup < jGroup
		}
		if iDelta != jDelta {
			return iDelta < jDelta
		}
		iLanguage := subtitleLanguageOrder(out[i])
		jLanguage := subtitleLanguageOrder(out[j])
		if iLanguage != jLanguage {
			return iLanguage < jLanguage
		}
		return subtitleOrderKey(out[i]) < subtitleOrderKey(out[j])
	})
	return out
}

func subtitleDurationOrder(subtitleDuration, videoDuration int) (group, delta int) {
	if videoDuration <= 0 {
		return 0, 0
	}
	if subtitleDuration <= 0 {
		return 1, 0
	}
	delta = subtitleDuration - videoDuration
	if delta < 0 {
		delta = -delta
	}
	if subtitles.DurationCompatible(videoDuration, subtitleDuration) {
		return 0, delta
	}
	return 2, delta
}

func subtitleLanguageOrder(sub subtitles.Subtitle) int {
	language := strings.ToLower(strings.TrimSpace(sub.Language))
	language = strings.ReplaceAll(language, "_", "-")
	if language == "zh" || strings.HasPrefix(language, "zh-") || language == "zho" || language == "chi" || language == "cmn" {
		return 0
	}
	if language != "" {
		return 3
	}
	name := strings.ToLower(strings.TrimSpace(sub.Name))
	if strings.Contains(name, "中文") || strings.Contains(name, "中字") || strings.Contains(name, "简体") || strings.Contains(name, "繁体") ||
		strings.Contains(name, "zh-cn") || strings.Contains(name, "zh_cn") || strings.Contains(name, "zh-tw") || strings.Contains(name, "zh_tw") ||
		subtitleNameHasMarker(name, "chs") || subtitleNameHasMarker(name, "cht") {
		return 1
	}
	return 2
}

func subtitleNameHasMarker(name, marker string) bool {
	for _, field := range strings.FieldsFunc(name, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if field == marker {
			return true
		}
	}
	return false
}

func subtitleOrderKey(sub subtitles.Subtitle) string {
	rawURL := strings.TrimSpace(sub.URL)
	if parsed, err := url.Parse(rawURL); err == nil {
		parsed.RawQuery = ""
		parsed.Fragment = ""
		rawURL = parsed.String()
	}
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(sub.Language)),
		strings.ToLower(strings.TrimSpace(sub.Name)),
		normalizeSubtitleExt(sub.Ext),
		strconv.Itoa(sub.Source),
		strings.TrimSpace(sub.SourceLabel),
		strings.TrimSpace(sub.ID),
		rawURL,
	}, "\x00")
}

func mapSubtitles(videoID string, subs []subtitles.Subtitle) []SubtitleDTO {
	out := make([]SubtitleDTO, 0, len(subs))
	for index, sub := range subs {
		ext := normalizeSubtitleExt(sub.Ext)
		typ := subtitlePlayerType(ext)
		if typ == "" {
			continue
		}
		label := subtitleLabel(sub, index)
		out = append(out, SubtitleDTO{
			Name:     strings.TrimSpace(sub.Name),
			Label:    label,
			Language: strings.TrimSpace(sub.Language),
			Ext:      ext,
			Type:     typ,
			URL:      fmt.Sprintf("/p/subtitle/%s/%d", pathSegment(videoID), index),
			Source:   strings.TrimSpace(sub.SourceLabel),
		})
	}
	return out
}

func subtitleLabel(sub subtitles.Subtitle, index int) string {
	parts := make([]string, 0, 3)
	if lang := strings.TrimSpace(sub.Language); lang != "" {
		parts = append(parts, lang)
	}
	if name := strings.TrimSpace(sub.Name); name != "" {
		parts = append(parts, name)
	}
	if ext := normalizeSubtitleExt(sub.Ext); ext != "" {
		parts = append(parts, strings.ToUpper(ext))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("字幕 %d", index+1)
	}
	return strings.Join(parts, " · ")
}

func subtitlePlayerType(ext string) string {
	switch normalizeSubtitleExt(ext) {
	case "vtt":
		return "vtt"
	case "srt":
		return "srt"
	case "ass", "ssa":
		return "ass"
	default:
		return ""
	}
}

func subtitleContentType(ext string) string {
	switch subtitlePlayerType(ext) {
	case "vtt":
		return "text/vtt; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

func normalizeSubtitleExt(ext string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
}

func previewSrc(videoID string, updatedAt time.Time, previews bool) string {
	if !previews {
		return ""
	}
	return previewURLFor(videoID, updatedAt)
}

func previewURLFor(videoID string, updatedAt time.Time) string {
	base := "/p/preview/" + pathSegment(videoID)
	if updatedAt.IsZero() {
		return base
	}
	return base + "?v=" + strconv.FormatInt(updatedAt.UnixMilli(), 10)
}

func thumbnailURL(v *catalog.Video) string {
	return thumbnailURLFor(v.ID, v.ThumbnailURL, v.ThumbnailUpdatedAt)
}

func thumbnailURLFor(videoID, thumbnail string, updatedAt time.Time) string {
	base := strings.TrimSpace(thumbnail)
	if base == "" {
		return ""
	}
	if thumbnailURLMatchesVideoID(base, videoID) {
		base = "/p/thumb/" + pathSegment(videoID)
	}
	if !strings.HasPrefix(base, "/p/thumb/") || updatedAt.IsZero() {
		return base
	}
	return base + "?v=" + strconv.FormatInt(updatedAt.UnixMilli(), 10)
}

func (s *Server) videoSource(v *catalog.Video) string {
	src, _ := s.videoSourceAndSize(v)
	return src
}

// playbackMediaType describes the original resource selected by videoSource.
// Leave containers such as .mov untyped: browsers answer canPlayType("video/quicktime")
// with "" even though they can often decode the stream, so players should attempt
// playback and fall back on actual decode errors instead of rejecting the source upfront.
func playbackMediaType(v *catalog.Video) string {
	if v == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v.Ext), ".")) {
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "ogv", "ogg":
		return "video/ogg"
	case "ts", "mts", "m2ts":
		return "video/mp2t"
	default:
		return ""
	}
}

// videoSourceAndSize 返回原始播放资源的地址和字节数。
func (s *Server) videoSourceAndSize(v *catalog.Video) (string, int64) {
	if v.DriveID == localUploadDriveID {
		return "/p/upload/" + pathSegment(v.ID), v.Size
	}
	if driveID, fileID, ok := videoStreamTarget(v); ok {
		return fmt.Sprintf("/p/stream/%s/%s", pathSegment(driveID), pathSegment(fileID)), v.Size
	}
	return fmt.Sprintf("/p/stream/%s/%s", pathSegment(v.DriveID), pathSegment(v.FileID)), v.Size
}

// videoStreamTarget returns the original drive/file pair used by the
// browser-facing /p/stream URL.
func videoStreamTarget(v *catalog.Video) (driveID, fileID string, ok bool) {
	if v == nil || v.DriveID == localUploadDriveID || v.DriveID == "" {
		return "", "", false
	}
	fileID = v.FileID
	if fileID == "" {
		return "", "", false
	}
	return v.DriveID, fileID, true
}

// videoSource 兼容旧调用点，没有 server context 时按之前逻辑回退到 /p/stream。
// 内部新增的代码请使用 (*Server).videoSource。
func videoSource(v *catalog.Video) string {
	if v.DriveID == localUploadDriveID {
		return "/p/upload/" + pathSegment(v.ID)
	}
	return fmt.Sprintf("/p/stream/%s/%s", pathSegment(v.DriveID), pathSegment(v.FileID))
}

func pathSegment(value string) string {
	return url.PathEscape(value)
}

func routeParam(r *http.Request, key string) string {
	value := chi.URLParam(r, key)
	if value == "" {
		return ""
	}
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}

func routeWildcardParam(r *http.Request, key string) string {
	value := chi.URLParam(r, key)
	if value == "" {
		return ""
	}
	value = strings.TrimPrefix(value, "/")
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}

func thumbnailURLMatchesVideoID(value, videoID string) bool {
	if !strings.HasPrefix(value, "/p/thumb/") {
		return false
	}
	tail := strings.TrimPrefix(value, "/p/thumb/")
	if idx := strings.IndexByte(tail, '?'); idx >= 0 {
		tail = tail[:idx]
	}
	if tail == videoID {
		return true
	}
	decoded, err := url.PathUnescape(tail)
	return err == nil && decoded == videoID
}

// Built-in upload storage is mounted by the application and intentionally has
// no configured drive row. Resolve it before looking up external drives.
func (s *Server) videoSourceLabel(ctx context.Context, v *catalog.Video) string {
	if v.DriveID == localUploadDriveID || v.DriveID == catalog.TelegramLocalDriveID {
		return driveKindLabel(localUploadDriveID)
	}
	if kind, exists, _, err := s.lookupDriveKind(ctx, v.DriveID); err == nil && exists {
		return driveKindLabel(kind)
	}
	return ""
}

func driveKindLabel(kind string) string {
	switch kind {
	case "quark":
		return "夸克网盘"
	case "p115":
		return "115网盘"
	case "p123":
		return "123网盘"
	case "pikpak":
		return "PikPak"
	case "wopan":
		return "联通网盘"
	case "yun139":
		return "移动网盘"
	case "guangyapan":
		return "光鸭网盘"
	case "onedrive":
		return "OneDrive"
	case "googledrive":
		return "Google Drive"
	case "webdav":
		return "WebDAV"
	case localstorage.Kind, localUploadDriveID:
		return "本地存储"
	default:
		return kind
	}
}

func (s *Server) localUploadFilePath(fileID string) (string, error) {
	if strings.TrimSpace(fileID) == "" || filepath.Base(fileID) != fileID {
		return "", errors.New("invalid upload file id")
	}
	root := s.localUploadDir()
	if root == "" {
		return "", errors.New("local upload storage is not configured")
	}
	path := filepath.Join(root, fileID)
	cleanPath, ok := localpath.Within(root, path)
	if !ok {
		return "", errors.New("invalid upload file id")
	}
	return cleanPath, nil
}

func (s *Server) localUploadDir() string {
	if s.UploadDir != "" {
		return s.UploadDir
	}
	if s.LocalDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.LocalDir), "uploads")
}

func uploadTagValues(r *http.Request) []string {
	if r.MultipartForm == nil {
		return nil
	}
	values := append([]string{}, r.MultipartForm.Value["tags"]...)
	values = append(values, r.MultipartForm.Value["tag"]...)
	return values
}

func uploadTitleFromFileName(fileName string) string {
	name := strings.TrimSpace(filepath.Base(fileName))
	ext := filepath.Ext(name)
	if ext != "" {
		if trimmed := strings.TrimSuffix(name, ext); strings.TrimSpace(trimmed) != "" {
			return trimmed
		}
	}
	if name != "" {
		return name
	}
	return "upload-" + time.Now().Format("20060102150405")
}

func parseUploadTags(values []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, label := range splitUploadTags(value) {
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			out = append(out, label)
		}
	}
	return out
}

func (s *Server) canonicalUploadTags(ctx context.Context, values []string) ([]string, error) {
	tags := parseUploadTags(values)
	if len(tags) == 0 {
		return tags, nil
	}
	if s.Catalog == nil {
		return nil, errors.New("catalog is not configured")
	}
	canonicalTags := make([]string, 0, len(tags))
	for _, tag := range tags {
		label, ok, err := s.Catalog.LookupUserSelectableTagLabel(ctx, tag)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, uploadTagValidationError{
				fmt.Errorf("unknown upload tag: %s", tag),
			}
		}
		canonicalTags = append(canonicalTags, label)
	}
	return canonicalTags, nil
}

type uploadTagValidationError struct {
	error
}

func isUploadTagValidationError(err error) bool {
	var target uploadTagValidationError
	return errors.As(err, &target)
}

func splitUploadTags(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool {
		switch r {
		case ',', '，', ';', '；', '\n', '\r', '\t', ' ':
			return true
		default:
			return false
		}
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if label := strings.TrimSpace(field); label != "" {
			out = append(out, label)
		}
	}
	return out
}

func newUploadID(now time.Time) (string, error) {
	var suffix [6]byte
	if _, err := crand.Read(suffix[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("upload-%d-%s", now.UnixNano(), hex.EncodeToString(suffix[:])), nil
}

func mapVideos(vs []*catalog.Video, previews bool) []VideoDTO {
	out := make([]VideoDTO, 0, len(vs))
	for _, v := range vs {
		out = append(out, mapVideo(v, previews))
	}
	return out
}

func mapVideoSummaries(videos []*catalog.VideoSummary, previews bool) []VideoCardDTO {
	out := make([]VideoCardDTO, 0, len(videos))
	for _, video := range videos {
		badges := video.Badges
		if badges == nil {
			badges = []string{}
		}
		out = append(out, VideoCardDTO{
			ID:              video.ID,
			Href:            "/video/" + pathSegment(video.ID),
			Title:           video.Title,
			Thumbnail:       thumbnailURLFor(video.ID, video.ThumbnailURL, video.ThumbnailUpdatedAt),
			PreviewSrc:      previewSrc(video.ID, video.PreviewUpdatedAt, previews),
			PreviewDuration: 12,
			PreviewStrategy: "teaser-file",
			Duration:        formatDuration(video.DurationSeconds),
			DurationSeconds: video.DurationSeconds,
			Badges:          badges,
			Author:          video.Author,
			Views:           video.Views,
			Favorites:       video.Favorites,
			Comments:        video.Comments,
			Likes:           video.Likes,
			Dislikes:        video.Dislikes,
			PublishedAt:     video.PublishedAt.Format("2006-01-02"),
		})
	}
	return out
}

func mapVideoCollectionItems(videos []*catalog.Video, includePreview, previews bool) []VideoCollectionItemDTO {
	items := make([]VideoCollectionItemDTO, 0, len(videos))
	for _, video := range videos {
		if video == nil {
			continue
		}
		item := VideoCollectionItemDTO{
			ID:              video.ID,
			Href:            "/video/" + pathSegment(video.ID),
			Title:           video.Title,
			Thumbnail:       thumbnailURL(video),
			Duration:        formatDuration(video.DurationSeconds),
			DurationSeconds: video.DurationSeconds,
			Views:           video.Views,
			PublishedAt:     video.PublishedAt.Format("2006-01-02"),
		}
		if includePreview {
			src := previewSrc(video.ID, video.PreviewUpdatedAt, previews)
			item.PreviewSrc = &src
		}
		items = append(items, item)
	}
	return items
}

func formatDuration(sec int) string {
	if sec <= 0 {
		return "00:00"
	}
	m := sec / 60
	s := sec % 60
	return fmt.Sprintf("%02d:%02d", m, s)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	if code >= http.StatusBadRequest {
		switch value := body.(type) {
		case map[string]string:
			if value["code"] == "" && value["error"] != "" {
				value["code"] = httpapi.Code(code)
			}
		case map[string]any:
			if _, ok := value["error"]; ok && value["code"] == nil {
				value["code"] = httpapi.Code(code)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, r *http.Request, code int, err error) {
	if code >= http.StatusInternalServerError {
		if r.Context().Err() != nil {
			applog.Warn(r.Context(), "HTTP request canceled", err, "component", applog.ComponentAPI, "stage", r.Method+" "+r.URL.Path)
			return
		}
		applog.Error(r.Context(), "HTTP request failed", err, "component", applog.ComponentAPI, "stage", r.Method+" "+r.URL.Path)
	}
	httpapi.Error(w, err.Error(), code)
}

func writeCatalogLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, sql.ErrNoRows)
		return
	}
	writeServiceUnavailable(w, r, "query catalog", err)
}

func writeServiceUnavailable(w http.ResponseWriter, r *http.Request, operation string, err error) {
	if r.Context().Err() != nil {
		return
	}
	applog.Error(r.Context(), "Service unavailable", err, "component", applog.ComponentAPI, "stage", operation+" "+r.Method+" "+r.URL.Path)
	httpapi.Error(w, "service temporarily unavailable", http.StatusServiceUnavailable)
}
