package anilist

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestParseRetryAfter_BackoffCappedAtMax(t *testing.T) {
	c := NewClient("")
	// Test high attempt number that would otherwise overflow int64 nanoseconds
	d := c.retryDelay(http.Header{}, 50)
	if d != defaultMaxBackoff {
		t.Fatalf("expected backoff capped at %v, got %v", defaultMaxBackoff, d)
	}

	// Test attempt 0 stays within [backoffBase, backoffBase + 25% jitter]
	d0 := c.retryDelay(http.Header{}, 0)
	maxD0 := c.backoffBase + c.backoffBase/4
	if d0 < c.backoffBase || d0 > maxD0 {
		t.Fatalf("expected attempt 0 delay in [%v, %v], got %v", c.backoffBase, maxD0, d0)
	}
}

func TestParseRetryAfter_RetryAfterHeaderCappedAtMax(t *testing.T) {
	c := NewClient("")

	// Explicit seconds exceeding defaultMaxBackoff
	h := http.Header{"Retry-After": []string{"3600"}}
	dNumeric := c.retryDelay(h, 0)
	if dNumeric != defaultMaxBackoff {
		t.Fatalf("expected Retry-After seconds capped at %v, got %v", defaultMaxBackoff, dNumeric)
	}

	// Explicit HTTP date exceeding defaultMaxBackoff
	futureDate := time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)
	h = http.Header{"Retry-After": []string{futureDate}}
	dDate := c.retryDelay(h, 0)
	if dDate != defaultMaxBackoff {
		t.Fatalf("expected Retry-After HTTP date capped at %v, got %v", defaultMaxBackoff, dDate)
	}

	// Explicit seconds under cap
	h = http.Header{"Retry-After": []string{"30"}}
	dNormal := c.retryDelay(h, 0)
	if dNormal != 30*time.Second {
		t.Fatalf("expected 30 seconds, got %v", dNormal)
	}

	// Retry-After <= 0 and past HTTP-date enforce minimum 1s wait floor
	h = http.Header{"Retry-After": []string{"0"}}
	if got := c.retryDelay(h, 0); got != time.Second {
		t.Fatalf("Retry-After: 0 gave %v, want 1s floor", got)
	}
	h = http.Header{"Retry-After": []string{"-5"}}
	if got := c.retryDelay(h, 0); got != time.Second {
		t.Fatalf("Retry-After: -5 gave %v, want 1s floor", got)
	}
	pastDate := time.Now().Add(-5 * time.Second).UTC().Format(http.TimeFormat)
	h = http.Header{"Retry-After": []string{pastDate}}
	if got := c.retryDelay(h, 0); got != time.Second {
		t.Fatalf("past HTTP-date gave %v, want 1s floor", got)
	}

	// X-RateLimit-Reset fallback when Retry-After is absent
	futureEpoch := time.Now().Add(12 * time.Second).Unix()
	h = http.Header{}
	h.Set("X-RateLimit-Reset", strconv.FormatInt(futureEpoch, 10))
	if got := c.retryDelay(h, 0); got < 10*time.Second || got > 13*time.Second {
		t.Fatalf("X-RateLimit-Reset gave %v, want ~12s", got)
	}
	pastEpoch := time.Now().Add(-10 * time.Second).Unix()
	h = http.Header{}
	h.Set("X-RateLimit-Reset", strconv.FormatInt(pastEpoch, 10))
	if got := c.retryDelay(h, 0); got != time.Second {
		t.Fatalf("past X-RateLimit-Reset gave %v, want 1s floor", got)
	}
	h = http.Header{}
	h.Set("X-RateLimit-Reset", "0")
	if got := c.retryDelay(h, 0); got != time.Second {
		t.Fatalf("X-RateLimit-Reset: 0 gave %v, want 1s floor", got)
	}
}

func TestDefaultHeaderless429BackoffSpansPast60Seconds(t *testing.T) {
	c := NewClient("")
	var total time.Duration
	for attempt := 0; attempt < c.maxRetries; attempt++ {
		total += c.retryDelay(http.Header{}, attempt)
	}
	if total <= time.Minute {
		t.Fatalf("headerless 429 total backoff = %v, want > 1m", total)
	}
}

func TestLimiter_CanceledRequestsDoNotAccumulateDebt(t *testing.T) {
	// 60 requests per minute = 1 second interval
	l := newLimiter(60)

	// First request succeeds immediately
	if err := l.wait(context.Background()); err != nil {
		t.Fatalf("unexpected error on first wait: %v", err)
	}

	// Spawn several requests with already-canceled contexts
	for i := 0; i < 5; i++ {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := l.wait(canceledCtx); err == nil {
			t.Fatalf("expected error on canceled context, got nil")
		}
	}

	// An active request should not be pushed 5 seconds into the future.
	// It should only have to wait for the remaining time of the 1-second interval since the first request.
	if time.Until(l.lastExecuted) > l.interval {
		t.Fatalf("lastExecuted is too far in the future (%v), debt accumulated", l.lastExecuted)
	}
}

func TestLimiter_ContextCancellationDuringWaitDoesNotAccumulateDebt(t *testing.T) {
	// 60 requests per minute = 1 second interval
	l := newLimiter(60)

	if err := l.wait(context.Background()); err != nil {
		t.Fatalf("unexpected error on first wait: %v", err)
	}

	// Start a request that will wait on the timer, but cancel after 10ms
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	if err := l.wait(timeoutCtx); err == nil {
		t.Fatal("expected timeout error, got nil")
	}

	// Verify lastExecuted was not advanced into the future by the canceled wait
	if time.Until(l.lastExecuted) > 0 {
		t.Fatalf("lastExecuted should not have been advanced into the future, got %v", l.lastExecuted)
	}
}

func limiterInterval(l *limiter) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.interval
}

func TestDefaultClientPacingAndDynamicAdaptation(t *testing.T) {
	c := NewClient("")
	wantDefault := time.Minute / 25
	if limiterInterval(c.rateLimiter) != wantDefault {
		t.Fatalf("default interval = %v, want %v", limiterInterval(c.rateLimiter), wantDefault)
	}

	// Adapts from X-RateLimit-Limit with 85% margin and 80 RPM cap.
	cases := []struct {
		header  string
		wantRPM int
	}{
		{"30", 25},
		{"90", 76},
		{"200", 80},
		{"10", 8},
		{"1", 1},
	}
	for _, tc := range cases {
		h := http.Header{}
		h.Set("X-RateLimit-Limit", tc.header)
		c.observeRateLimitHeaders(t.Context(), h, http.StatusOK)
		want := time.Minute / time.Duration(tc.wantRPM)
		if got := limiterInterval(c.rateLimiter); got != want {
			t.Errorf("X-RateLimit-Limit=%s: interval = %v, want %v (%d RPM)", tc.header, got, want, tc.wantRPM)
		}
	}

	// Explicit WithRateLimit stays fixed and ignores X-RateLimit-Limit.
	fixed := NewClient("", WithRateLimit(600))
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "30")
	fixed.observeRateLimitHeaders(t.Context(), h, http.StatusOK)
	if got := limiterInterval(fixed.rateLimiter); got != time.Minute/600 {
		t.Fatalf("explicit WithRateLimit interval changed to %v, want %v", got, time.Minute/600)
	}
}

func TestObserveRemainingZeroWithoutResetAppliesBoundedCooldown(t *testing.T) {
	c := NewClient("")
	before := time.Now()
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	c.observeRateLimitHeaders(t.Context(), h, http.StatusOK)

	c.rateLimiter.mu.Lock()
	blockedUntil := c.rateLimiter.blockedUntil
	rlUntil := c.rateLimiter.rateLimitedUntil
	c.rateLimiter.mu.Unlock()

	delay := blockedUntil.Sub(before)
	if delay < 14*time.Second || delay > 16*time.Second {
		t.Fatalf("remaining=0 cooldown = %v, want ~15s", delay)
	}
	if !rlUntil.IsZero() {
		t.Fatalf("expected proactive remaining=0 cooldown not to set rateLimitedUntil, got %v", rlUntil)
	}

	// Elapsed X-RateLimit-Reset with remaining=0 must not apply the 15s fallback cooldown.
	c2 := NewClient("")
	h2 := http.Header{}
	h2.Set("X-RateLimit-Remaining", "0")
	h2.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(-2*time.Second).Unix(), 10))
	c2.observeRateLimitHeaders(t.Context(), h2, http.StatusOK)
	c2.rateLimiter.mu.Lock()
	c2Blocked := c2.rateLimiter.blockedUntil
	c2.rateLimiter.mu.Unlock()
	if !c2Blocked.IsZero() {
		t.Fatalf("expected elapsed X-RateLimit-Reset not to set cooldown, got %v", c2Blocked)
	}

	// Non-429 proactive cooldown with a later deadline must not clear an active 429 rateLimitedUntil.
	l := newLimiter(600)
	rlDeadline := time.Now().Add(30 * time.Second)
	l.blockUntil(rlDeadline, true)
	l.blockUntil(time.Now().Add(45*time.Second), false)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.wait(ctx); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited fail-fast to survive later non-429 blockUntil, got %v", err)
	}
}

func TestLimiter_WaitRechecksCooldownAddedDuringSleep(t *testing.T) {
	t.Run("fails_fast_when_429_cooldown_added_mid_sleep", func(t *testing.T) {
		// 600 RPM = 100ms interval.
		l := newLimiter(600)
		if err := l.wait(context.Background()); err != nil {
			t.Fatalf("first wait failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- l.wait(ctx)
		}()

		time.Sleep(25 * time.Millisecond)
		l.blockUntil(time.Now().Add(30*time.Second), true)

		if err := <-done; !errors.Is(err, ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited after 429 cooldown added mid-sleep, got %v", err)
		}
	})

	t.Run("extends_wait_when_cooldown_added_mid_sleep", func(t *testing.T) {
		// 1200 RPM = 50ms interval.
		l := newLimiter(1200)
		if err := l.wait(context.Background()); err != nil {
			t.Fatalf("first wait failed: %v", err)
		}

		start := time.Now()
		done := make(chan error, 1)
		go func() {
			done <- l.wait(context.Background())
		}()

		time.Sleep(15 * time.Millisecond)
		l.blockUntil(start.Add(180*time.Millisecond), false)

		if err := <-done; err != nil {
			t.Fatalf("wait failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed < 160*time.Millisecond {
			t.Fatalf("expected waiter to observe cooldown added mid-sleep (>=160ms), woke after %v", elapsed)
		}
	})
}
