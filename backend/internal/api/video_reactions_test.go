package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestHandleSetVideoReactionReturnsAuthoritativeState(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedAPIReactionVideo(t, cat, "video-1")
	userID, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)

	call := func(payload map[string]string) VideoReactionResponse {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("encode request: %v", err)
		}
		req := httptest.NewRequest(
			http.MethodPut,
			"/api/video/video-1/reaction",
			bytes.NewReader(body),
		)
		req = req.WithContext(auth.WithUserID(req.Context(), userID))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("reaction %v status = %d, body = %s", payload, rr.Code, rr.Body.String())
		}
		var got VideoReactionResponse
		if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return got
	}

	// Legacy visitId values are accepted and ignored for backward compatibility.
	liked := call(map[string]string{"visitId": "short", "reaction": "like"})
	if liked.Reaction != "like" || liked.Likes != 1 || liked.Dislikes != 0 {
		t.Fatalf("liked response = %#v", liked)
	}
	disliked := call(map[string]string{"reaction": "dislike"})
	if disliked.Reaction != "dislike" || disliked.Likes != 0 || disliked.Dislikes != 1 {
		t.Fatalf("disliked response = %#v", disliked)
	}
	cleared := call(map[string]string{"reaction": "none"})
	if cleared.Reaction != "none" || cleared.Likes != 0 || cleared.Dislikes != 0 {
		t.Fatalf("cleared response = %#v", cleared)
	}
}

func TestHandleSetVideoReactionValidatesRequestAndRequiresAuth(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	seedAPIReactionVideo(t, cat, "video-1")
	userID, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	router.Post("/api/video/{id}/like", srv.handleLike)
	router.Delete("/api/video/{id}/like", srv.handleUnlike)

	// Unauthenticated callers must get 401 rather than falling back to anonymous counters.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPut, "/api/video/video-1/reaction", `{"reaction":"like"}`},
		{http.MethodPost, "/api/video/video-1/like", ``},
		{http.MethodDelete, "/api/video/video-1/like", ``},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without userID status = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	tests := []struct {
		name string
		id   string
		body string
		want int
	}{
		{
			name: "malformed json",
			id:   "video-1",
			body: `{`,
			want: http.StatusBadRequest,
		},
		{
			name: "invalid reaction",
			id:   "video-1",
			body: `{"reaction":"love"}`,
			want: http.StatusBadRequest,
		},
		{
			name: "trailing json object",
			id:   "video-1",
			body: `{"reaction":"like"}{}`,
			want: http.StatusBadRequest,
		},
		{
			name: "missing video",
			id:   "missing-video",
			body: `{"reaction":"like"}`,
			want: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodPut,
				"/api/video/"+tt.id+"/reaction",
				bytes.NewBufferString(tt.body),
			)
			req = req.WithContext(auth.WithUserID(req.Context(), userID))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d; body = %s", rr.Code, tt.want, rr.Body.String())
			}
		})
	}
}

type VideoReactionResponse struct {
	Reaction string `json:"reaction"`
	Likes    int    `json:"likes"`
	Dislikes int    `json:"dislikes"`
}

func seedAPIReactionVideo(t *testing.T, cat *catalog.Catalog, id string) {
	t.Helper()
	now := time.Now()
	if err := cat.UpsertVideo(context.Background(), &catalog.Video{
		ID:          id,
		DriveID:     "drive-1",
		FileID:      "file-1",
		Title:       "API reaction test",
		PublishedAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("seed video: %v", err)
	}
}
