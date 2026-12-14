package portos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/portpowered/portos-go/generated/contract"
)

// TokenSource supplies access tokens.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Invalidator is implemented by token sources that can drop their cached token. After a 401 the
// client calls Invalidate and retries the request once with a fresh token.
type Invalidator interface {
	Invalidate()
}

// TokenFunc adapts a callback to a TokenSource, e.g. to read a token from your own store.
type TokenFunc func(ctx context.Context) (string, error)

// Token calls f.
func (f TokenFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

type staticToken string

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }

// StaticToken returns a TokenSource that always returns token.
func StaticToken(token string) TokenSource { return staticToken(token) }

// Token is what the token endpoint returned. It holds secrets: never log it.
type Token struct {
	// AccessToken authorizes API requests.
	AccessToken string
	// TokenType is "Bearer", or "DPoP" for a token bound to a DPoP key.
	TokenType string
	// RefreshToken renews the access token; empty when none was issued.
	RefreshToken string
	// Expiry is when the access token expires; zero when unknown.
	Expiry time.Time
	// Scope is the granted scope, space separated.
	Scope string
}

// Credentials authorizes API requests. The client calls Authorize before every attempt and
// Unauthorized after a 401; when Unauthorized returns true the request is sent once more.
// WithToken, WithTokenSource, WithRefreshToken and WithClientCredentials build one for you.
type Credentials interface {
	// Authorize sets the request's Authorization header (and DPoP proof, for bound tokens).
	Authorize(ctx context.Context, req *http.Request) error
	// Unauthorized is told about a 401 response and reports whether a retry can succeed.
	Unauthorized(ctx context.Context, resp *http.Response) bool
}

// responseObserver is implemented by credentials that read every response (DPoP-Nonce).
type responseObserver interface{ observe(resp *http.Response) }

// BearerCredentials sends src's tokens as "Authorization: Bearer <token>". After a 401 it
// invalidates src (when src is an Invalidator) and asks for one retry.
func BearerCredentials(src TokenSource) Credentials { return &sourceCredentials{src: src} }

// DPoPCredentials sends src's tokens as DPoP-bound tokens: "Authorization: DPoP <token>" plus a
// proof from d for each request. A 401 that asks for a DPoP nonce is retried with the nonce.
func DPoPCredentials(src TokenSource, d *DPoP) Credentials {
	return &sourceCredentials{src: src, dpop: d}
}

type sourceCredentials struct {
	src  TokenSource
	dpop *DPoP
}

func (s *sourceCredentials) Authorize(ctx context.Context, req *http.Request) error {
	tok, err := s.src.Token(ctx)
	if err != nil {
		return err
	}
	typ := "Bearer"
	if s.dpop != nil {
		typ = "DPoP"
	}
	return authorize(req, &Token{AccessToken: tok, TokenType: typ}, s.dpop)
}

func (s *sourceCredentials) Unauthorized(_ context.Context, resp *http.Response) bool {
	if s.dpop != nil && useDPoPNonce(resp) {
		s.dpop.observe(resp)
		return true
	}
	if inv, ok := s.src.(Invalidator); ok {
		inv.Invalidate()
		return true
	}
	return false
}

func (s *sourceCredentials) observe(resp *http.Response) { s.dpop.observe(resp) }

// authorize sets the headers for tok: a DPoP token gets the DPoP scheme and a proof with ath,
// anything else is a bearer token.
func authorize(req *http.Request, tok *Token, d *DPoP) error {
	if !strings.EqualFold(tok.TokenType, "DPoP") {
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		return nil
	}
	if d == nil {
		return errors.New("portos: the access token is DPoP-bound but no DPoP key is configured")
	}
	proof, err := d.Proof(req.Method, req.URL.String(), tok.AccessToken)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "DPoP "+tok.AccessToken)
	req.Header.Set("DPoP", proof)
	return nil
}

// AuthStyle says how a confidential client sends its secret to the token endpoint.
type AuthStyle int

const (
	// AuthStyleInBody sends client_id and client_secret in the form body (client_secret_post), the default.
	AuthStyleInBody AuthStyle = iota
	// AuthStyleBasic sends them with HTTP Basic (client_secret_basic).
	AuthStyleBasic
)

// OAuthError is an error response from the token, device or revocation endpoint (RFC 6749
// section 5.2), e.g. "invalid_grant" or "expired_token".
type OAuthError struct {
	StatusCode  int
	Code        string
	Description string
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("portos: token endpoint: %d %s: %s", e.StatusCode, e.Code, e.Description)
	}
	return fmt.Sprintf("portos: token endpoint: %d %s", e.StatusCode, e.Code)
}

// expirySkew is how long before expiry a cached token is renewed.
const expirySkew = time.Minute

// tokenRequestTimeout bounds one token endpoint request.
const tokenRequestTimeout = 30 * time.Second

// oauthEndpoint posts forms to the OAuth endpoints as one client.
type oauthEndpoint struct {
	clientID     string
	clientSecret string
	style        AuthStyle
	http         *http.Client
	clock        Clock
	dpop         *DPoP // nil: no proofs
}

type formResponse struct {
	status int
	header http.Header
	body   []byte
}

// postForm posts form to target with client authentication and, when dpop is set, a proof. A
// use_dpop_nonce answer is retried once with the nonce the server sent.
func (e *oauthEndpoint) postForm(ctx context.Context, target string, form url.Values, dpop *DPoP) (*formResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenRequestTimeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		basic := e.clientSecret != "" && e.style == AuthStyleBasic
		if !basic {
			f.Set("client_id", e.clientID)
			if e.clientSecret != "" {
				f.Set("client_secret", e.clientSecret)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(f.Encode()))
		if err != nil {
			return nil, err
		}
		if basic {
			// RFC 6749 section 2.3.1: form-encode both parts before Basic encoding.
			req.SetBasicAuth(url.QueryEscape(e.clientID), url.QueryEscape(e.clientSecret))
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", UserAgent)
		if dpop != nil {
			proof, err := dpop.Proof(http.MethodPost, target, "")
			if err != nil {
				return nil, err
			}
			req.Header.Set("DPoP", proof)
		}
		resp, err := e.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("portos: %s: %w", target, err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("portos: %s: %w", target, err)
		}
		dpop.observe(resp)
		out := &formResponse{status: resp.StatusCode, header: resp.Header, body: body}
		if dpop != nil && attempt == 0 && resp.Header.Get("DPoP-Nonce") != "" && oauthErrorOf(out).Code == "use_dpop_nonce" {
			continue
		}
		return out, nil
	}
}

// oauthErrorOf decodes an OAuth error body.
func oauthErrorOf(r *formResponse) *OAuthError {
	var w struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(r.body, &w)
	code := w.Error
	if code == "" {
		code = http.StatusText(r.status)
	}
	return &OAuthError{StatusCode: r.status, Code: code, Description: w.ErrorDescription}
}

// flexInt decodes a JSON number or a numeric string (the server sends expires_in either way).
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("portos: not a number: %s", b)
	}
	*f = flexInt(n)
	return nil
}

// requestToken posts a grant to the token endpoint and decodes the token response.
func (e *oauthEndpoint) requestToken(ctx context.Context, tokenURL string, form url.Values) (*Token, error) {
	r, err := e.postForm(ctx, tokenURL, form, e.dpop)
	if err != nil {
		return nil, err
	}
	return e.decodeToken(r)
}

func (e *oauthEndpoint) decodeToken(r *formResponse) (*Token, error) {
	var tr struct {
		AccessToken  string  `json:"access_token"`
		TokenType    string  `json:"token_type"`
		ExpiresIn    flexInt `json:"expires_in"`
		RefreshToken string  `json:"refresh_token"`
		Scope        string  `json:"scope"`
	}
	if r.status != http.StatusOK || json.Unmarshal(r.body, &tr) != nil || tr.AccessToken == "" {
		return nil, oauthErrorOf(r)
	}
	tok := &Token{AccessToken: tr.AccessToken, TokenType: tr.TokenType, RefreshToken: tr.RefreshToken, Scope: tr.Scope}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}
	if tr.ExpiresIn > 0 {
		tok.Expiry = e.clock.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	return tok, nil
}

// cachedSource caches a token until expirySkew before it expires and runs one fetch at a time:
// concurrent callers share the fetch in flight.
type cachedSource struct {
	clock Clock
	dpop  *DPoP
	fetch func(ctx context.Context) (*Token, error)

	mu       sync.Mutex
	tok      *Token
	inflight *tokenFlight
}

type tokenFlight struct {
	done chan struct{}
	tok  *Token
	err  error
}

func (s *cachedSource) valid(t *Token) bool {
	return t != nil && t.AccessToken != "" && (t.Expiry.IsZero() || s.clock.Now().Add(expirySkew).Before(t.Expiry))
}

func (s *cachedSource) token(ctx context.Context) (*Token, error) {
	s.mu.Lock()
	if s.valid(s.tok) {
		t := s.tok
		s.mu.Unlock()
		return t, nil
	}
	f := s.inflight
	if f == nil {
		f = &tokenFlight{done: make(chan struct{})}
		s.inflight = f
		// The fetch outlives a caller that gives up, so the callers still waiting get its result.
		go func(ctx context.Context) {
			tok, err := s.fetch(ctx)
			s.mu.Lock()
			if err == nil {
				s.tok = tok
			}
			s.inflight = nil
			s.mu.Unlock()
			f.tok, f.err = tok, err
			close(f.done)
		}(context.WithoutCancel(ctx))
	}
	s.mu.Unlock()
	select {
	case <-f.done:
		return f.tok, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *cachedSource) invalidate() {
	s.mu.Lock()
	s.tok = nil
	s.mu.Unlock()
}

func (s *cachedSource) authorize(ctx context.Context, req *http.Request) error {
	tok, err := s.token(ctx)
	if err != nil {
		return fmt.Errorf("get access token: %w", err)
	}
	return authorize(req, tok, s.dpop)
}

func (s *cachedSource) unauthorized(resp *http.Response) bool {
	if s.dpop != nil && useDPoPNonce(resp) {
		s.dpop.observe(resp)
		return true
	}
	s.invalidate()
	return true
}

// RefreshConfig configures a RefreshTokenSource.
type RefreshConfig struct {
	// RefreshToken is the OAuth refresh token. Required.
	RefreshToken string
	// ClientID is the OAuth client the refresh token was issued to. Required.
	ClientID string
	// ClientSecret is sent for confidential clients; leave empty for public clients.
	ClientSecret string
	// AuthStyle says how ClientSecret is sent (default AuthStyleInBody).
	AuthStyle AuthStyle
	// TokenURL defaults to the contract's token endpoint.
	TokenURL string
	// Resource is sent as the RFC 8707 resource parameter when set (self-registered device clients).
	Resource string
	// AccessToken, TokenType and Expiry seed the cache with a token you already hold.
	AccessToken string
	TokenType   string
	Expiry      time.Time
	// HTTPClient defaults to http.DefaultClient (the client's own with WithRefreshToken).
	HTTPClient *http.Client
	// OnTokens is called after every successful refresh with the full token set, including the
	// rotated refresh token. Persist it: refresh tokens rotate and the old one stops working.
	OnTokens func(Token)
	// OnRotate is called with the new refresh token when the server rotates it.
	OnRotate func(refreshToken string)
	// Clock defaults to SystemClock (the client's own with WithRefreshToken).
	Clock Clock
	// DPoP signs a proof for each refresh, which keeps a DPoP-bound refresh token usable, and for
	// API requests when the server returns DPoP-bound access tokens (the client's own with WithRefreshToken).
	DPoP *DPoP
}

// RefreshTokenSource exchanges a refresh token for access tokens (OAuth 2.0 refresh_token grant)
// and caches each access token until one minute before it expires. It is safe for concurrent
// use: concurrent callers share one refresh. It is a TokenSource and Credentials.
type RefreshTokenSource struct {
	cfg      RefreshConfig
	endpoint oauthEndpoint
	cache    cachedSource

	mu      sync.Mutex
	refresh string
}

// NewRefreshTokenSource returns a token source for cfg.
func NewRefreshTokenSource(cfg RefreshConfig) *RefreshTokenSource {
	if cfg.TokenURL == "" {
		cfg.TokenURL = contract.TokenURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock
	}
	s := &RefreshTokenSource{cfg: cfg, refresh: cfg.RefreshToken}
	s.endpoint = oauthEndpoint{clientID: cfg.ClientID, clientSecret: cfg.ClientSecret, style: cfg.AuthStyle, http: cfg.HTTPClient, clock: cfg.Clock, dpop: cfg.DPoP}
	s.cache = cachedSource{clock: cfg.Clock, dpop: cfg.DPoP, fetch: s.fetch}
	if cfg.AccessToken != "" {
		typ := cfg.TokenType
		if typ == "" {
			typ = "Bearer"
		}
		s.cache.tok = &Token{AccessToken: cfg.AccessToken, TokenType: typ, RefreshToken: cfg.RefreshToken, Expiry: cfg.Expiry}
	}
	return s
}

// WithRefreshToken authenticates with an OAuth refresh token (see RefreshConfig). The source
// uses the client's HTTP client, clock and DPoP unless cfg sets its own.
func WithRefreshToken(cfg RefreshConfig) Option {
	return func(c *Client) error {
		if cfg.RefreshToken == "" || cfg.ClientID == "" {
			return errors.New("portos: WithRefreshToken needs RefreshToken and ClientID")
		}
		c.authBuild = func(c *Client) Credentials {
			if cfg.HTTPClient == nil {
				cfg.HTTPClient = c.http
			}
			if cfg.Clock == nil {
				cfg.Clock = c.clock
			}
			if cfg.DPoP == nil {
				cfg.DPoP = c.dpop
			}
			return NewRefreshTokenSource(cfg)
		}
		return nil
	}
}

// Token returns a cached access token or refreshes it.
func (s *RefreshTokenSource) Token(ctx context.Context) (string, error) {
	t, err := s.cache.token(ctx)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// Current returns the cached token set, refreshing it first when it is missing or near expiry.
func (s *RefreshTokenSource) Current(ctx context.Context) (Token, error) {
	t, err := s.cache.token(ctx)
	if err != nil {
		return Token{}, err
	}
	return *t, nil
}

// Invalidate drops the cached access token so the next Token call refreshes.
func (s *RefreshTokenSource) Invalidate() { s.cache.invalidate() }

// Authorize implements Credentials: Bearer, or DPoP with a proof when the token is DPoP-bound.
func (s *RefreshTokenSource) Authorize(ctx context.Context, req *http.Request) error {
	return s.cache.authorize(ctx, req)
}

// Unauthorized implements Credentials: it stores a requested DPoP nonce, or drops the token.
func (s *RefreshTokenSource) Unauthorized(_ context.Context, resp *http.Response) bool {
	return s.cache.unauthorized(resp)
}

func (s *RefreshTokenSource) observe(resp *http.Response) { s.cfg.DPoP.observe(resp) }

func (s *RefreshTokenSource) fetch(ctx context.Context) (*Token, error) {
	s.mu.Lock()
	current := s.refresh
	s.mu.Unlock()
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {current}}
	if s.cfg.Resource != "" {
		form.Set("resource", s.cfg.Resource)
	}
	tok, err := s.endpoint.requestToken(ctx, s.cfg.TokenURL, form)
	if err != nil {
		return nil, err
	}
	rotated := tok.RefreshToken != "" && tok.RefreshToken != current
	if tok.RefreshToken == "" {
		tok.RefreshToken = current
	}
	s.mu.Lock()
	s.refresh = tok.RefreshToken
	s.mu.Unlock()
	if rotated && s.cfg.OnRotate != nil {
		s.cfg.OnRotate(tok.RefreshToken)
	}
	if s.cfg.OnTokens != nil {
		s.cfg.OnTokens(*tok)
	}
	return tok, nil
}

// ClientCredentialsConfig configures a ClientCredentialsSource (machine-to-machine access).
type ClientCredentialsConfig struct {
	// ClientID and ClientSecret identify the OAuth client. Required.
	ClientID     string
	ClientSecret string
	// AuthStyle says how the secret is sent (default AuthStyleInBody, as in the Port OS guide).
	AuthStyle AuthStyle
	// Scopes to request, e.g. "endpoint:read"; empty asks for the client's configured scopes.
	Scopes []string
	// TokenURL defaults to the contract's token endpoint.
	TokenURL string
	// HTTPClient, Clock and DPoP default as in RefreshConfig.
	HTTPClient *http.Client
	Clock      Clock
	DPoP       *DPoP
}

// ClientCredentialsSource gets access tokens with the client_credentials grant and requests a
// new one a minute before each expires. It is safe for concurrent use; it is a TokenSource and Credentials.
type ClientCredentialsSource struct {
	cfg      ClientCredentialsConfig
	endpoint oauthEndpoint
	cache    cachedSource
}

// NewClientCredentialsSource returns a token source for cfg.
func NewClientCredentialsSource(cfg ClientCredentialsConfig) *ClientCredentialsSource {
	if cfg.TokenURL == "" {
		cfg.TokenURL = contract.TokenURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock
	}
	s := &ClientCredentialsSource{cfg: cfg}
	s.endpoint = oauthEndpoint{clientID: cfg.ClientID, clientSecret: cfg.ClientSecret, style: cfg.AuthStyle, http: cfg.HTTPClient, clock: cfg.Clock, dpop: cfg.DPoP}
	s.cache = cachedSource{clock: cfg.Clock, dpop: cfg.DPoP, fetch: func(ctx context.Context) (*Token, error) {
		form := url.Values{"grant_type": {"client_credentials"}}
		if len(cfg.Scopes) > 0 {
			form.Set("scope", strings.Join(cfg.Scopes, " "))
		}
		return s.endpoint.requestToken(ctx, cfg.TokenURL, form)
	}}
	return s
}

// WithClientCredentials authenticates as an OAuth client (see ClientCredentialsConfig), using the
// client's HTTP client, clock and DPoP unless cfg sets its own.
func WithClientCredentials(cfg ClientCredentialsConfig) Option {
	return func(c *Client) error {
		if cfg.ClientID == "" || cfg.ClientSecret == "" {
			return errors.New("portos: WithClientCredentials needs ClientID and ClientSecret")
		}
		c.authBuild = func(c *Client) Credentials {
			if cfg.HTTPClient == nil {
				cfg.HTTPClient = c.http
			}
			if cfg.Clock == nil {
				cfg.Clock = c.clock
			}
			if cfg.DPoP == nil {
				cfg.DPoP = c.dpop
			}
			return NewClientCredentialsSource(cfg)
		}
		return nil
	}
}

// Token returns a cached access token or requests a new one.
func (s *ClientCredentialsSource) Token(ctx context.Context) (string, error) {
	t, err := s.cache.token(ctx)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// Invalidate drops the cached access token.
func (s *ClientCredentialsSource) Invalidate() { s.cache.invalidate() }

// Authorize implements Credentials.
func (s *ClientCredentialsSource) Authorize(ctx context.Context, req *http.Request) error {
	return s.cache.authorize(ctx, req)
}

// Unauthorized implements Credentials.
func (s *ClientCredentialsSource) Unauthorized(_ context.Context, resp *http.Response) bool {
	return s.cache.unauthorized(resp)
}

func (s *ClientCredentialsSource) observe(resp *http.Response) { s.cfg.DPoP.observe(resp) }
