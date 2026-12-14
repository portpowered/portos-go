package portos

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/portpowered/portos-go/generated/contract"
)

// OAuthConfig configures an OAuth client for the interactive flows: authorization code with PKCE,
// device code, and revocation.
type OAuthConfig struct {
	// ClientID is your registered OAuth client. Required.
	ClientID string
	// ClientSecret is set only for confidential clients; public clients (apps, CLIs, devices) leave it empty.
	ClientSecret string
	// AuthStyle says how ClientSecret is sent (default AuthStyleInBody).
	AuthStyle AuthStyle
	// AuthorizationURL and TokenURL default to the contract's endpoints.
	AuthorizationURL string
	TokenURL         string
	// Issuer is the authorization server; its /.well-known/oauth-authorization-server metadata
	// supplies the device authorization and revocation endpoints. Defaults to TokenURL's origin.
	Issuer string
	// DeviceAuthorizationURL and RevocationURL override discovery.
	DeviceAuthorizationURL string
	RevocationURL          string
	// Resource is sent as the RFC 8707 resource parameter when set, e.g.
	// "https://api.portoperatingsystem.com" for a self-registered device client.
	Resource string
	// HTTPClient defaults to http.DefaultClient. Every OAuth request goes through it.
	HTTPClient *http.Client
	// Clock times token expiry and device polling; it defaults to SystemClock.
	Clock Clock
	// DPoP binds the issued refresh tokens to a key. The device flow always uses DPoP: when this is
	// nil, StartDeviceAuthorization generates an in-memory key (see OAuth.DPoP).
	DPoP *DPoP
}

// OAuth runs the OAuth flows for one client. It is safe for concurrent use.
type OAuth struct {
	cfg      OAuthConfig
	endpoint oauthEndpoint

	mu   sync.Mutex
	meta *ServerMetadata
}

// NewOAuth returns an OAuth client for cfg.
func NewOAuth(cfg OAuthConfig) *OAuth {
	if cfg.AuthorizationURL == "" {
		cfg.AuthorizationURL = contract.AuthorizationURL
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = contract.TokenURL
	}
	if cfg.Issuer == "" {
		cfg.Issuer = originOf(cfg.TokenURL)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock
	}
	o := &OAuth{cfg: cfg}
	o.endpoint = oauthEndpoint{clientID: cfg.ClientID, clientSecret: cfg.ClientSecret, style: cfg.AuthStyle, http: cfg.HTTPClient, clock: cfg.Clock, dpop: cfg.DPoP}
	return o
}

// ep returns a copy of the endpoint settings, read under the lock (ensureDPoP may set the key).
func (o *OAuth) ep() *oauthEndpoint {
	o.mu.Lock()
	defer o.mu.Unlock()
	e := o.endpoint
	return &e
}

// DPoP returns the key the issued tokens are bound to, or nil when none is used.
func (o *OAuth) DPoP() *DPoP {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.endpoint.dpop
}

// ServerMetadata is the RFC 8414 authorization server metadata.
type ServerMetadata struct {
	Issuer                        string   `json:"issuer"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	DeviceAuthorizationEndpoint   string   `json:"device_authorization_endpoint"`
	RevocationEndpoint            string   `json:"revocation_endpoint"`
	RegistrationEndpoint          string   `json:"registration_endpoint"`
	JWKSURI                       string   `json:"jwks_uri"`
	ScopesSupported               []string `json:"scopes_supported"`
	GrantTypesSupported           []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
	DPoPSigningAlgValuesSupported []string `json:"dpop_signing_alg_values_supported"`
}

// Discover fetches and caches the issuer's /.well-known/oauth-authorization-server metadata.
func (o *OAuth) Discover(ctx context.Context) (*ServerMetadata, error) {
	o.mu.Lock()
	if o.meta != nil {
		m := o.meta
		o.mu.Unlock()
		return m, nil
	}
	o.mu.Unlock()
	target := strings.TrimRight(o.cfg.Issuer, "/") + "/.well-known/oauth-authorization-server"
	ctx, cancel := context.WithTimeout(ctx, tokenRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := o.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("portos: discovery: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("portos: discovery: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("portos: discovery: %s returned %d", target, resp.StatusCode)
	}
	var m ServerMetadata
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("portos: discovery: %w", err)
	}
	o.mu.Lock()
	o.meta = &m
	o.mu.Unlock()
	return &m, nil
}

func (o *OAuth) endpointURL(ctx context.Context, configured string, pick func(*ServerMetadata) string, name string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	m, err := o.Discover(ctx)
	if err != nil {
		return "", err
	}
	if u := pick(m); u != "" {
		return u, nil
	}
	return "", fmt.Errorf("portos: the authorization server advertises no %s endpoint", name)
}

// AuthorizationRequest is one authorization code + PKCE sign-in in progress. Keep it until the
// redirect arrives; CodeVerifier is a secret.
type AuthorizationRequest struct {
	// URL is where to send the user's browser.
	URL string
	// State must come back unchanged on the redirect.
	State string
	// CodeVerifier proves the code exchange comes from whoever started the sign-in.
	CodeVerifier string
	// RedirectURI is where the server sends the user back.
	RedirectURI string
}

// CreateAuthorizationRequest starts an authorization code sign-in with PKCE (S256) and a random state.
func (o *OAuth) CreateAuthorizationRequest(redirectURI string, scopes ...string) (*AuthorizationRequest, error) {
	verifier, err := randomURLString(32)
	if err != nil {
		return nil, err
	}
	state, err := randomURLString(16)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.cfg.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {PKCEChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	if o.cfg.Resource != "" {
		q.Set("resource", o.cfg.Resource)
	}
	sep := "?"
	if strings.Contains(o.cfg.AuthorizationURL, "?") {
		sep = "&"
	}
	return &AuthorizationRequest{URL: o.cfg.AuthorizationURL + sep + q.Encode(), State: state, CodeVerifier: verifier, RedirectURI: redirectURI}, nil
}

// PKCEChallenge returns the S256 code challenge for verifier: base64url(SHA-256(verifier)).
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ErrStateMismatch is returned by ExchangeCode when the redirect's state is not the request's.
var ErrStateMismatch = errors.New("portos: OAuth state does not match the authorization request")

// ExchangeCode checks that state is ar.State and exchanges the authorization code for tokens.
func (o *OAuth) ExchangeCode(ctx context.Context, ar *AuthorizationRequest, code, state string) (*Token, error) {
	if ar == nil || subtle.ConstantTimeCompare([]byte(state), []byte(ar.State)) != 1 {
		return nil, ErrStateMismatch
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {ar.RedirectURI},
		"code_verifier": {ar.CodeVerifier},
	}
	return o.ep().requestToken(ctx, o.cfg.TokenURL, form)
}

// DeviceAuthorization is a device code sign-in in progress (RFC 8628). Show UserCode and
// VerificationURI (or VerificationURIComplete) to the user, then call PollDeviceToken.
type DeviceAuthorization struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	// ExpiresAt is when the device code expires, on the OAuth clock.
	ExpiresAt time.Time
	// Interval is how long to wait between polls.
	Interval time.Duration
}

// StartDeviceAuthorization requests a device code. The request carries a DPoP proof (Port OS
// requires one); without OAuthConfig.DPoP an in-memory key is generated and kept for the tokens.
func (o *OAuth) StartDeviceAuthorization(ctx context.Context, scopes ...string) (*DeviceAuthorization, error) {
	target, err := o.endpointURL(ctx, o.cfg.DeviceAuthorizationURL, func(m *ServerMetadata) string { return m.DeviceAuthorizationEndpoint }, "device authorization")
	if err != nil {
		return nil, err
	}
	d, err := o.ensureDPoP()
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	if o.cfg.Resource != "" {
		form.Set("resource", o.cfg.Resource)
	}
	r, err := o.ep().postForm(ctx, target, form, d)
	if err != nil {
		return nil, err
	}
	var w struct {
		DeviceCode              string  `json:"device_code"`
		UserCode                string  `json:"user_code"`
		VerificationURI         string  `json:"verification_uri"`
		VerificationURIComplete string  `json:"verification_uri_complete"`
		ExpiresIn               flexInt `json:"expires_in"`
		Interval                flexInt `json:"interval"`
	}
	if r.status != http.StatusOK || json.Unmarshal(r.body, &w) != nil || w.DeviceCode == "" {
		return nil, oauthErrorOf(r)
	}
	da := &DeviceAuthorization{
		DeviceCode: w.DeviceCode, UserCode: w.UserCode, VerificationURI: w.VerificationURI,
		VerificationURIComplete: w.VerificationURIComplete, Interval: time.Duration(w.Interval) * time.Second,
	}
	if da.Interval <= 0 {
		da.Interval = 5 * time.Second
	}
	if w.ExpiresIn > 0 {
		da.ExpiresAt = o.cfg.Clock.Now().Add(time.Duration(w.ExpiresIn) * time.Second)
	}
	return da, nil
}

// ErrDeviceCodeExpired is returned by PollDeviceToken when the device code expires first.
var ErrDeviceCodeExpired = errors.New("portos: the device code expired before the user approved it")

// PollDeviceToken polls the token endpoint until the user approves (or denies) the sign-in. It
// waits Interval between polls on the OAuth clock, adds 5 s on slow_down, and returns an
// *OAuthError for access_denied and expired_token.
func (o *OAuth) PollDeviceToken(ctx context.Context, da *DeviceAuthorization) (*Token, error) {
	d, err := o.ensureDPoP()
	if err != nil {
		return nil, err
	}
	interval := da.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {da.DeviceCode}}
	ep := o.ep()
	for {
		r, err := ep.postForm(ctx, o.cfg.TokenURL, form, d)
		if err != nil {
			return nil, err
		}
		if r.status == http.StatusOK {
			return ep.decodeToken(r)
		}
		oe := oauthErrorOf(r)
		switch oe.Code {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		default:
			return nil, oe
		}
		if !da.ExpiresAt.IsZero() && !o.cfg.Clock.Now().Add(interval).Before(da.ExpiresAt) {
			return nil, ErrDeviceCodeExpired
		}
		if err := o.cfg.Clock.Sleep(ctx, interval); err != nil {
			return nil, err
		}
	}
}

// ensureDPoP returns the DPoP key, generating an in-memory one the first time.
func (o *OAuth) ensureDPoP() (*DPoP, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.endpoint.dpop == nil {
		d, err := NewDPoP(nil)
		if err != nil {
			return nil, err
		}
		d.Clock = o.cfg.Clock
		o.endpoint.dpop = d
	}
	return o.endpoint.dpop, nil
}

// RefreshTokenSource returns a token source that starts from tok and refreshes it with this
// client's settings and DPoP key. onTokens (optional) receives every new token set; persist it.
func (o *OAuth) RefreshTokenSource(tok *Token, onTokens func(Token)) *RefreshTokenSource {
	return NewRefreshTokenSource(RefreshConfig{
		RefreshToken: tok.RefreshToken, ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret, AuthStyle: o.cfg.AuthStyle,
		TokenURL: o.cfg.TokenURL, Resource: o.cfg.Resource, AccessToken: tok.AccessToken, TokenType: tok.TokenType, Expiry: tok.Expiry,
		HTTPClient: o.cfg.HTTPClient, Clock: o.cfg.Clock, DPoP: o.DPoP(), OnTokens: onTokens,
	})
}

// Revoke revokes a token (RFC 7009), typically the refresh token on sign-out. tokenTypeHint is
// "refresh_token", "access_token" or empty.
func (o *OAuth) Revoke(ctx context.Context, token, tokenTypeHint string) error {
	target, err := o.endpointURL(ctx, o.cfg.RevocationURL, func(m *ServerMetadata) string { return m.RevocationEndpoint }, "revocation")
	if err != nil {
		return err
	}
	form := url.Values{"token": {token}}
	if tokenTypeHint != "" {
		form.Set("token_type_hint", tokenTypeHint)
	}
	r, err := o.ep().postForm(ctx, target, form, nil)
	if err != nil {
		return err
	}
	if r.status != http.StatusOK {
		return oauthErrorOf(r)
	}
	return nil
}

func randomURLString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
