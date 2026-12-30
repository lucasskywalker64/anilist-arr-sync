// Package apperror separates safe public error messages from internal diagnostic errors.
package apperror

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
)

// PublicMessager is implemented by errors that carry a sanitized, user-facing message.
// Packages satisfy this interface implicitly without importing apperror.
type PublicMessager interface {
	PublicMessage() string
}

type publicError struct {
	msg   string
	cause error
}

func (e *publicError) Error() string {
	if e.cause == nil {
		return e.msg
	}
	return e.msg + ": " + e.cause.Error()
}

func (e *publicError) PublicMessage() string {
	return e.msg
}

func (e *publicError) Unwrap() error {
	return e.cause
}

// New creates an error whose message is safe to display to callers and users.
func New(msg string) error {
	return &publicError{msg: strings.TrimSpace(msg)}
}

// Wrap attaches a safe public message to an underlying diagnostic error.
// The wrapped cause remains accessible via errors.Is, errors.As, and Error() for server logs.
func Wrap(msg string, cause error) error {
	return &publicError{msg: strings.TrimSpace(msg), cause: cause}
}

// IsExplicit reports whether err contains an explicit apperror.New or apperror.Wrap message.
func IsExplicit(err error) bool {
	if err == nil {
		return false
	}
	var pe *publicError
	return errors.As(err, &pe)
}

// HasCause reports whether the outermost explicit apperror wraps a non-nil underlying cause.
func HasCause(err error) bool {
	if err == nil {
		return false
	}
	var pe *publicError
	return errors.As(err, &pe) && pe.cause != nil
}

// IsTimeout reports whether err represents a deadline or network timeout.
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// IsTransport reports whether err represents a network, DNS, URL, or timeout failure.
func IsTransport(err error) bool {
	if err == nil {
		return false
	}
	if IsTimeout(err) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// Message extracts the safest public message for err, falling back to stdlib transport
// classification and finally fallback for unexpected internal errors.
func Message(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var pm PublicMessager
	if errors.As(err, &pm) {
		if msg := strings.TrimSpace(pm.PublicMessage()); msg != "" {
			return msg
		}
	}
	if IsTimeout(err) {
		return "request timed out"
	}
	if IsTransport(err) {
		return "could not connect to remote service"
	}
	return fallback
}
