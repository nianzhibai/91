package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

const (
	maxShortsEventsBodyBytes = 32 << 10
	maxShortsEventsBatchSize = 32
)

type shortsEventInput struct {
	VideoID    string                     `json:"videoId"`
	Source     string                     `json:"source,omitempty"`
	Kind       catalog.UserVideoEventKind `json:"kind"`
	WatchMS    int64                      `json:"watchMs"`
	DurationMS int64                      `json:"durationMs,omitempty"`
	LoopCount  int                        `json:"loopCount,omitempty"`
}

type shortsEventsRequest struct {
	Events []shortsEventInput `json:"events"`
}

type shortsEventsResponse struct {
	Accepted int `json:"accepted"`
}

type shortsSeenResetResponse struct {
	Cleared int `json:"cleared"`
}

// handleShortsEvents accepts batched playback telemetry from the shorts player
// and persists positive/cooldown signals scoped to the authenticated account.
func (s *Server) handleShortsEvents(w http.ResponseWriter, r *http.Request) {
	var body shortsEventsRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxShortsEventsBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts events payload"))
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErr(w, r, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}
	if len(body.Events) > maxShortsEventsBatchSize {
		writeErr(w, r, http.StatusBadRequest, errors.New("too many shorts events in one batch"))
		return
	}

	inputs := make([]catalog.UserVideoEventInput, 0, len(body.Events))
	now := s.shortsNow()
	for _, ev := range body.Events {
		videoID := strings.TrimSpace(ev.VideoID)
		if videoID == "" || len(videoID) > 128 {
			writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts event videoId"))
			return
		}
		if !ev.Kind.Valid() {
			writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts event kind"))
			return
		}
		source := strings.TrimSpace(ev.Source)
		if !catalog.ValidUserVideoEventSource(source) {
			writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts event source"))
			return
		}
		if source == "" {
			source = catalog.UserVideoEventSourceShorts
		}
		if ev.WatchMS < 0 || ev.DurationMS < 0 || ev.LoopCount < 0 {
			writeErr(w, r, http.StatusBadRequest, errors.New("invalid shorts event metrics"))
			return
		}
		inputs = append(inputs, catalog.UserVideoEventInput{
			VideoID:    videoID,
			Source:     source,
			Kind:       ev.Kind,
			WatchMS:    ev.WatchMS,
			DurationMS: ev.DurationMS,
			LoopCount:  ev.LoopCount,
			CreatedAt:  now,
		})
	}

	accepted := 0
	if userID, ok := auth.UserIDFromContext(r.Context()); ok && len(inputs) > 0 && s.Catalog != nil {
		mutation := s.beginUserProfileMutation(userID, now)
		persisted, err := s.Catalog.RecordUserVideoEvents(r.Context(), userID, inputs, now)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
		accepted = len(persisted)
		if accepted > 0 {
			s.applyUserProfileWatchEvents(r.Context(), userID, mutation, persisted, now)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, shortsEventsResponse{Accepted: accepted})
}

// handleShortsSeenStats returns the authenticated account's progress through
// the current shorts seen cycle (eligible non-disliked videos vs. seen count).
func (s *Server) handleShortsSeenStats(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		writeErr(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	if s.Catalog == nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, catalog.ShortsSeenStats{})
		return
	}
	stats, err := s.Catalog.GetShortsSeenStats(r.Context(), userID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, stats)
}

// handleShortsSeenReset clears the authenticated account's current-cycle seen
// videos while preserving watch-event interest profiles and reactions, and
// invalidates active recommend/random snapshots owned by that account.
func (s *Server) handleShortsSeenReset(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		writeErr(w, r, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	cleared := 0
	if s.Catalog != nil {
		var err error
		cleared, err = s.Catalog.ResetUserVideoSeen(r.Context(), userID)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, err)
			return
		}
	}
	s.evictUserShortsFeeds(userID, true)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, shortsSeenResetResponse{Cleared: cleared})
}
