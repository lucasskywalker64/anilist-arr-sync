package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/fribb"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

// writeFriendlyError logs the full redacted diagnostic error under contextMsg and writes
// a sanitized {"error": ...} JSON response, appending ". Check logs for details." only
// when falling back for unexpected internal errors.
//
// Log level policy:
//   - 5xx responses log at ERROR
//   - 4xx upstream/external or conflict failures log at WARN
//   - 400 pure input/domain validation errors (explicit apperror without an upstream cause) log at DEBUG
func (s *Server) writeFriendlyError(w http.ResponseWriter, status int, contextMsg string, err error, redactFullPath bool, logAttrs ...any) {
	s.logBoundaryError(status, contextMsg, err, redactFullPath, logAttrs...)
	msg := apperror.Message(err, contextMsg+". Check logs for details.")
	s.writeJSONError(w, status, msg)
}

// writeFriendlyPrefixedError behaves like writeFriendlyError, prepending contextMsg when err
// resolves to an actionable public/transport message rather than falling back.
func (s *Server) writeFriendlyPrefixedError(w http.ResponseWriter, status int, contextMsg string, err error, redactFullPath bool, logAttrs ...any) {
	s.logBoundaryError(status, contextMsg, err, redactFullPath, logAttrs...)
	msg := formatPrefixedPublicError(contextMsg, contextMsg+". Check logs for details.", err)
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
	switch {
	case status >= http.StatusInternalServerError:
		logger.Error(contextMsg, attrs...)
	case status == http.StatusBadRequest && apperror.IsExplicit(err) && !apperror.HasCause(err) && classifyUpstreamStatus(err, 0) == 0:
		logger.Debug(contextMsg, attrs...)
	default:
		logger.Warn(contextMsg, attrs...)
	}
}

// resolveBoundaryStatus returns the upstream/gateway status if err originated from an
// external service or network failure, explicitStatus if err is an intentional domain or
// validation apperror, and 500 Internal Server Error otherwise.
func resolveBoundaryStatus(err error, explicitStatus int) int {
	if status := classifyUpstreamStatus(err, 0); status != 0 {
		return status
	}
	if apperror.IsExplicit(err) {
		return explicitStatus
	}
	return http.StatusInternalServerError
}

func gatewayStatusForCode(code int) int {
	if code == http.StatusTooManyRequests || code >= http.StatusInternalServerError {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// classifyUpstreamStatus maps upstream HTTP and transport failures to appropriate
// HTTP gateway/availability statuses while returning defaultStatus for other errors.
func classifyUpstreamStatus(err error, defaultStatus int) int {
	if err == nil {
		return defaultStatus
	}
	var servarrErr *servarr.APIError
	if errors.As(err, &servarrErr) {
		switch servarrErr.StatusCode {
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return http.StatusBadRequest
		case http.StatusNotFound:
			return http.StatusNotFound
		case http.StatusConflict:
			return http.StatusConflict
		default:
			return gatewayStatusForCode(servarrErr.StatusCode)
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
		return gatewayStatusForCode(hookErr.StatusCode)
	}

	var fribbErr *fribb.HTTPStatusError
	if errors.As(err, &fribbErr) {
		return gatewayStatusForCode(fribbErr.StatusCode)
	}
	if errors.Is(err, fribb.ErrEmptyDataset) {
		return http.StatusServiceUnavailable
	}

	var dlErr *updater.DownloadStatusError
	if errors.As(err, &dlErr) {
		return gatewayStatusForCode(dlErr.StatusCode)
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
