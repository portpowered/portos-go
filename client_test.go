package portos

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/capabilities/brightness"
	"github.com/portpowered/portos-go/generated/capabilities/power"
	"github.com/portpowered/portos-go/generated/models"
)

// fakeClock records sleeps and advances time instantly.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return ctx.Err()
}

// fakeTransport answers each request with the next scripted response and records the requests.
type fakeTransport struct {
	mu        sync.Mutex
	responses []func(*http.Request) (*http.Response, error)
	requests  []*http.Request
	bodies    []string
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body string
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		r.Body = io.NopCloser(strings.NewReader(body))
	}
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, body)
	if len(f.responses) == 0 {
		return nil, errors.New("fakeTransport: no scripted response")
	}
	next := f.responses[0]
	f.responses = f.responses[1:]
	return next(r)
}

func respond(status int, body string, headers ...string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": {"application/json"}}
		for i := 0; i+1 < len(headers); i += 2 {
			h.Set(headers[i], headers[i+1])
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
}

func failNet(r *http.Request) (*http.Response, error) { return nil, errors.New("connection reset") }

func newTestClient(t *testing.T, ft *fakeTransport, opts ...Option) (*Client, *fakeClock) {
	t.Helper()
	clk := &fakeClock{now: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
	all := append([]Option{WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}), WithClock(clk), WithToken("tok")}, opts...)
	c, err := NewClient(all...)
	if err != nil {
		t.Fatal(err)
	}
	c.jitter = func() float64 { return 0 }
	return c, clk
}

func TestRequestShapeAndPagination(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(200, `{"results":[{"id":"e1","name":{"type":"PLAIN","value":"One"},"type":"LIGHT","interfaces":[],"ownerId":"o","enablement":"ENABLED"}],"paginationContext":{"nextToken":"p2"}}`),
		respond(200, `{"results":[{"id":"e2","name":{"type":"PLAIN","value":"Two"},"type":"LIGHT","interfaces":[],"ownerId":"o","enablement":"ENABLED"}],"paginationContext":{}}`),
	}}
	c, _ := newTestClient(t, ft, WithUserAgent("test/1"))
	var ids []string
	for ep, err := range c.ListEndpoints(context.Background(), &api.ListEndpointsParams{MaxResults: Ptr[int64](1), Type: Ptr("LIGHT")}) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ep.ID)
	}
	if strings.Join(ids, ",") != "e1,e2" {
		t.Fatalf("ids = %v", ids)
	}
	r0, r1 := ft.requests[0], ft.requests[1]
	if r0.Method != "GET" || r0.URL.Path != "/endpoints" || r0.URL.Query().Get("maxResults") != "1" || r0.URL.Query().Get("type") != "LIGHT" || r0.URL.Query().Has("nextToken") {
		t.Errorf("page 1 request: %s %s", r0.Method, r0.URL)
	}
	if r1.URL.Query().Get("nextToken") != "p2" || r1.URL.Query().Get("maxResults") != "1" {
		t.Errorf("page 2 request: %s", r1.URL)
	}
	if got := r0.Header.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q", got)
	}
	if got, want := r0.Header.Get("User-Agent"), "portos-go/"+Version+" contract/"+ContractVersion+" test/1"; got != want {
		t.Errorf("User-Agent = %q, want %q", got, want)
	}
}

func TestRetryAfterOnIdempotent429(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(429, `{"code":"RATE_LIMIT_EXCEEDED","family":"RATE_LIMIT","message":"slow down"}`, "Retry-After", "7"),
		failNet,
		respond(503, ``),
		respond(200, `{"results":[]}`),
	}}
	four := DefaultRetryPolicy
	four.MaxAttempts = 4
	c, clk := newTestClient(t, ft, WithRetry(four))
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	// Retry-After 7s, then backoff 500ms<<1 and 500ms<<2 with zero jitter (half of each).
	want := []time.Duration{7 * time.Second, 500 * time.Millisecond, time.Second}
	if len(clk.sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", clk.sleeps, want)
	}
	for i := range want {
		if clk.sleeps[i] != want[i] {
			t.Errorf("sleep %d = %v, want %v", i, clk.sleeps[i], want[i])
		}
	}
}

func TestNonIdempotentRetriesOnlyWithRetryAfter(t *testing.T) {
	post := func() *api.Request {
		return &api.Request{OperationID: "op", Method: "POST", Path: "/x", Body: map[string]int{"a": 1}, Auth: true}
	}
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(503, `{"code":"PROVIDER_SERVICE_UNAVAILABLE","family":"PROVIDER_UNAVAILABLE","message":"down"}`),
	}}
	c, clk := newTestClient(t, ft)
	err := c.Do(context.Background(), post(), nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 503 || ae.Family != "PROVIDER_UNAVAILABLE" || ae.Code != "PROVIDER_SERVICE_UNAVAILABLE" || ae.Message != "down" {
		t.Fatalf("err = %#v", err)
	}
	if len(clk.sleeps) != 0 || len(ft.requests) != 1 {
		t.Fatalf("POST without Retry-After was retried: %d requests", len(ft.requests))
	}

	ft = &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(429, ``, "Retry-After", "2"), respond(200, `{}`)}}
	c, clk = newTestClient(t, ft)
	if err := c.Do(context.Background(), post(), nil); err != nil {
		t.Fatal(err)
	}
	if len(clk.sleeps) != 1 || clk.sleeps[0] != 2*time.Second || ft.bodies[0] != ft.bodies[1] {
		t.Fatalf("sleeps = %v, bodies %q", clk.sleeps, ft.bodies)
	}
}

func TestIdempotencyKey(t *testing.T) {
	// Control (upsertMessageRequest declares Idempotency-Key) retries a 503 with the same key.
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(503, `{}`), respond(200, `{"id":"m","status":"QUEUED"}`)}}
	c, _ := newTestClient(t, ft)
	if _, err := c.Control(context.Background(), EndpointTarget("x"), power.TurnOn()); err != nil {
		t.Fatal(err)
	}
	k0, k1 := ft.requests[0].Header.Get("Idempotency-Key"), ft.requests[1].Header.Get("Idempotency-Key")
	if len(k0) != 36 || k0 != k1 || ft.bodies[0] != ft.bodies[1] {
		t.Fatalf("retry changed key or body: %q, %q", k0, k1)
	}

	// The context key beats the generated one, the params key beats both, GETs carry none.
	ft = &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(200, `{"id":"m"}`), respond(200, `{"id":"m"}`), respond(200, `{"results":[]}`),
	}}
	c, _ = newTestClient(t, ft)
	ctx := WithIdempotencyKey(context.Background(), "mine")
	if _, err := c.Control(ctx, EndpointTarget("x"), power.TurnOn()); err != nil {
		t.Fatal(err)
	}
	key := models.IdempotencyKeyValue("param")
	body := &models.CreateMessageRequest{Target: models.CreateMessageTarget{ID: Ptr("x")}}
	if _, err := c.Messages.UpsertRequest(ctx, &api.UpsertMessageRequestParams{IdempotencyKey: &key}, body); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Endpoints.List(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"mine", "param", ""} {
		if got := ft.requests[i].Header.Get("Idempotency-Key"); got != want {
			t.Errorf("request %d Idempotency-Key = %q, want %q", i, got, want)
		}
	}
}

func TestWaitForResult(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(200, `{"id":"m1","status":"QUEUED"}`, "ETag", `"v1"`),
		respond(304, ``, "ETag", `"v1"`),
		respond(200, `{"id":"m1","status":"IN_PROGRESS"}`, "ETag", `"v2"`),
		respond(200, `{"id":"m1","status":"SUCCEEDED","results":[{"targetId":"x","routeId":"r"}]}`, "ETag", `"v3"`),
	}}
	c, clk := newTestClient(t, ft)
	mr, err := c.WaitForResult(context.Background(), "port1/p/x/message-requests/m 1")
	if err != nil || mr.Status != models.MessageRequestStatusSucceeded || len(mr.Results) != 1 {
		t.Fatalf("mr = %+v, err = %v", mr, err)
	}
	want := []struct{ inm, prefer string }{{"", ""}, {`"v1"`, "wait=25"}, {`"v1"`, "wait=25"}, {`"v2"`, "wait=25"}}
	for i, r := range ft.requests {
		if r.URL.EscapedPath() != "/message-requests/port1%2Fp%2Fx%2Fmessage-requests%2Fm%201" && r.URL.EscapedPath() != "/message-requests/port1/p/x/message-requests/m%201" {
			t.Errorf("request %d path %s", i, r.URL.EscapedPath())
		}
		if r.Header.Get("If-None-Match") != want[i].inm || r.Header.Get("Prefer") != want[i].prefer {
			t.Errorf("request %d: If-None-Match %q Prefer %q", i, r.Header.Get("If-None-Match"), r.Header.Get("Prefer"))
		}
	}
	// The 304 came back at once on the fake clock, so the loop paused once instead of spinning.
	if len(clk.sleeps) != 1 || clk.sleeps[0] != time.Second {
		t.Errorf("sleeps = %v", clk.sleeps)
	}

	// A final status returns without long polling; a failure is returned, not retried.
	ft = &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(200, `{"id":"m","status":"FAILED"}`)}}
	c, _ = newTestClient(t, ft)
	if mr, err := c.WaitForResult(context.Background(), "m"); err != nil || mr.Status != "FAILED" || len(ft.requests) != 1 {
		t.Errorf("final: %+v %v", mr, err)
	}
	if !IsFinal("SOME_NEW_STATUS") || IsFinal(models.MessageRequestStatusInProgress) {
		t.Error("IsFinal")
	}
}

func TestRetryAfterTooLongIsNotWaited(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(429, `{}`, "Retry-After", "3600")}}
	c, clk := newTestClient(t, ft)
	_, err := c.Endpoints.List(context.Background(), nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.RetryAfter != time.Hour || len(clk.sleeps) != 0 {
		t.Fatalf("err = %v, sleeps = %v", err, clk.sleeps)
	}
}

func TestControlBody(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(200, `{"id":"m1","status":"QUEUED"}`)}}
	c, _ := newTestClient(t, ft)
	resp, err := c.Control(context.Background(), EndpointTarget("port1/principals/p/endpoints/e"),
		brightness.SetBrightness(models.BrightnessInterfaceSetBrightnessMessage{Brightness: 40}),
		WithResponseType(models.CreateMessageRequestResponseTypeSync))
	if err != nil || resp.ID != "m1" || resp.Status != models.MessageRequestStatusQueued {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	r := ft.requests[0]
	if r.Method != "POST" || r.URL.Path != "/message-requests" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("request: %s %s %s", r.Method, r.URL, r.Header.Get("Content-Type"))
	}
	want := `{"message":{"header":{"namespace":"port1/systems/zero/capability-interfaces/brightness","name":"set-brightness","version":"1.0"},"body":{"brightness":40}},"responseType":"SYNC","target":{"id":"port1/principals/p/endpoints/e","type":"ENDPOINT"}}`
	if ft.bodies[0] != want {
		t.Errorf("body\n got %s\nwant %s", ft.bodies[0], want)
	}
}

func TestRefreshTokenAndRetryOn401(t *testing.T) {
	var tokenCalls int
	ft := &fakeTransport{}
	ft.responses = []func(*http.Request) (*http.Response, error){
		func(r *http.Request) (*http.Response, error) { // token endpoint
			tokenCalls++
			_ = r.ParseForm()
			if r.URL.String() != "https://auth.test/token" || r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "r1" || r.PostForm.Get("client_id") != "cli" {
				t.Errorf("token request: %s %v", r.URL, r.PostForm)
			}
			return respond(200, `{"access_token":"a1","expires_in":3600,"refresh_token":"r2"}`)(r)
		},
		respond(401, `{"code":"UNAUTHORIZED","family":"UNAUTHORIZED","message":"expired"}`),
		func(r *http.Request) (*http.Response, error) { // refresh after 401, with the rotated token
			tokenCalls++
			_ = r.ParseForm()
			if r.PostForm.Get("refresh_token") != "r2" {
				t.Errorf("second refresh used %q", r.PostForm.Get("refresh_token"))
			}
			return respond(200, `{"access_token":"a2","expires_in":3600}`)(r)
		},
		respond(200, `{"results":[]}`),
		respond(200, `{"results":[]}`),
	}
	var rotated string
	clk := &fakeClock{now: time.Unix(0, 0)}
	c, err := NewClient(WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}), WithClock(clk),
		WithRefreshToken(RefreshConfig{RefreshToken: "r1", ClientID: "cli", TokenURL: "https://auth.test/token", OnRotate: func(s string) { rotated = s }}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := ft.requests[3].Header.Get("Authorization"); got != "Bearer a2" {
		t.Errorf("retry Authorization = %q", got)
	}
	if rotated != "r2" {
		t.Errorf("OnRotate got %q", rotated)
	}
	// Cached until a minute before expiry.
	clk.now = clk.now.Add(58 * time.Minute)
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 2 || ft.requests[4].Header.Get("Authorization") != "Bearer a2" {
		t.Errorf("token calls = %d", tokenCalls)
	}
	clk.now = clk.now.Add(time.Minute + time.Second)
	if _, err := c.Endpoints.List(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "no scripted response") {
		t.Errorf("expired token was not refreshed: %v", err)
	}
}

func TestTokenEndpointError(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(400, `{"error":"invalid_grant","error_description":"refresh token revoked"}`),
	}}
	src := NewRefreshTokenSource(RefreshConfig{RefreshToken: "r", ClientID: "c", TokenURL: "https://auth.test/token", HTTPClient: &http.Client{Transport: ft}})
	_, err := src.Token(context.Background())
	var oe *OAuthError
	if !errors.As(err, &oe) || oe.Code != "invalid_grant" || oe.StatusCode != 400 {
		t.Fatalf("err = %v", err)
	}
}

func TestPathParamsAndMissing(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){respond(204, ``)}}
	c, _ := newTestClient(t, ft)
	if err := c.DeleteSubscription(context.Background(), "port1/principals/p 1/subscriptions/s", `"e1"`); err != nil {
		t.Fatal(err)
	}
	if got := ft.requests[0].URL.EscapedPath(); got != "/port1/principals/p%201/subscriptions/s" || ft.requests[0].Header.Get("If-Match") != `"e1"` {
		t.Errorf("path = %s, If-Match = %q", got, ft.requests[0].Header.Get("If-Match"))
	}
	err := c.Subscriptions.Delete(context.Background(), &api.DeleteSubscriptionParams{Namespace: "port1"})
	if !errors.Is(err, api.ErrMissingParameter) {
		t.Errorf("err = %v", err)
	}
	if _, err := ParseResourceID("port1/x"); err == nil {
		t.Error("ParseResourceID accepted a short ID")
	}
}

func TestQueryEndpointsFollowsBodyToken(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){
		respond(200, `{"results":[{"id":"a"}],"paginationContext":{"nextToken":"t2"}}`),
		respond(200, `{"results":[{"id":"b"}]}`),
	}}
	c, _ := newTestClient(t, ft)
	var ids []string
	for ep, err := range c.QueryEndpoints(context.Background(), And(Match("type", "LIGHT"), Not(Match("name", "x"))), WithPageSize(1), WithAttributes()) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ep.ID)
	}
	if strings.Join(ids, ",") != "a,b" {
		t.Fatalf("ids = %v", ids)
	}
	want0 := `{"expand":["interfaces.attributes"],"paginationContext":{"maxResults":1},"query":{"and":[{"match":{"key":"type","value":"LIGHT"}},{"not":{"match":{"key":"name","value":"x"}}}]}}`
	if ft.bodies[0] != want0 {
		t.Errorf("body 0 = %s", ft.bodies[0])
	}
	if !strings.Contains(ft.bodies[1], `"paginationContext":{"maxResults":1,"nextToken":"t2"}`) {
		t.Errorf("body 1 = %s", ft.bodies[1])
	}
}

func TestOpenEnumsUnionsAndOpt(t *testing.T) {
	// An unknown enum value and an unknown union variant survive a decode/encode round trip.
	in := `{"target":{"id":"x"},"message":{"header":{"namespace":"future/ns","name":"new-thing","version":"9.0"},"body":{"x":1}}}`
	var r models.CreateMessageRequest
	if err := json.Unmarshal([]byte(in), &r); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(r)
	if string(out) != `{"message":{"header":{"namespace":"future/ns","name":"new-thing","version":"9.0"},"body":{"x":1}},"target":{"id":"x"}}` {
		t.Errorf("union round trip: %s", out)
	}
	var fam models.ErrorFamily
	_ = json.Unmarshal([]byte(`"BRAND_NEW"`), &fam)
	if fam != "BRAND_NEW" || fam.IsKnown() || !models.ErrorFamilyNotFound.IsKnown() {
		t.Errorf("open enum: %q", fam)
	}
	// Opt tells absent, null and a value apart.
	var s models.Subscription
	_ = json.Unmarshal([]byte(`{"id":"s","query":{},"target":{},"expiresAt":null}`), &s)
	if !s.ExpiresAt.IsNull() {
		t.Error("expiresAt null not kept")
	}
	b, _ := json.Marshal(models.Subscription{ID: "s"})
	if strings.Contains(string(b), "expiresAt") {
		t.Errorf("absent Opt encoded: %s", b)
	}
	b, _ = json.Marshal(models.Subscription{ID: "s", ExpiresAt: Null[string]()})
	if !strings.Contains(string(b), `"expiresAt":null`) {
		t.Errorf("null Opt: %s", b)
	}
	// Attribute decoders.
	v, err := power.DecodePower(map[string]any{"value": "ON"})
	if err != nil || string(v.Value) != "ON" {
		t.Errorf("DecodePower = %+v, %v", v, err)
	}
}

func TestContextCancelStopsRetries(t *testing.T) {
	ft := &fakeTransport{responses: []func(*http.Request) (*http.Response, error){failNet, failNet}}
	c, _ := newTestClient(t, ft)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Endpoints.List(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
