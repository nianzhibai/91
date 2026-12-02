package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/httpapi"
)

type DriveGenerationResult struct {
	State   string `json:"state"` // started, busy, ready
	Message string `json:"message"`
}

func (a *AdminServer) handleGenerateDrive(w http.ResponseWriter, r *http.Request) {
	if a.OnDriveGenerationRequested == nil {
		httpapi.Error(w, "生成服务不可用", http.StatusServiceUnavailable)
		return
	}
	result, err := a.OnDriveGenerationRequested(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, sql.ErrNoRows) {
			status = http.StatusNotFound
		}
		writeErr(w, r, status, err)
		return
	}
	status := http.StatusOK
	if result.State == "started" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, result)
}
