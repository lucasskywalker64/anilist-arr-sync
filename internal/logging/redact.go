package logging

import (
	"context"
	"net/url"
	"strings"
)

type redactContextKey struct{}

// WithRedactedOutboundPath marks an outbound request context so HTTP transport logging
// masks the entire path and query (e.g. arbitrary user-configured webhook URLs).
func WithRedactedOutboundPath(ctx context.Context) context.Context {
	return context.WithValue(ctx, redactContextKey{}, true)
}

// ShouldRedactOutboundPath reports whether the context requested full outbound path redaction.
func ShouldRedactOutboundPath(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(redactContextKey{}).(bool)
	return v
}

var sensitiveQueryKeys = map[string]struct{}{
	"apikey":     {},
	"api_key":    {},
	"token":      {},
	"password":   {},
	"pass":       {},
	"secret":     {},
	"auth":       {},
	"key":        {},
	"signature":  {},
	"sig":        {},
	"access_key": {},
}

// RedactURL returns a log-safe URL string with userinfo stripped, webhook token paths masked,
// and sensitive query parameters replaced with [REDACTED].
func RedactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	cp.User = nil
	cp.Path = redactPath(cp.Path)
	cp.RawPath = ""

	if cp.RawQuery != "" {
		values := cp.Query()
		changed := false
		for k := range values {
			if _, sensitive := sensitiveQueryKeys[strings.ToLower(k)]; sensitive {
				values.Set(k, "REDACTED")
				changed = true
			}
		}
		if changed {
			cp.RawQuery = values.Encode()
		}
	}
	return cp.String()
}

// RedactURLString parses and redacts a raw URL string for safe logging.
func RedactURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[INVALID_URL]"
	}
	return RedactURL(u)
}

// RedactWebhookURL returns only scheme + host with path and query redacted for webhook endpoints.
func RedactWebhookURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "REDACTED_WEBHOOK"
	}
	return u.Scheme + "://" + u.Host + "/REDACTED"
}

// RedactPath redacts sensitive segments in URL paths (such as Discord/Slack webhook tokens).
func RedactPath(path string) string {
	return redactPath(path)
}

func redactPath(path string) string {
	lower := strings.ToLower(path)
	// Discord webhook paths: /api/webhooks/<id>/<token> or /api/vN/webhooks/<id>/<token>
	if idx := strings.Index(lower, "/webhooks/"); idx >= 0 {
		prefix := path[:idx+len("/webhooks/")]
		rest := path[idx+len("/webhooks/"):]
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && parts[1] != "" {
			parts[1] = "REDACTED"
			for i := 2; i < len(parts); i++ {
				if parts[i] != "" {
					parts[i] = "REDACTED"
				}
			}
			return prefix + strings.Join(parts, "/")
		}
	}
	// Slack/generic /services/<T>/<B>/<token>
	if strings.HasPrefix(lower, "/services/") {
		return "/services/REDACTED"
	}
	return path
}
