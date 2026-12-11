package portos

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RetryPolicy says when and how long the client waits before trying a request again.
//
// Idempotent requests (GET, PUT, DELETE and operations with an Idempotency-Key) are retried on
// network errors and on 429, 502, 503 and 504. Other requests are retried only when the server
// answers 429 or 503 with a Retry-After header, which says the request was not processed.
type RetryPolicy struct {
	// MaxRetries is the number of retries after the first attempt; 0 disables retries.
	MaxRetries int
	// BaseDelay is the first backoff; each retry doubles it, with jitter.
	BaseDelay time.Duration
	// MaxDelay caps one backoff.
	MaxDelay time.Duration
	// MaxRetryAfter is the longest Retry-After the client waits for; a longer one returns the
	// error at once so the caller can decide.
	MaxRetryAfter time.Duration
}

// DefaultRetryPolicy retries 3 times, starting at 500ms and capping a wait at 8s (60s when the
// server sends Retry-After).
var DefaultRetryPolicy = RetryPolicy{MaxRetries: 3, BaseDelay: 500 * time.Millisecond, MaxDelay: 8 * time.Second, MaxRetryAfter: 60 * time.Second}

// Clock is the time source for retry waits and token expiry.
type Clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx ends, returning ctx.Err() in that case.
	Sleep(ctx context.Context, d time.Duration) error
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SystemClock is the real clock.
var SystemClock Clock = systemClock{}

// backoff returns the wait before retry number attempt+1: exponential with equal jitter.
func (c *Client) backoff(attempt int) time.Duration {
	d := c.retry.BaseDelay << attempt
	if d <= 0 || d > c.retry.MaxDelay {
		d = c.retry.MaxDelay
	}
	half := d / 2
	return half + time.Duration(c.jitter()*float64(half))
}

// retryDelay decides whether resp should be retried and how long to wait first.
func (c *Client) retryDelay(resp *http.Response, idempotent bool, attempt int) (time.Duration, bool) {
	ra, hasRA := parseRetryAfter(resp.Header.Get("Retry-After"), c.clock.Now())
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		if !idempotent && !hasRA {
			return 0, false
		}
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		if !idempotent {
			return 0, false
		}
	default:
		return 0, false
	}
	if hasRA {
		if ra > c.retry.MaxRetryAfter {
			return 0, false
		}
		return ra, true
	}
	return c.backoff(attempt), true
}

// parseRetryAfter reads delay-seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			secs = 0
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}
