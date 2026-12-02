package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDriveGenerationRouteReportsActualOutcomes(t *testing.T) {
	for _, state := range []string{"started", "busy", "ready"} {
		t.Run(state, func(t *testing.T) {
			server, router := newDriveSnapshotServer(t)
			want := DriveGenerationResult{State: state, Message: "generation result"}
			server.OnDriveGenerationRequested = func(ctx context.Context, driveID string) (DriveGenerationResult, error) {
				if ctx == nil || driveID != "a" {
					t.Fatalf("request = %q", driveID)
				}
				return want, nil
			}
			req := httptest.NewRequest(http.MethodPost, "/admin/api/drives/a/generate", nil)
			req.AddCookie(&http.Cookie{Name: "vs_admin", Value: "admin-token"})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			status := http.StatusOK
			if state == "started" {
				status = http.StatusAccepted
			}
			var got DriveGenerationResult
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != status || got != want {
				t.Fatalf("response = %d %s, err=%v", response.Code, response.Body.String(), err)
			}
		})
	}
}

func TestDriveGenerationRouteIgnoresDisabledPreviewSwitch(t *testing.T) {
	server, router := newDriveSnapshotServer(t)
	server.PreviewEnabled = func() bool { return false }
	called := ""
	server.OnDriveGenerationRequested = func(_ context.Context, driveID string) (DriveGenerationResult, error) {
		called = driveID
		return DriveGenerationResult{State: "started", Message: "已触发资源生成"}, nil
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/drives/a/generate", nil)
	req.AddCookie(&http.Cookie{Name: "vs_admin", Value: "admin-token"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted || called != "a" {
		t.Fatalf("response = %d %s, called = %q", response.Code, response.Body.String(), called)
	}
}

func TestDriveGenerationDoesNotAcknowledgeUnavailableOrFailedRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		hook   bool
		status int
	}{
		{"unavailable", nil, false, http.StatusServiceUnavailable},
		{"missing drive", sql.ErrNoRows, true, http.StatusNotFound},
		{"failed preparation", errors.New("cannot prepare generation"), true, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &AdminServer{}
			if tc.hook {
				server.OnDriveGenerationRequested = func(context.Context, string) (DriveGenerationResult, error) {
					return DriveGenerationResult{}, tc.err
				}
			}
			router := chi.NewRouter()
			router.Post("/drives/{id}/generate", server.handleGenerateDrive)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/drives/a/generate", nil))
			if response.Code != tc.status {
				t.Fatalf("response = %d %s", response.Code, response.Body.String())
			}
		})
	}
}
