package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

type logFileItem struct {
	Filename     string    `json:"filename"`
	SizeBytes    int64     `json:"sizeBytes"`
	LastModified time.Time `json:"lastModified"`
	URL          string    `json:"url"`
}

func (s *Server) handleListLogEvents(w http.ResponseWriter, r *http.Request) {
	if s.logManager == nil || s.logManager.Events() == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(logging.EventPage{
			Page:         1,
			PageSize:     logging.DefaultPageSize,
			TotalRecords: 0,
			Records:      []logging.Event{},
		})
		return
	}

	q := logging.EventQuery{
		Page:     1,
		PageSize: logging.DefaultPageSize,
		Level:    strings.TrimSpace(r.URL.Query().Get("level")),
	}
	if rawPage := strings.TrimSpace(r.URL.Query().Get("page")); rawPage != "" {
		p, err := strconv.Atoi(rawPage)
		if err != nil || p < 1 {
			s.writeJSONError(w, http.StatusBadRequest, "page must be a positive integer")
			return
		}
		q.Page = p
	}
	if rawSize := strings.TrimSpace(r.URL.Query().Get("pageSize")); rawSize != "" {
		ps, err := strconv.Atoi(rawSize)
		if err != nil || ps < 1 {
			s.writeJSONError(w, http.StatusBadRequest, "pageSize must be a positive integer")
			return
		}
		q.PageSize = ps
	}
	if q.Level != "" {
		if _, ok := logging.ParseOperationalLevel(q.Level); !ok {
			s.writeJSONError(w, http.StatusBadRequest, "level must be info, warn, or error")
			return
		}
	}

	page, err := s.logManager.Events().Query(r.Context(), q)
	if err != nil {
		logging.Component("server").Error("query operational events failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to query events")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(page)
}

func (s *Server) handleClearLogEvents(w http.ResponseWriter, r *http.Request) {
	if s.logManager != nil {
		if err := s.logManager.ClearAll(r.Context()); err != nil {
			logging.Component("server").Error("clear operational events failed", "err", err)
			s.writeJSONError(w, http.StatusInternalServerError, "failed to clear events")
			return
		}
	}
	if s.diag != nil && (s.logManager == nil || s.diag != s.logManager.Diagnostics()) {
		if err := s.diag.Clear(r.Context()); err != nil {
			logging.Component("server").Error("clear diagnostics failed", "err", err)
			s.writeJSONError(w, http.StatusInternalServerError, "failed to clear events")
			return
		}
	}
	// Log at Debug only so clearing events leaves logs.db empty.
	logging.Component("server").Debug("cleared operational events log")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status": "cleared",
	})
}

func (s *Server) handleListLogFiles(w http.ResponseWriter, _ *http.Request) {
	if s.logManager == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]logFileItem{})
		return
	}

	files, err := logging.ListLogFiles(s.logManager.LogDir())
	if err != nil {
		logging.Component("server").Error("list log files failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to list log files")
		return
	}

	cleanBase := s.getCleanURLBase()
	resp := make([]logFileItem, 0, len(files))
	for _, f := range files {
		resp = append(resp, logFileItem{
			Filename:     f.Filename,
			SizeBytes:    f.SizeBytes,
			LastModified: f.LastModified,
			URL:          cleanBase + "/logfile/" + url.PathEscape(f.Filename),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleServeLogFile(w http.ResponseWriter, r *http.Request) {
	if s.logManager == nil {
		http.NotFound(w, r)
		return
	}

	filename := r.PathValue("filename")
	if !logging.IsManagedLogFilename(filename) {
		http.NotFound(w, r)
		return
	}

	f, fi, err := logging.OpenLogFile(s.logManager.LogDir(), filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		logging.Component("server").Error("open log file failed", "filename", filename, "err", err)
		http.Error(w, "failed to open log file", http.StatusInternalServerError)
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="`+filename+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filename, fi.ModTime(), f)
}
