package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nianzhibai/91/backend/internal/httpapi"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

const maxYTDLPCookieRequestBytes = (1 << 20) + (16 << 10)

type putYTDLPCookieRequest struct {
	Content string `json:"content"`
}

func (a *AdminServer) handleYTDLPStatus(w http.ResponseWriter, r *http.Request) {
	if a.YTDLP == nil {
		httpapi.Error(w, "yt-dlp 服务未配置", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	status := a.YTDLP.Status(ctx)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, status)
}

func (a *AdminServer) handleYTDLPCheckUpdate(w http.ResponseWriter, r *http.Request) {
	if a.YTDLP == nil {
		httpapi.Error(w, "yt-dlp 服务未配置", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := a.YTDLP.CheckUpdate(ctx)
	if err != nil {
		writeErr(w, r, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, info)
}

func (a *AdminServer) handleYTDLPUpdate(w http.ResponseWriter, r *http.Request) {
	if a.YTDLP == nil {
		httpapi.Error(w, "yt-dlp 服务未配置", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	res, err := a.YTDLP.UpdateBinary(ctx)
	if err != nil {
		writeErr(w, r, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, res)
}

func (a *AdminServer) handlePutYTDLPCookie(w http.ResponseWriter, r *http.Request) {
	if a.YTDLP == nil {
		httpapi.Error(w, "yt-dlp 服务未配置", http.StatusServiceUnavailable)
		return
	}
	domain := routeParam(r, "domain")
	r.Body = http.MaxBytesReader(w, r.Body, maxYTDLPCookieRequestBytes)
	var body putYTDLPCookieRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeErr(w, r, http.StatusBadRequest, errors.New("请求体必须为有效的 JSON 对象"))
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeErr(w, r, http.StatusBadRequest, errors.New("请求体只能包含一个 JSON 对象"))
		return
	}
	entry, err := ytdlp.SaveCookie(a.YTDLP.Settings().CookiesRoot, domain, []byte(body.Content))
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, entry)
}

func (a *AdminServer) handleDeleteYTDLPCookie(w http.ResponseWriter, r *http.Request) {
	if a.YTDLP == nil {
		httpapi.Error(w, "yt-dlp 服务未配置", http.StatusServiceUnavailable)
		return
	}
	domain := routeParam(r, "domain")
	if err := ytdlp.DeleteCookie(a.YTDLP.Settings().CookiesRoot, domain); err != nil {
		writeErr(w, r, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
