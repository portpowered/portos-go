package portos

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/contract"
)

// Version is the SDK version, sent in the User-Agent.
const Version = "0.2.0"

// ContractVersion is the @portpowered/reference-data version the SDK was generated from.
const ContractVersion = contract.Version

// SpecHash identifies the exact contract files the SDK was generated from.
const SpecHash = contract.SpecHash

// DefaultBaseURL is the Port OS API.
const DefaultBaseURL = contract.DefaultServerURL

// UserAgent is the User-Agent every request carries (plus any WithUserAgent suffix).
const UserAgent = "portos-go/" + Version + " contract/" + ContractVersion

// Client is a Port OS API client. The generated services are embedded, so every operation is
// a method of its tag's service: client.Endpoints.Enumerate, client.Messages.Send, and so on.
// The wrappers on Client (Control, ListEndpoints, QueryEndpoints, ReadAttributes, the
// subscription helpers) cover the common tasks.
//
// A Client is safe for concurrent use.
type Client struct {
	api.Services

	baseURL        string
	http           *http.Client
	connectTimeout time.Duration
	creds          Credentials
	dpop           *DPoP
	userAgent      string
	header         http.Header
	retry          RetryPolicy
	timeout        time.Duration
	clock          Clock
	jitter         func() float64
	throttleCfg    Throttle
	throttle       *throttler
	observer       func(Exchange)

	authBuild func(*Client) Credentials // set by the auth options, run once the HTTP client, clock and DPoP are known
}

// Option configures a Client.
type Option func(*Client) error

// WithBaseURL sets the API base URL (default DefaultBaseURL).
func WithBaseURL(u string) Option {
	return func(c *Client) error {
		p, err := url.Parse(u)
		if err != nil || p.Scheme == "" || p.Host == "" {
			return fmt.Errorf("portos: invalid base URL %q", u)
		}
		c.baseURL = strings.TrimRight(u, "/")
		return nil
	}
}

// WithHTTPClient sets the HTTP client, and so any http.RoundTripper. Token, device and
// revocation requests made by the auth options go through it too. Without it the client uses
// its own with WithConnectTimeout and no overall timeout (WithTimeout bounds each attempt).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) error {
		if h == nil {
			return errors.New("portos: nil http.Client")
		}
		c.http = h
		return nil
	}
}

// WithConnectTimeout bounds connection setup (default 10 s). It applies to the client's own HTTP
// client only; set the dialer of an injected one yourself.
func WithConnectTimeout(d time.Duration) Option {
	return func(c *Client) error {
		c.connectTimeout = d
		return nil
	}
}

// WithToken authenticates every request with a static access token, sent as a bearer token (as
// a DPoP-bound token when WithDPoP is also given).
func WithToken(token string) Option {
	return func(c *Client) error {
		c.authBuild = func(c *Client) Credentials { return c.sourceCredentials(StaticToken(token)) }
		return nil
	}
}

// WithTokenSource authenticates with tokens from src: a TokenFunc callback, a
// RefreshTokenSource, a ClientCredentialsSource, or your own. A src that implements Credentials
// (the built-in sources do) authorizes requests itself.
func WithTokenSource(src TokenSource) Option {
	return func(c *Client) error {
		c.authBuild = func(c *Client) Credentials { return c.sourceCredentials(src) }
		return nil
	}
}

// WithCredentials authorizes requests with creds, for full control over the auth headers.
func WithCredentials(creds Credentials) Option {
	return func(c *Client) error {
		c.authBuild = func(*Client) Credentials { return creds }
		return nil
	}
}

// WithDPoP binds requests to d's key (RFC 9449). The auth options send a proof with every token
// request, so the server binds the tokens it issues; API requests use the DPoP scheme with a
// proof whenever the token is DPoP-bound (and for WithToken).
func WithDPoP(d *DPoP) Option {
	return func(c *Client) error {
		c.dpop = d
		return nil
	}
}

func (c *Client) sourceCredentials(src TokenSource) Credentials {
	if cr, ok := src.(Credentials); ok {
		return cr
	}
	if c.dpop != nil {
		return DPoPCredentials(src, c.dpop)
	}
	return BearerCredentials(src)
}

// WithUserAgent appends a product token, e.g. "my-app/1.2", to the User-Agent.
func WithUserAgent(suffix string) Option {
	return func(c *Client) error {
		if suffix != "" {
			c.userAgent = UserAgent + " " + suffix
		}
		return nil
	}
}

// WithHeader adds a header to every request. Per-request headers and the client's own
// (User-Agent, Authorization, Content-Type) win over it.
func WithHeader(key, value string) Option {
	return func(c *Client) error {
		c.header.Add(key, value)
		return nil
	}
}

// WithRetry replaces the retry policy (see DefaultRetryPolicy).
func WithRetry(p RetryPolicy) Option {
	return func(c *Client) error {
		c.retry = p
		return nil
	}
}

// WithThrottle limits concurrency and request rate on the client side (default: no limit).
func WithThrottle(t Throttle) Option {
	return func(c *Client) error {
		c.throttleCfg = t
		return nil
	}
}

// WithTimeout bounds each attempt (default 30s; 0 disables it). The caller's context still
// bounds the whole call, retries included.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) error {
		c.timeout = d
		return nil
	}
}

// WithClock replaces the clock used for retry waits, throttling and token expiry (for tests).
// A DPoP created by NewDPoP uses it too, unless you set the DPoP's own Clock.
func WithClock(clk Clock) Option {
	return func(c *Client) error {
		c.clock = clk
		return nil
	}
}

// WithObserver calls fn after every attempt, for logging and metrics. Credentials in the
// headers it sees (Authorization, DPoP, cookies) are redacted.
func WithObserver(fn func(Exchange)) Option {
	return func(c *Client) error {
		c.observer = fn
		return nil
	}
}

// NewClient returns a client. Without an auth option it uses the PORTOS_ACCESS_TOKEN (or
// PORTOS_TOKEN) environment variable when set, and sends unauthenticated requests otherwise.
func NewClient(opts ...Option) (*Client, error) {
	c := &Client{
		baseURL:        DefaultBaseURL,
		connectTimeout: 10 * time.Second,
		header:         http.Header{},
		userAgent:      UserAgent,
		retry:          DefaultRetryPolicy,
		timeout:        30 * time.Second,
		clock:          SystemClock,
		jitter:         rand.Float64,
	}
	for _, o := range opts {
		if err := o(c); err != nil {
			return nil, err
		}
	}
	if c.http == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = (&net.Dialer{Timeout: c.connectTimeout, KeepAlive: 30 * time.Second}).DialContext
		c.http = &http.Client{Transport: tr}
	}
	if c.dpop != nil && c.dpop.Clock == SystemClock {
		c.dpop.Clock = c.clock
	}
	c.throttle = newThrottler(c.throttleCfg, c.clock)
	if c.authBuild == nil {
		for _, env := range []string{"PORTOS_ACCESS_TOKEN", "PORTOS_TOKEN"} {
			if tok := os.Getenv(env); tok != "" {
				_ = WithToken(tok)(c)
				break
			}
		}
	}
	if c.authBuild != nil {
		c.creds = c.authBuild(c)
	}
	c.Services = api.NewServices(c)
	return c, nil
}

// Do sends one API request: it adds auth and the User-Agent, encodes the body, retries
// idempotent requests on transient failures (and any request the server answers 429 or 503
// with Retry-After), asks the credentials again once after a 401, decodes a 2xx JSON response
// into out and turns every other response into an *APIError. The generated services call it; it
// is exported for operations this SDK version does not know yet.
func (c *Client) Do(ctx context.Context, req *api.Request, out any) error {
	ro, _ := ctx.Value(requestOptionsCtx{}).(RequestOptions)
	policy := c.retry
	if ro.Retry != nil {
		policy = *ro.Retry
	}
	timeout := c.timeout
	if ro.Timeout != 0 {
		timeout = ro.Timeout
	}
	body, contentType, err := encodeBody(req)
	if err != nil {
		return fmt.Errorf("portos: %s: encode body: %w", req.OperationID, err)
	}
	target := c.baseURL + req.Path
	if len(req.Query) > 0 {
		target += "?" + req.Query.Encode()
	}
	header := http.Header{}
	for k, vs := range c.header {
		header[k] = append([]string(nil), vs...)
	}
	for k, vs := range req.Header {
		header[k] = append([]string(nil), vs...)
	}
	for k, vs := range ro.Header {
		header[k] = append([]string(nil), vs...)
	}
	if needsIdempotencyKey(req.Method) && req.Header.Get("Idempotency-Key") == "" {
		key := ro.IdempotencyKey
		if key == "" {
			key, _ = ctx.Value(idempotencyKeyCtx{}).(string)
		}
		if key == "" {
			key = newIdempotencyKey()
		}
		header.Set("Idempotency-Key", key)
	}
	idempotent := req.Idempotent || (ro.IdempotencyKey != "" && needsIdempotencyKey(req.Method))
	maxAttempts := policy.attempts()
	reauthorized := false
	for attempt := 0; ; attempt++ {
		started := c.clock.Now()
		hreq, resp, err := c.send(ctx, req, header, target, body, contentType, timeout)
		c.observe(req, hreq, resp, err, attempt, started)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if idempotent && attempt+1 < maxAttempts && hreq != nil {
				if werr := c.clock.Sleep(ctx, c.backoff(policy, attempt)); werr != nil {
					return werr
				}
				continue
			}
			return fmt.Errorf("portos: %s: %w", req.OperationID, err)
		}
		if obs, ok := c.creds.(responseObserver); ok {
			obs.observe(resp)
		}
		c.dpop.observe(resp)
		if resp.StatusCode == http.StatusUnauthorized && req.Auth && c.creds != nil && !reauthorized {
			if c.creds.Unauthorized(ctx, resp) {
				drain(resp)
				reauthorized = true
				attempt--
				continue
			}
		}
		if attempt+1 < maxAttempts {
			if delay, ok := c.retryDelay(policy, resp, idempotent, attempt); ok {
				drain(resp)
				if werr := c.clock.Sleep(ctx, delay); werr != nil {
					return werr
				}
				continue
			}
		}
		if h, ok := ctx.Value(responseHeaderCtx{}).(*http.Header); ok && h != nil {
			*h = resp.Header
		}
		if info, ok := ctx.Value(responseInfoCtx{}).(*ResponseInfo); ok && info != nil {
			*info = ResponseInfo{StatusCode: resp.StatusCode, Header: resp.Header, RequestID: requestID(resp.Header)}
		}
		return c.finish(req, resp, out)
	}
}

// send makes one attempt. A nil *http.Request with an error means the request was never sent
// (auth or throttle failure), so it is not retried.
func (c *Client) send(ctx context.Context, req *api.Request, header http.Header, target string, body []byte, contentType string, timeout time.Duration) (*http.Request, *http.Response, error) {
	release, err := c.throttle.acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	actx := ctx
	cancel := context.CancelFunc(func() {})
	if timeout > 0 {
		actx, cancel = context.WithTimeout(ctx, timeout)
	}
	done := func() { cancel(); release() }
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	hreq, err := http.NewRequestWithContext(actx, req.Method, target, rd)
	if err != nil {
		done()
		return nil, nil, err
	}
	for k, vs := range header {
		hreq.Header[k] = append([]string(nil), vs...)
	}
	hreq.Header.Set("User-Agent", c.userAgent)
	hreq.Header.Set("Accept", "application/json")
	if body != nil {
		hreq.Header.Set("Content-Type", contentType)
	}
	if req.Auth && c.creds != nil {
		if err := c.creds.Authorize(ctx, hreq); err != nil {
			done()
			return nil, nil, err
		}
	}
	resp, err := c.http.Do(hreq)
	if err != nil {
		done()
		return hreq, nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: done}
	return hreq, resp, nil
}

// finish decodes a final response.
func (c *Client) finish(req *api.Request, resp *http.Response, out any) error {
	defer resp.Body.Close()
	req.ResponseHeader = resp.Header
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return fmt.Errorf("portos: %s: read response: %w", req.OperationID, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newAPIError(req, resp, data)
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("portos: %s: decode %d response: %w", req.OperationID, resp.StatusCode, err)
	}
	return nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

// encodeBody encodes the request body as JSON or as a form.
func encodeBody(req *api.Request) ([]byte, string, error) {
	if req.Body == nil {
		return nil, "", nil
	}
	b, err := json.Marshal(req.Body)
	if err != nil {
		return nil, "", err
	}
	if req.ContentType != "application/x-www-form-urlencoded" {
		ct := req.ContentType
		if ct == "" {
			ct = "application/json"
		}
		return b, ct, nil
	}
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil, "", fmt.Errorf("form body must be an object: %w", err)
	}
	form := url.Values{}
	for k, v := range fields {
		switch x := v.(type) {
		case nil:
		case []any:
			for _, e := range x {
				form.Add(k, formValue(e))
			}
		default:
			form.Set(k, formValue(x))
		}
	}
	return []byte(form.Encode()), req.ContentType, nil
}

func formValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

type idempotencyKeyCtx struct{}

// WithIdempotencyKey returns a context whose POST, PUT, PATCH and DELETE requests carry key as
// their Idempotency-Key. Without it the client sends a new random key per call, reused across
// that call's retries, so a retried write is applied once.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyCtx{}, key)
}

func needsIdempotencyKey(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// newIdempotencyKey returns a random UUID (version 4).
func newIdempotencyKey() string {
	var b [16]byte
	_, _ = crand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type responseHeaderCtx struct{}

// WithResponseHeader returns a context that makes the calls made with it store the headers of
// their final response (ETag, Location, Preference-Applied, ...) in *h, for generated methods
// that return only the decoded body:
//
//	var h http.Header
//	sim, err := client.EndpointSimulators.Get(portos.WithResponseHeader(ctx, &h), params)
//	etag := h.Get("ETag")
func WithResponseHeader(ctx context.Context, h *http.Header) context.Context {
	return context.WithValue(ctx, responseHeaderCtx{}, h)
}
