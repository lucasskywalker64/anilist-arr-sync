package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/fribb"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

// writeFriendlyError logs the full redacted diagnostic error and writes a sanitized
// {"error": ...} JSON response.
//
// Log level policy:
//   - 5xx responses log at ERROR
//   - 4xx upstream/external failures (or non-explicit errors) log at WARN
//   - 4xx pure input/domain validation errors (explicit apperror without an underlying cause) log at DEBUG
func (s *Server) writeFriendlyError(w http.ResponseWriter, status int, fallback string, err error, redactFullPath bool, logAttrs ...any) {
	s.logBoundaryError(status, fallback, err, redactFullPath, logAttrs...)
	msg := apperror.Message(err, fallback)
	s.writeJSONError(w, status, msg)
}

// writeFriendlyPrefixedError behaves like writeFriendlyError, prepending prefix when err
// resolves to an actionable public/transport message rather than falling back to fallback.
func (s *Server) writeFriendlyPrefixedError(w http.ResponseWriter, status int, prefix, fallback string, err error, redactFullPath bool, logAttrs ...any) {
	s.logBoundaryError(status, fallback, err, redactFullPath, logAttrs...)
	msg := formatPrefixedPublicError(prefix, fallback, err)
	s.writeJSONError(w, status, msg)
}

func formatPrefixedPublicError(prefix, fallback string, err error) string {
	detail := apperror.Message(err, "")
	if detail == "" {
		return fallback
	}
	return fmt.Sprintf("%s: %s", prefix, detail)
}

func (s *Server) logBoundaryError(status int, contextMsg string, err error, redactFullPath bool, logAttrs ...any) {
	if err == nil {
		return
	}
	attrs := make([]any, 0, len(logAttrs)+4)
	attrs = append(attrs, "status", status)
	attrs = append(attrs, logAttrs...)
	attrs = append(attrs, "err", logging.RedactError(err, redactFullPath))

	logger := logging.Component("server")
	logMsg := strings.TrimSuffix(contextMsg, ". Check logs for details.")
	switch {
	case status >= http.StatusInternalServerError:
		logger.Error(logMsg, attrs...)
	case apperror.IsExplicit(err) && errors.Unwrap(err) == nil:
		logger.Debug(logMsg, attrs...)
	default:
		logger.Warn(logMsg, attrs...)
	}
}

// classifyUpstreamStatus maps upstream HTTP and transport failures to appropriate
// HTTP gateway/availability statuses while returning defaultStatus for other errors.
func classifyUpstreamStatus(err error, defaultStatus int) int {
	if err == nil {
		return defaultStatus
	}
	var servarrErr *servarr.APIError
	if errors.As(err, &servarrErr) {
		switch {
		case servarrErr.StatusCode == http.StatusBadRequest || servarrErr.StatusCode == http.StatusUnprocessableEntity:
			return http.StatusBadRequest
		case servarrErr.StatusCode == http.StatusNotFound:
			return http.StatusNotFound
		case servarrErr.StatusCode == http.StatusConflict:
			return http.StatusConflict
		case servarrErr.StatusCode == http.StatusTooManyRequests || servarrErr.StatusCode >= 500:
			return http.StatusServiceUnavailable
		default:
			return http.StatusBadGateway
		}
	}
	if errors.Is(err, servarr.ErrNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, servarr.ErrConflict) {
		return http.StatusConflict
	}
	if errors.Is(err, servarr.ErrUnauthorized) {
		return http.StatusBadGateway
	}

	var rlErr *anilist.RateLimitError
	if errors.As(err, &rlErr) {
		return http.StatusTooManyRequests
	}
	var alErr *anilist.APIError
	if errors.As(err, &alErr) {
		switch {
		case alErr.StatusCode == http.StatusNotFound:
			return http.StatusNotFound
		case alErr.StatusCode == http.StatusTooManyRequests:
			return http.StatusTooManyRequests
		case alErr.StatusCode == http.StatusForbidden || alErr.StatusCode >= 500:
			return http.StatusServiceUnavailable
		default:
			return http.StatusBadGateway
		}
	}

	var hookErr *notification.HTTPStatusError
	if errors.As(err, &hookErr) {
		if hookErr.StatusCode == http.StatusTooManyRequests || hookErr.StatusCode >= 500 {
			return http.StatusServiceUnavailable
		}
		return http.StatusBadGateway
	}

	var fribbErr *fribb.HTTPStatusError
	if errors.As(err, &fribbErr) {
		if fribbErr.StatusCode == http.StatusTooManyRequests || fribbErr.StatusCode >= 500 {
			return http.StatusServiceUnavailable
		}
		return http.StatusBadGateway
	}
	if errors.Is(err, fribb.ErrEmptyDataset) {
		return http.StatusServiceUnavailable
	}

	var dlErr *updater.DownloadStatusError
	if errors.As(err, &dlErr) {
		if dlErr.StatusCode == http.StatusTooManyRequests || dlErr.StatusCode >= 500 {
			return http.StatusServiceUnavailable
		}
		return http.StatusBadGateway
	}

	if apperror.IsTimeout(err) {
		return http.StatusGatewayTimeout
	}
	if apperror.IsTransport(err) {
		return http.StatusBadGateway
	}
	return defaultStatus
}

func sanitizeDirectoryError(err error, fallback string) string {
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist):
		return "directory does not exist"
	default:
		return fallback
	}
}
