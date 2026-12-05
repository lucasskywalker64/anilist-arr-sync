package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

type loggingRoundTripper struct {
	base *http.Transport
}

func (l *loggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := l.base.RoundTrip(req)

	logger := logging.Component("runtime")
	if logger.Enabled(req.Context(), slog.LevelDebug) {
		redactFull := logging.ShouldRedactOutboundPath(req.Context())
		redactedURL := logging.RedactURL(req.URL)
		if redactFull && req.URL != nil {
			redactedURL = logging.RedactWebhookURL(req.URL.String())
		}
		if err != nil {
			logger.Debug("outbound http request failed",
				"method", req.Method,
				"url", redactedURL,
				"durationMs", time.Since(start).Milliseconds(),
				"err", logging.RedactError(err, redactFull),
			)
		} else {
			logger.Debug("outbound http request",
				"method", req.Method,
				"url", redactedURL,
				"status", resp.StatusCode,
				"durationMs", time.Since(start).Milliseconds(),
			)
		}
	}
	return resp, err
}

func (l *loggingRoundTripper) CloseIdleConnections() {
	l.base.CloseIdleConnections()
}

func outboundClient(cfg config.Config) (*http.Client, error) {
	proxyURL, err := cfg.ProxyURL()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if proxyURL != nil {
		transport.Proxy = func(r *http.Request) (*url.URL, error) {
			host := r.URL.Hostname()
			if cfg.ProxyBypassLocalAddresses {
				ip := net.ParseIP(host)
				if strings.EqualFold(host, "localhost") || !strings.ContainsAny(host, ".:") || (ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())) {
					return nil, nil
				}
			}
			for _, ignored := range strings.Split(cfg.ProxyIgnoredAddresses, ",") {
				ignored = strings.TrimSpace(ignored)
				if ignored != "" && (strings.EqualFold(host, ignored) || strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(strings.TrimPrefix(ignored, "*.")))) {
					return nil, nil
				}
			}
			return proxyURL, nil
		}
	}
	return &http.Client{Transport: &loggingRoundTripper{base: transport}, Timeout: 60 * time.Second}, nil
}
