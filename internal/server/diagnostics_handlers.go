package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

func parseOptionalRFC3339(raw string) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		u := t.UTC()
		return &u, nil
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return nil, err
	}
	u := t.UTC()
	return &u, nil
}

func (s *Server) writeDiagnosticsError(w http.ResponseWriter, status int, msg, reasonCode string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]string{"error": msg}
	if reasonCode != "" {
		body["reasonCode"] = reasonCode
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) handleDiagnosticsOperations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rec := s.diagnosticsRecorder()
	if rec == nil || !rec.StoreAvailable() {
		s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		return
	}

	q := diagnostics.OperationsQuery{
		Cursor:    strings.TrimSpace(r.URL.Query().Get("cursor")),
		Kind:      strings.TrimSpace(r.URL.Query().Get("kind")),
		Outcome:   strings.TrimSpace(r.URL.Query().Get("outcome")),
		Trigger:   strings.TrimSpace(r.URL.Query().Get("trigger")),
		RequestID: strings.TrimSpace(r.URL.Query().Get("requestId")),
	}
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 {
			s.writeDiagnosticsError(w, http.StatusBadRequest, "limit must be a positive integer", "")
			return
		}
		q.Limit = limit
	}
	if rawRunID := strings.TrimSpace(r.URL.Query().Get("syncRunId")); rawRunID != "" {
		runID, err := strconv.ParseInt(rawRunID, 10, 64)
		if err != nil || runID < 1 {
			s.writeDiagnosticsError(w, http.StatusBadRequest, "syncRunId must be a positive integer", "")
			return
		}
		q.SyncRunID = &runID
	}
	since, err := parseOptionalRFC3339(r.URL.Query().Get("since"))
	if err != nil {
		s.writeDiagnosticsError(w, http.StatusBadRequest, "since must be a valid RFC3339 timestamp", "")
		return
	}
	q.Since = since
	until, err := parseOptionalRFC3339(r.URL.Query().Get("until"))
	if err != nil {
		s.writeDiagnosticsError(w, http.StatusBadRequest, "until must be a valid RFC3339 timestamp", "")
		return
	}
	q.Until = until

	page, err := rec.ListOperations(r.Context(), q)
	if err != nil {
		switch {
		case errors.Is(err, diagnostics.ErrStoreUnavailable):
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		case errors.Is(err, diagnostics.ErrInvalidCursor):
			s.writeDiagnosticsError(w, http.StatusBadRequest, "invalid cursor", "")
		default:
			logging.Component("server").Error("list diagnostics operations failed", "err", err)
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(page)
}

func (s *Server) handleDiagnosticsOperationDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rec := s.diagnosticsRecorder()
	if rec == nil || !rec.StoreAvailable() {
		s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		return
	}

	operationID := strings.TrimSpace(r.PathValue("operationId"))
	if operationID == "" {
		s.writeDiagnosticsError(w, http.StatusBadRequest, "operationId is required", "")
		return
	}

	detail, err := rec.GetOperation(r.Context(), operationID)
	if err != nil {
		switch {
		case errors.Is(err, diagnostics.ErrStoreUnavailable):
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		case errors.Is(err, diagnostics.ErrOperationNotFound):
			s.writeDiagnosticsError(w, http.StatusNotFound, "operation not found", "operation_not_found")
		default:
			logging.Component("server").Error("get diagnostics operation failed", "err", err)
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(detail)
}

func (s *Server) handleDiagnosticsSnapshot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	snap := s.diagnosticsRecorder().Snapshot(r.Context())
	if snap.InstanceID == "" {
		snap.InstanceID = s.instanceID
	}
	if snap.Version == "" {
		snap.Version = s.version
	}
	if snap.Commit == "" {
		snap.Commit = s.commit
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(snap)
}

func (s *Server) handleDiagnosticsHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rec := s.diagnosticsRecorder()
	if rec == nil || !rec.StoreAvailable() {
		s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		return
	}

	q := diagnostics.HistoryQuery{
		Cursor: strings.TrimSpace(r.URL.Query().Get("cursor")),
	}
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 {
			s.writeDiagnosticsError(w, http.StatusBadRequest, "limit must be a positive integer", "")
			return
		}
		q.Limit = limit
	}
	since, err := parseOptionalRFC3339(r.URL.Query().Get("since"))
	if err != nil {
		s.writeDiagnosticsError(w, http.StatusBadRequest, "since must be a valid RFC3339 timestamp", "")
		return
	}
	q.Since = since
	until, err := parseOptionalRFC3339(r.URL.Query().Get("until"))
	if err != nil {
		s.writeDiagnosticsError(w, http.StatusBadRequest, "until must be a valid RFC3339 timestamp", "")
		return
	}
	q.Until = until

	page, err := rec.ListHistory(r.Context(), q)
	if err != nil {
		switch {
		case errors.Is(err, diagnostics.ErrStoreUnavailable):
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBClosed)
		case errors.Is(err, diagnostics.ErrInvalidCursor):
			s.writeDiagnosticsError(w, http.StatusBadRequest, "invalid cursor", "")
		default:
			logging.Component("server").Error("list diagnostics history failed", "err", err)
			s.writeDiagnosticsError(w, http.StatusServiceUnavailable, "diagnostics store unavailable", diagnostics.ReasonDBError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(page)
}
