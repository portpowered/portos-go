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
const Version = "0.1.0"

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

	baseURL   string
	http      *http.Client
	tokens    TokenSource
	userAgent string
	retry     RetryPolicy
	timeout   time.Duration
	clock     Clock
	jitter    func() float64

	refreshCfg *RefreshConfig // set by WithRefreshToken, built once the HTTP client and clock are known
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

// WithHTTPClient sets the HTTP client (default: a client with no overall timeout; use
// WithTimeout for a per-attempt timeout).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) error {
		if h == nil {
			return errors.New("portos: nil http.Client")
		}
		c.http = h
		return nil
	}
}

// WithToken authenticates every request with a static bearer access token.
func WithToken(token string) Option {
	return func(c *Client) error {
		c.tokens, c.refreshCfg = StaticToken(token), nil
		return nil
	}
}

// WithTokenSource authenticates with tokens from src (a callback, a refresh-token source, ...).
func WithTokenSource(src TokenSource) Option {
	return func(c *Client) error {
		c.tokens, c.refreshCfg = src, nil
		return nil
	}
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

// WithRetry replaces the retry policy (see DefaultRetryPolicy).
func WithRetry(p RetryPolicy) Option {
	return func(c *Client) error {
		c.retry = p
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

// WithClock replaces the clock used for retry waits and token expiry (for tests).
func WithClock(clk Clock) Option {
	return func(c *Client) error {
		c.clock = clk
		return nil
	}
}

// NewClient returns a client. Without an auth option it uses the PORTOS_ACCESS_TOKEN
// environment variable when set, and sends unauthenticated requests otherwise.
func NewClient(opts ...Option) (*Client, error) {
	c := &Client{
		baseURL:   DefaultBaseURL,
		http:      &http.Client{},
		userAgent: UserAgent,
		retry:     DefaultRetryPolicy,
		timeout:   30 * time.Second,
		clock:     SystemClock,
		jitter:    rand.Float64,
	}
	for _, o := range opts {
		if err := o(c); err != nil {
			return nil, err
		}
	}
	if cfg := c.refreshCfg; cfg != nil {
		if cfg.HTTPClient == nil {
			cfg.HTTPClient = c.http
		}
		if cfg.Clock == nil {
			cfg.Clock = c.clock
		}
		c.tokens = NewRefreshTokenSource(*cfg)
	}
	if c.tokens == nil {
		if tok := os.Getenv("PORTOS_ACCESS_TOKEN"); tok != "" {
			c.tokens = StaticToken(tok)
		}
	}
	c.Services = api.NewServices(c)
	return c, nil
}

// Do sends one API request: it adds auth and the User-Agent, encodes the body, retries
// idempotent requests on transient failures (and any request the server answers 429 or 503
// with Retry-After), refreshes the token once on 401, decodes a 2xx JSON response into out
// and turns every other response into an *APIError. The generated services call it; it is
// exported for operations this SDK version does not know yet.
func (c *Client) Do(ctx context.Context, req *api.Request, out any) error {
	body, contentType, err := encodeBody(req)
	if err != nil {
		return fmt.Errorf("portos: %s: encode body: %w", req.OperationID, err)
	}
	target := c.baseURL + req.Path
	if len(req.Query) > 0 {
		target += "?" + req.Query.Encode()
	}
	header := req.Header
	if needsIdempotencyKey(req.Method) && header.Get("Idempotency-Key") == "" {
		key, ok := ctx.Value(idempotencyKeyCtx{}).(string)
		if !ok || key == "" {
			key = newIdempotencyKey()
		}
		header = header.Clone()
		if header == nil {
			header = http.Header{}
		}
		header.Set("Idempotency-Key", key)
	}
	refreshed := false
	for attempt := 0; ; attempt++ {
		resp, err := c.send(ctx, req, header, target, body, contentType)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if req.Idempotent && attempt < c.retry.MaxRetries {
				if werr := c.clock.Sleep(ctx, c.backoff(attempt)); werr != nil {
					return werr
				}
				continue
			}
			return fmt.Errorf("portos: %s: %w", req.OperationID, err)
		}
		if resp.StatusCode == http.StatusUnauthorized && req.Auth && !refreshed {
			if inv, ok := c.tokens.(Invalidator); ok {
				drain(resp)
				inv.Invalidate()
				refreshed = true
				attempt--
				continue
			}
		}
		if attempt < c.retry.MaxRetries {
			if delay, ok := c.retryDelay(resp, req.Idempotent, attempt); ok {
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
		return c.finish(req, resp, out)
	}
}

func (c *Client) send(ctx context.Context, req *api.Request, header http.Header, target string, body []byte, contentType string) (*http.Response, error) {
	actx := ctx
	cancel := context.CancelFunc(func() {})
	if c.timeout > 0 {
		actx, cancel = context.WithTimeout(ctx, c.timeout)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	hreq, err := http.NewRequestWithContext(actx, req.Method, target, rd)
	if err != nil {
		cancel()
		return nil, err
	}
	for k, vs := range header {
		hreq.Header[k] = append([]string(nil), vs...)
	}
	hreq.Header.Set("User-Agent", c.userAgent)
	hreq.Header.Set("Accept", "application/json")
	if body != nil {
		hreq.Header.Set("Content-Type", contentType)
	}
	if req.Auth && c.tokens != nil {
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("get access token: %w", err)
		}
		hreq.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(hreq)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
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
