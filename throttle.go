package portos

import (
	"context"
	"sync"
	"time"
)

// Throttle limits the requests a client sends. The zero value (the default) limits nothing.
// Every attempt counts, retries included.
type Throttle struct {
	// MaxConcurrent caps the requests in flight; 0 is unlimited.
	MaxConcurrent int
	// RequestsPerSecond is the token bucket's refill rate; 0 is unlimited.
	RequestsPerSecond float64
	// Burst is the bucket size: how many requests may start at once after a quiet spell. 0 means 1.
	Burst int
}

type throttler struct {
	sem   chan struct{}
	rate  float64
	burst float64
	clock Clock

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func newThrottler(t Throttle, clock Clock) *throttler {
	if t.MaxConcurrent <= 0 && t.RequestsPerSecond <= 0 {
		return nil
	}
	th := &throttler{rate: t.RequestsPerSecond, burst: float64(max(t.Burst, 1)), clock: clock}
	th.tokens = th.burst
	th.last = clock.Now()
	if t.MaxConcurrent > 0 {
		th.sem = make(chan struct{}, t.MaxConcurrent)
	}
	return th
}

// acquire waits for a rate token and a concurrency slot; call the returned release when the
// request is done.
func (t *throttler) acquire(ctx context.Context) (release func(), err error) {
	if t == nil {
		return func() {}, nil
	}
	if t.rate > 0 {
		t.mu.Lock()
		now := t.clock.Now()
		t.tokens = min(t.burst, t.tokens+now.Sub(t.last).Seconds()*t.rate)
		t.last = now
		t.tokens-- // reserve; a negative balance is the wait owed
		wait := time.Duration(-t.tokens / t.rate * float64(time.Second))
		t.mu.Unlock()
		if wait > 0 {
			if err := t.clock.Sleep(ctx, wait); err != nil {
				return nil, err
			}
		}
	}
	if t.sem == nil {
		return func() {}, nil
	}
	select {
	case t.sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-t.sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
