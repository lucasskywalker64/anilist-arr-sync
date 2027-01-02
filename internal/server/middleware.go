package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	pathpkg "path"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

const sessionCookieName = "anilist_sync_session"
const csrfCookieName = "anilist_sync_csrf"

type contextKey string

const (
	userContextKey         = contextKey("user")
	routePatternContextKey = contextKey("route_pattern")
)

type routePatternHolder struct {
	pattern string
}

func setRoutePattern(ctx context.Context, pattern string) {
	if h, ok := ctx.Value(routePatternContextKey).(*routePatternHolder); ok && h != nil && h.pattern == "" {
		h.pattern = pattern
	}
}

func hasDiagnosticsPrefix(p string) bool {
	return p == "/api/v1/diagnostics" || strings.HasPrefix(p, "/api/v1/diagnostics/")
}

func isDiagnosticsPath(p string) bool {
	if hasDiagnosticsPrefix(p) {
		return true
	}
	cleaned := pathpkg.Clean("/" + p)
	return hasDiagnosticsPrefix(cleaned)
}

func isDiagnosticsRequest(rawPath, escapedPath string) bool {
	return isDiagnosticsPath(rawPath) || isDiagnosticsPath(escapedPath)
}

type statusResponseWriter struct {
	http.ResponseWriter
	status       int
	bytesWritten int64
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func clientIPString(ip net.IP) string {
	if ip == nil {
		return "unknown"
	}
	return ip.String()
}

func (s *Server) requestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := diagnostics.NewID()
		holder := &routePatternHolder{}
		ctx := diagnostics.WithRequestID(r.Context(), requestID)
		ctx = context.WithValue(ctx, routePatternContextKey, holder)
		r = r.WithContext(ctx)

		w.Header().Set("X-Request-Id", requestID)
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		duration := time.Since(start)
		routeLabel := holder.pattern
		if routeLabel == "" {
			routeLabel = diagnostics.RouteUnmatched
		}
		s.diagnosticsRecorder().RecordHTTPRequest(routeLabel, sw.status, duration, sw.bytesWritten)

		path := r.URL.Path
		cleanBase := s.getCleanURLBase()
		if cleanBase != "" {
			path = strings.TrimPrefix(path, cleanBase)
		}

		lvl := slog.LevelDebug
		if path == "/api/v1/health" {
			lvl = logging.LevelTrace
		}
		logger := logging.Component("server")
		if logger.Enabled(r.Context(), lvl) {
			logger.Log(r.Context(), lvl, "http request",
				"method", r.Method,
				"path", logging.RedactPath(r.URL.Path),
				"status", sw.status,
				"durationMs", duration.Milliseconds(),
				"clientIp", clientIPString(s.getClientIP(r)),
			)
		}
	})
}

func (s *Server) validateFormsSession(r *http.Request) (string, bool) {
	if s.sessions == nil {
		return "", false
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	return s.sessions.Validate(cookie.Value)
}

func (s *Server) validateBasicCredentials(r *http.Request) (string, bool) {
	if s.db == nil {
		return "", false
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return "", false
	}
	var storedHash string
	err := s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT password_hash FROM users WHERE username = ?;", user).Scan(&storedHash)
	})
	if err == nil && CheckPassword(pass, storedHash) {
		return user, true
	}
	return "", false
}

// authMiddleware handles user authentication across Forms, Basic, and Local LAN bypass.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		escapedPath := r.URL.EscapedPath()
		cleanBase := s.getCleanURLBase()
		if cleanBase != "" {
			path = strings.TrimPrefix(path, cleanBase)
			escapedPath = strings.TrimPrefix(escapedPath, cleanBase)
		}

		isDiag := isDiagnosticsRequest(path, escapedPath)

		// Public endpoints that do not require authentication (static assets, client-side SPA routes, health, and auth login/setup)
		isProtected := isDiag || strings.HasPrefix(path, "/api/") || path == "/logfile" || strings.HasPrefix(path, "/logfile/")
		if !isProtected || (!isDiag && (path == "/api/v1/health" || path == "/api/v1/auth/login" || path == "/api/v1/auth/setup")) {
			next.ServeHTTP(w, r)
			return
		}

		logger := logging.Component("server")
		safePath := logging.RedactPath(path)
		diagRec := s.diagnosticsRecorder()

		// Strict operator-credential enforcement for /api/v1/diagnostics/*:
		// Always accept valid X-Api-Key; when auth is enabled, also accept only the configured
		// interactive method (Forms session cookie or Basic credentials). Never allow anonymous
		// or trusted-LAN bypass access.
		if isDiag {
			w.Header().Set("Cache-Control", "no-store")
			reqAPIKey := r.Header.Get("X-Api-Key")
			apiKey := s.getAPIKey()
			if reqAPIKey != "" && apiKey != "" && subtle.ConstantTimeCompare([]byte(reqAPIKey), []byte(apiKey)) == 1 {
				diagRec.RecordAuth(diagnostics.AuthMethodAPIKey)
				logger.Log(r.Context(), logging.LevelTrace, "diagnostics auth allowed via api key", "path", safePath)
				ctx := context.WithValue(r.Context(), userContextKey, "apikey_user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			authRequired := s.getAuthRequired()
			authMethod := s.getAuthMethod()
			if authRequired != "Disabled" {
				if authMethod == "Forms" {
					if username, ok := s.validateFormsSession(r); ok {
						diagRec.RecordAuth(diagnostics.AuthMethodForms)
						logger.Log(r.Context(), logging.LevelTrace, "diagnostics auth allowed via session cookie", "path", safePath)
						ctx := context.WithValue(r.Context(), userContextKey, username)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
				if authMethod == "Basic" {
					if user, ok := s.validateBasicCredentials(r); ok {
						diagRec.RecordAuth(diagnostics.AuthMethodBasic)
						logger.Log(r.Context(), logging.LevelTrace, "diagnostics auth allowed via basic auth", "path", safePath)
						ctx := context.WithValue(r.Context(), userContextKey, user)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
			}

			diagRec.RecordAuth(diagnostics.AuthMethodFailed)
			setRoutePattern(r.Context(), diagnostics.RouteEarlyRejectAuth)
			clientIP := s.getClientIP(r)
			logger.Warn("diagnostics authentication failed", "clientIp", clientIPString(clientIP), "path", safePath)
			if authRequired != "Disabled" && authMethod == "Basic" {
				w.Header().Set("WWW-Authenticate", `Basic realm="AniList-Arr-Sync"`)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":         "unauthorized",
				"setupRequired": s.isSetupRequired(r.Context()),
			})
			return
		}

		// 1. API Key authentication via X-Api-Key header
		reqAPIKey := r.Header.Get("X-Api-Key")
		apiKey := s.getAPIKey()
		if reqAPIKey != "" && apiKey != "" {
			if subtle.ConstantTimeCompare([]byte(reqAPIKey), []byte(apiKey)) == 1 {
				diagRec.RecordAuth(diagnostics.AuthMethodAPIKey)
				logger.Log(r.Context(), logging.LevelTrace, "auth allowed via api key", "path", safePath)
				ctx := context.WithValue(r.Context(), userContextKey, "apikey_user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 2. Auth disabled globally
		if s.getAuthRequired() == "Disabled" {
			diagRec.RecordAuth(diagnostics.AuthMethodAnonymous)
			logger.Log(r.Context(), logging.LevelTrace, "auth disabled globally", "path", safePath)
			ctx := context.WithValue(r.Context(), userContextKey, "anonymous")
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// 3. Local LAN address bypass
		clientIP := s.getClientIP(r)
		if logger.Enabled(r.Context(), logging.LevelTrace) {
			logger.Log(r.Context(), logging.LevelTrace, "resolved client ip via trusted networks",
				"path", safePath,
				"clientIp", clientIPString(clientIP),
				"hasForwardedFor", r.Header.Get("X-Forwarded-For") != "",
			)
		}
		if s.getAuthRequired() == "DisabledForLocalAddresses" {
			local := clientIP != nil && IsLocalIP(clientIP)
			logger.Log(r.Context(), logging.LevelTrace, "evaluated local address auth bypass",
				"path", safePath,
				"clientIp", clientIPString(clientIP),
				"local", local,
			)
			if local {
				diagRec.RecordAuth(diagnostics.AuthMethodLocalBypass)
				ctx := context.WithValue(r.Context(), userContextKey, "local_user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 4. Forms session cookie authentication
		if s.getAuthMethod() == "Forms" {
			if username, ok := s.validateFormsSession(r); ok {
				diagRec.RecordAuth(diagnostics.AuthMethodForms)
				logger.Log(r.Context(), logging.LevelTrace, "auth allowed via session cookie", "path", safePath)
				ctx := context.WithValue(r.Context(), userContextKey, username)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 5. Basic HTTP popup authentication
		if s.getAuthMethod() == "Basic" {
			if user, ok := s.validateBasicCredentials(r); ok {
				diagRec.RecordAuth(diagnostics.AuthMethodBasic)
				logger.Log(r.Context(), logging.LevelTrace, "auth allowed via basic auth", "path", safePath)
				ctx := context.WithValue(r.Context(), userContextKey, user)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			diagRec.RecordAuth(diagnostics.AuthMethodFailed)
			setRoutePattern(r.Context(), diagnostics.RouteEarlyRejectAuth)
			logger.Warn("authentication failed", "clientIp", clientIPString(clientIP), "path", safePath)
			w.Header().Set("WWW-Authenticate", `Basic realm="AniList-Arr-Sync"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":         "unauthorized",
				"setupRequired": s.isSetupRequired(r.Context()),
			})
			return
		}

		diagRec.RecordAuth(diagnostics.AuthMethodFailed)
		setRoutePattern(r.Context(), diagnostics.RouteEarlyRejectAuth)
		logger.Warn("authentication failed", "clientIp", clientIPString(clientIP), "path", safePath)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":         "unauthorized",
			"setupRequired": s.isSetupRequired(r.Context()),
		})
	})
}

// csrfMiddleware verifies X-Api-Key or session CSRF token on all state-mutating requests to protect against CSRF attacks.
func (s *Server) csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			next.ServeHTTP(w, r)
			return
		}

		path := r.URL.Path
		cleanBase := s.getCleanURLBase()
		if cleanBase != "" {
			path = strings.TrimPrefix(path, cleanBase)
		}

		// Login and initial setup endpoints are exempt from CSRF validation
		if path == "/api/v1/auth/login" || path == "/api/v1/auth/setup" {
			next.ServeHTTP(w, r)
			return
		}

		// Basic auth mode requires X-Requested-With header to defend against CSRF
		if s.getAuthMethod() == "Basic" && r.Header.Get("X-Requested-With") != "" {
			next.ServeHTTP(w, r)
			return
		}

		// 1. Check API Key header
		reqAPIKey := r.Header.Get("X-Api-Key")
		serverAPIKey := s.getAPIKey()
		if reqAPIKey != "" && serverAPIKey != "" && subtle.ConstantTimeCompare([]byte(reqAPIKey), []byte(serverAPIKey)) == 1 {
			next.ServeHTTP(w, r)
			return
		}

		// 2. Check session CSRF token (for Forms browser users)
		cookie, err := r.Cookie(sessionCookieName)
		if err == nil && cookie.Value != "" {
			csrfToken := r.Header.Get("X-CSRF-Token")
			if csrfToken != "" && s.sessions.ValidateCSRF(cookie.Value, csrfToken) {
				next.ServeHTTP(w, r)
				return
			}
		}

		s.diagnosticsRecorder().RecordCSRFRejection()
		setRoutePattern(r.Context(), diagnostics.RouteEarlyRejectCSRF)
		s.writeJSONError(w, http.StatusUnauthorized, "missing or invalid X-Api-Key or X-CSRF-Token header")
	})
}

func (s *Server) writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// allowedHostsMiddleware validates incoming HTTP Host headers against AllowedHosts to protect against DNS rebinding.
func (s *Server) allowedHostsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isHostAllowed(r.Host, s.getAllowedHosts()) {
			setRoutePattern(r.Context(), diagnostics.RouteEarlyRejectHost)
			s.writeJSONError(w, http.StatusBadRequest, "invalid host header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isHostAllowed checks if requestHost matches the comma-separated allowedHosts whitelist.
// If allowedHosts is "*", all hosts are permitted.
// Localhost, IP address literals (IPv4 or IPv6), and the reserved testing domain (example.com)
// are always permitted by default to prevent DNS rebinding attacks while allowing direct
// IP and local access out of the box.
func isHostAllowed(requestHost, allowedHosts string) bool {
	allowedHosts = strings.TrimSpace(allowedHosts)
	if allowedHosts == "*" {
		return true
	}

	host, _, err := net.SplitHostPort(requestHost)
	if err != nil {
		host = requestHost
	}
	host = strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(host), "]"), "["))
	host = strings.TrimSuffix(host, ".")

	// Allow loopback and IP address literals (IPv4 or IPv6) by default.
	// In a DNS rebinding attack, the browser sends the attacker's domain in the Host header.
	// When accessing via direct IP address (e.g. 192.168.1.10) or localhost, DNS rebinding cannot occur.
	// "example.com" is an IANA-reserved domain (RFC 2606) used as the default by Go's httptest package.
	if host == "localhost" || host == "example.com" || net.ParseIP(host) != nil {
		return true
	}

	if allowedHosts == "" {
		return false
	}

	for _, entry := range strings.Split(allowedHosts, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		entryHost, _, err := net.SplitHostPort(entry)
		if err == nil {
			entry = entryHost
		}
		entry = strings.TrimPrefix(strings.TrimSuffix(entry, "]"), "[")
		entry = strings.TrimSuffix(entry, ".")

		if entry == host {
			return true
		}
		if strings.HasPrefix(entry, "*.") {
			suffix := entry[1:] // e.g. ".example.com"
			if strings.HasSuffix(host, suffix) && host != suffix {
				return true
			}
		}
	}

	return false
}
