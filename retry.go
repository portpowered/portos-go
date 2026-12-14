package portos

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RetryPolicy says when and how long the client waits before trying a request again.
//
// Idempotent requests (GET, PUT, DELETE and operations with an Idempotency-Key) are retried on
// network errors and on RetryableStatuses. Other requests are retried only when the server
// answers 429 or 503 with a Retry-After header, which says the request was not processed.
type RetryPolicy struct {
	// MaxAttempts is the most attempts per call, the first included; 1 disables retries. When it
	// is 0, MaxRetries+1 is used.
	MaxAttempts int
	// MaxRetries is the number of retries after the first attempt.
	//
	// Deprecated: use MaxAttempts. It applies only when MaxAttempts is 0.
	MaxRetries int
	// BaseDelay is the first backoff.
	BaseDelay time.Duration
	// MaxDelay caps one backoff.
	MaxDelay time.Duration
	// Multiplier grows the backoff after each retry; 0 means 2.
	Multiplier float64
	// Jitter waits a random time between half and all of each backoff ("equal jitter").
	Jitter bool
	// RetryableStatuses are the statuses retried; nil means 429, 502, 503 and 504.
	RetryableStatuses []int
	// MaxRetryAfter is the longest Retry-After the client waits for; a longer one returns the
	// error at once so the caller can decide.
	MaxRetryAfter time.Duration
}

// DefaultRetryableStatuses are retried when RetryPolicy.RetryableStatuses is nil.
var DefaultRetryableStatuses = []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}

// DefaultRetryPolicy makes at most 3 attempts, backing off 0.5 s then 1 s (doubling, capped at
// 8 s, with jitter), and honours a Retry-After of up to 60 s.
var DefaultRetryPolicy = RetryPolicy{
	MaxAttempts:       3,
	BaseDelay:         500 * time.Millisecond,
	MaxDelay:          8 * time.Second,
	Multiplier:        2,
	Jitter:            true,
	RetryableStatuses: DefaultRetryableStatuses,
	MaxRetryAfter:     60 * time.Second,
}

// NoRetry makes one attempt per call.
var NoRetry = RetryPolicy{MaxAttempts: 1}

func (p RetryPolicy) attempts() int {
	if p.MaxAttempts > 0 {
		return p.MaxAttempts
	}
	return p.MaxRetries + 1
}

func (p RetryPolicy) retryable(status int) bool {
	if p.RetryableStatuses == nil {
		return slices.Contains(DefaultRetryableStatuses, status)
	}
	return slices.Contains(p.RetryableStatuses, status)
}

// Clock is the time source for retry waits, throttling, token expiry and device polling. Tests
// pass a fake one so nothing really sleeps.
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

// backoff returns the wait before retry number attempt+1.
func (c *Client) backoff(p RetryPolicy, attempt int) time.Duration {
	m := p.Multiplier
	if m <= 0 {
		m = 2
	}
	f := float64(p.BaseDelay) * math.Pow(m, float64(attempt))
	d := time.Duration(f)
	if f > float64(p.MaxDelay) || d <= 0 {
		d = p.MaxDelay
	}
	if !p.Jitter {
		return d
	}
	half := d / 2
	return half + time.Duration(c.jitter()*float64(half))
}

// retryDelay decides whether resp should be retried and how long to wait first.
func (c *Client) retryDelay(p RetryPolicy, resp *http.Response, idempotent bool, attempt int) (time.Duration, bool) {
	if !p.retryable(resp.StatusCode) {
		return 0, false
	}
	ra, hasRA := parseRetryAfter(resp.Header.Get("Retry-After"), c.clock.Now())
	if !idempotent {
		// A 429 or 503 with Retry-After says the request was not processed; anything else may have been.
		if !hasRA || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
			return 0, false
		}
	}
	if hasRA {
		if ra > p.MaxRetryAfter {
			return 0, false
		}
		return ra, true
	}
	return c.backoff(p, attempt), true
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
