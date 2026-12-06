package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

const sessionCookieName = "anilist_sync_session"
const csrfCookieName = "anilist_sync_csrf"

type contextKey string

const userContextKey = contextKey("user")

type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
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
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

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
				"durationMs", time.Since(start).Milliseconds(),
				"clientIp", clientIPString(s.getClientIP(r)),
			)
		}
	})
}

// authMiddleware handles user authentication across Forms, Basic, and Local LAN bypass.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		cleanBase := s.getCleanURLBase()
		if cleanBase != "" {
			path = strings.TrimPrefix(path, cleanBase)
		}

		// Public endpoints that do not require authentication (static assets, client-side SPA routes, health, and auth login/setup)
		isProtected := strings.HasPrefix(path, "/api/") || path == "/logfile" || strings.HasPrefix(path, "/logfile/")
		if !isProtected || path == "/api/v1/health" || path == "/api/v1/auth/login" || path == "/api/v1/auth/setup" {
			next.ServeHTTP(w, r)
			return
		}

		logger := logging.Component("server")
		safePath := logging.RedactPath(path)

		// 1. API Key authentication via X-Api-Key header
		reqAPIKey := r.Header.Get("X-Api-Key")
		apiKey := s.getAPIKey()
		if reqAPIKey != "" && apiKey != "" {
			if subtle.ConstantTimeCompare([]byte(reqAPIKey), []byte(apiKey)) == 1 {
				logger.Log(r.Context(), logging.LevelTrace, "auth allowed via api key", "path", safePath)
				ctx := context.WithValue(r.Context(), userContextKey, "apikey_user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 2. Auth disabled globally
		if s.getAuthRequired() == "Disabled" {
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
				ctx := context.WithValue(r.Context(), userContextKey, "local_user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// 4. Forms session cookie authentication
		if s.getAuthMethod() == "Forms" {
			cookie, err := r.Cookie(sessionCookieName)
			if err == nil && cookie.Value != "" {
				if username, ok := s.sessions.Validate(cookie.Value); ok {
					logger.Log(r.Context(), logging.LevelTrace, "auth allowed via session cookie", "path", safePath)
					ctx := context.WithValue(r.Context(), userContextKey, username)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
		}

		// 5. Basic HTTP popup authentication
		if s.getAuthMethod() == "Basic" {
			user, pass, ok := r.BasicAuth()
			if ok && s.db != nil {
				var storedHash string
				err := s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
					return q.QueryRowContext(ctx, "SELECT password_hash FROM users WHERE username = ?;", user).Scan(&storedHash)
				})
				if err == nil && CheckPassword(pass, storedHash) {
					logger.Log(r.Context(), logging.LevelTrace, "auth allowed via basic auth", "path", safePath)
					ctx := context.WithValue(r.Context(), userContextKey, user)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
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
