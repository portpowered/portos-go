package portos

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/portpowered/portos-go/generated/api"
)

func TestThrottleLimitsConcurrency(t *testing.T) {
	th := newThrottler(Throttle{MaxConcurrent: 2}, &fakeClock{})
	r1, _ := th.acquire(context.Background())
	r2, _ := th.acquire(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := th.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("third request got a slot: %v", err)
	}
	r1()
	r1() // releasing twice frees one slot only
	r3, err := th.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := th.acquire(ctx); err == nil {
		t.Fatal("double release freed two slots")
	}
	r2()
	r3()
}

func TestThrottleRateUsesClock(t *testing.T) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	th := newThrottler(Throttle{RequestsPerSecond: 2}, clk)
	for i := 0; i < 3; i++ {
		release, err := th.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if len(clk.sleeps) != 2 || clk.sleeps[0] != 500*time.Millisecond || clk.sleeps[1] != 500*time.Millisecond {
		t.Fatalf("sleeps %v, want [500ms 500ms]", clk.sleeps)
	}
}

func TestObserverRedactsAndRequestID(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(502, `{}`, "X-Request-Id", "req-1"),
		respond(200, `{"results":[]}`, "X-Request-Id", "req-2", "Set-Cookie", "s=1"),
	}}
	var seen []Exchange
	c, _ := newTestClient(t, ft, WithObserver(func(e Exchange) { seen = append(seen, e) }), WithHeader("X-Team", "home"))
	var info ResponseInfo
	if _, err := c.Endpoints.List(WithResponseInfo(context.Background(), &info), nil); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0].StatusCode != 502 || seen[0].RequestID != "req-1" || seen[1].Attempt != 1 || seen[1].OperationID != "listEndpoints" {
		t.Fatalf("exchanges %+v", seen)
	}
	if seen[0].RequestHeader.Get("Authorization") != Redacted || seen[1].ResponseHeader.Get("Set-Cookie") != Redacted || seen[0].RequestHeader.Get("X-Team") != "home" {
		t.Errorf("headers %v / %v", seen[0].RequestHeader, seen[1].ResponseHeader)
	}
	if ft.requests[0].Header.Get("Authorization") != "Bearer tok" {
		t.Error("redaction changed the request itself")
	}
	if info.StatusCode != 200 || info.RequestID != "req-2" {
		t.Errorf("info %+v", info)
	}

	ft = &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(404, `{"code":"NOT_FOUND"}`, "X-Request-Id", "req-3")}}
	c, _ = newTestClient(t, ft)
	_, err := c.Endpoints.List(context.Background(), nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.RequestID != "req-3" {
		t.Errorf("APIError %v", err)
	}
}

func TestRequestOptions(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(503, `{}`)}}
	c, clk := newTestClient(t, ft, WithHeader("X-Team", "home"))
	ctx := WithRequestOptions(context.Background(), RequestOptions{Retry: &NoRetry, Header: http.Header{"X-Team": {"away"}, "Prefer": {"wait=5"}}, Timeout: time.Second})
	if _, err := c.Endpoints.List(ctx, nil); !IsStatus(err, 503) {
		t.Fatalf("err %v", err)
	}
	r := ft.requests[0]
	if len(ft.requests) != 1 || len(clk.sleeps) != 0 || r.Header.Get("X-Team") != "away" || r.Header.Get("Prefer") != "wait=5" {
		t.Errorf("requests %d, headers %v", len(ft.requests), r.Header)
	}
	if dl, ok := r.Context().Deadline(); !ok || time.Until(dl) > time.Second {
		t.Errorf("per-request timeout not applied: %v %v", dl, ok)
	}

	// An idempotency key makes a write safe to retry on 502.
	ft = &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(502, `{}`), respond(200, `{}`)}}
	c, _ = newTestClient(t, ft)
	post := func() error {
		return c.Do(WithRequestOptions(context.Background(), RequestOptions{IdempotencyKey: "k1"}), postReq(), nil)
	}
	if err := post(); err != nil || ft.requests[1].Header.Get("Idempotency-Key") != "k1" {
		t.Fatalf("err %v", err)
	}
}

func TestBackoffWithoutJitter(t *testing.T) {
	c, _ := newTestClient(t, &fakeTransport{})
	p := RetryPolicy{MaxAttempts: 6, BaseDelay: 500 * time.Millisecond, MaxDelay: 3 * time.Second, Multiplier: 3}
	var got []time.Duration
	for i := 0; i < 4; i++ {
		got = append(got, c.backoff(p, i))
	}
	want := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second, 3 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff %v, want %v", got, want)
		}
	}
}

func TestEnvTokenFallback(t *testing.T) {
	t.Setenv("PORTOS_ACCESS_TOKEN", "")
	t.Setenv("PORTOS_TOKEN", "envtok")
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(200, `{"results":[]}`)}}
	c, err := NewClient(WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil || ft.requests[0].Header.Get("Authorization") != "Bearer envtok" {
		t.Fatalf("err %v, Authorization %q", err, ft.requests[0].Header.Get("Authorization"))
	}
}

func postReq() *api.Request {
	return &api.Request{OperationID: "op", Method: "POST", Path: "/x", Body: map[string]int{"a": 1}, Auth: true}
}
