package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/pbkdf2"
)

const (
	pbkdf2Iterations = 100000
	pbkdf2KeyLen     = 32
	pbkdf2SaltLen    = 16
)

// HashPassword hashes a plain-text password using the specified method ("bcrypt" or "pbkdf2").
func HashPassword(password, method string) (string, error) {
	switch strings.ToLower(method) {
	case "bcrypt":
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return "", fmt.Errorf("bcrypt hash failed: %w", err)
		}
		return string(hash), nil
	case "pbkdf2", "":
		salt := make([]byte, pbkdf2SaltLen)
		if _, err := rand.Read(salt); err != nil {
			return "", fmt.Errorf("failed to generate random salt: %w", err)
		}
		key := pbkdf2.Key([]byte(password), salt, pbkdf2Iterations, pbkdf2KeyLen, sha256.New)
		return fmt.Sprintf("pbkdf2:sha256:%d:%s:%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
	default:
		return "", fmt.Errorf("unsupported hashing method: %s", method)
	}
}

// CheckPassword verifies a plain-text password against a bcrypt or PBKDF2 hash.
func CheckPassword(password, hash string) bool {
	if strings.HasPrefix(hash, "$2a$") || strings.HasPrefix(hash, "$2b$") || strings.HasPrefix(hash, "$2y$") {
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	}

	if strings.HasPrefix(hash, "pbkdf2:") {
		parts := strings.Split(hash, ":")
		if len(parts) != 5 {
			return false
		}
		iter, err := strconv.Atoi(parts[2])
		if err != nil || iter <= 0 {
			return false
		}
		salt, err := hex.DecodeString(parts[3])
		if err != nil {
			return false
		}
		expectedKey, err := hex.DecodeString(parts[4])
		if err != nil {
			return false
		}

		key := pbkdf2.Key([]byte(password), salt, iter, len(expectedKey), sha256.New)
		return subtle.ConstantTimeCompare(key, expectedKey) == 1
	}

	return false
}

// ParseCIDRs parses a comma-separated list of IP addresses and CIDR networks.
// Single IP addresses are automatically expanded to /32 (IPv4) or /128 (IPv6).
func ParseCIDRs(raw string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			ip := net.ParseIP(part)
			if ip == nil {
				return nil, fmt.Errorf("invalid IP address %q", part)
			}
			if ip.To4() != nil {
				part += "/32"
			} else {
				part += "/128"
			}
		}
		_, ipNet, err := net.ParseCIDR(part)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", part, err)
		}
		nets = append(nets, ipNet)
	}
	return nets, nil
}

// IsLocalIP reports whether ip belongs to loopback, private, or link-local ranges.
func IsLocalIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// IsLocalAddress checks if the given host or host:port string originates from a local or private network.
func IsLocalAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	return IsLocalIP(net.ParseIP(host))
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// ResolveClientIP resolves the client IP from remoteAddr and X-Forwarded-For headers.
// X-Forwarded-For is only evaluated when remoteAddr originates from one of the trusted networks.
func ResolveClientIP(remoteAddr, xForwardedFor string, trustedNets []*net.IPNet) net.IP {
	remoteHost, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		remoteHost = remoteAddr
	}
	remoteHost = strings.TrimPrefix(remoteHost, "[")
	remoteHost = strings.TrimSuffix(remoteHost, "]")

	remoteIP := net.ParseIP(remoteHost)
	if remoteIP == nil {
		return nil
	}

	if ipInNets(remoteIP, trustedNets) && xForwardedFor != "" {
		parts := strings.Split(xForwardedFor, ",")
		var candidate net.IP
		for i := len(parts) - 1; i >= 0; i-- {
			hop := strings.TrimSpace(parts[i])
			if h, _, err := net.SplitHostPort(hop); err == nil {
				hop = h
			}
			hop = strings.TrimPrefix(hop, "[")
			hop = strings.TrimSuffix(hop, "]")

			ip := net.ParseIP(hop)
			if ip == nil {
				return nil
			}
			candidate = ip
			if !ipInNets(ip, trustedNets) {
				return ip
			}
		}
		if candidate != nil {
			return candidate
		}
	}

	return remoteIP
}

// IsLoopbackAddress checks if the given host or host:port string is a loopback address.
func IsLoopbackAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")

	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}

	return ip.IsLoopback()
}

// session holds authenticated session data.
type session struct {
	username  string
	csrfToken string
	expiresAt time.Time
}

// SessionStore maintains in-memory authenticated user sessions.
type SessionStore struct {
	mu       sync.RWMutex
	sessions map[string]session
	ttl      time.Duration
}

// NewSessionStore creates a thread-safe SessionStore.
func NewSessionStore(ttl time.Duration) *SessionStore {
	store := &SessionStore{
		sessions: make(map[string]session),
		ttl:      ttl,
	}
	return store
}

func (s *SessionStore) cleanupExpiredLocked() {
	now := time.Now()
	for token, sess := range s.sessions {
		if now.After(sess.expiresAt) {
			delete(s.sessions, token)
		}
	}
}

// CleanExpired purges all expired sessions from memory.
func (s *SessionStore) CleanExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupExpiredLocked()
}

// Len returns the count of sessions currently in the map.
func (s *SessionStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// ActiveLen returns the count of non-expired active sessions.
func (s *SessionStore) ActiveLen() int {
	if s == nil {
		return 0
	}
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	active := 0
	for _, sess := range s.sessions {
		if !now.After(sess.expiresAt) {
			active++
		}
	}
	return active
}

// Create generates a cryptographically random session token and stores the session.
func (s *SessionStore) Create(username string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cleanupExpiredLocked()

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: failed to generate session token: " + err.Error())
	}
	token := hex.EncodeToString(b)

	cb := make([]byte, 32)
	if _, err := rand.Read(cb); err != nil {
		panic("crypto/rand: failed to generate csrf token: " + err.Error())
	}
	csrfToken := hex.EncodeToString(cb)

	s.sessions[token] = session{
		username:  username,
		csrfToken: csrfToken,
		expiresAt: time.Now().Add(s.ttl),
	}
	return token
}

// CSRFToken returns the CSRF token associated with an active session.
func (s *SessionStore) CSRFToken(token string) string {
	s.mu.RLock()
	sess, ok := s.sessions[token]
	if !ok {
		s.mu.RUnlock()
		return ""
	}
	if time.Now().After(sess.expiresAt) {
		s.mu.RUnlock()
		s.mu.Lock()
		if sessCheck, okCheck := s.sessions[token]; okCheck && time.Now().After(sessCheck.expiresAt) {
			delete(s.sessions, token)
		}
		s.mu.Unlock()
		return ""
	}
	s.mu.RUnlock()
	return sess.csrfToken
}

// ValidateCSRF checks if the provided CSRF token matches the session.
func (s *SessionStore) ValidateCSRF(token, csrfToken string) bool {
	s.mu.RLock()
	sess, ok := s.sessions[token]
	if !ok {
		s.mu.RUnlock()
		return false
	}
	if time.Now().After(sess.expiresAt) {
		s.mu.RUnlock()
		s.mu.Lock()
		if sessCheck, okCheck := s.sessions[token]; okCheck && time.Now().After(sessCheck.expiresAt) {
			delete(s.sessions, token)
		}
		s.mu.Unlock()
		return false
	}
	s.mu.RUnlock()
	if csrfToken == "" || sess.csrfToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(csrfToken), []byte(sess.csrfToken)) == 1
}

// Validate checks if a session token is active and returns the username.
func (s *SessionStore) Validate(token string) (string, bool) {
	s.mu.RLock()
	sess, ok := s.sessions[token]
	if !ok {
		s.mu.RUnlock()
		return "", false
	}
	if time.Now().After(sess.expiresAt) {
		s.mu.RUnlock()
		s.mu.Lock()
		if sessCheck, okCheck := s.sessions[token]; okCheck && time.Now().After(sessCheck.expiresAt) {
			delete(s.sessions, token)
		}
		s.mu.Unlock()
		return "", false
	}
	s.mu.RUnlock()
	return sess.username, true
}

// Delete removes a session token.
func (s *SessionStore) Delete(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, token)
}

// RevokeAll purges all active user sessions from memory.
func (s *SessionStore) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = make(map[string]session)
}

// Authenticator provides user authentication operations against the database.
type Authenticator struct {
	sessions *SessionStore
}

// NewAuthenticator creates a new Authenticator.
func NewAuthenticator(ttl time.Duration) *Authenticator {
	return &Authenticator{
		sessions: NewSessionStore(ttl),
	}
}

// ErrInvalidCredentials indicates username or password mismatch.
var ErrInvalidCredentials = errors.New("invalid username or password")
