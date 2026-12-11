package portos

import (
	"context"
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

// TokenSource supplies bearer access tokens.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Invalidator is implemented by token sources that can drop their cached token. The client calls
// Invalidate after a 401 and retries the request once with a fresh token.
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

// RefreshConfig configures a RefreshTokenSource.
type RefreshConfig struct {
	// RefreshToken is the OAuth refresh token. Required.
	RefreshToken string
	// ClientID is the OAuth client the refresh token was issued to. Required.
	ClientID string
	// ClientSecret is sent for confidential clients; leave empty for public clients.
	ClientSecret string
	// TokenURL defaults to the contract's token endpoint.
	TokenURL string
	// AccessToken and Expiry seed the cache with a token you already hold.
	AccessToken string
	Expiry      time.Time
	// HTTPClient defaults to http.DefaultClient.
	HTTPClient *http.Client
	// OnRotate is called with the new refresh token when the server rotates it; persist it.
	OnRotate func(refreshToken string)
	// Clock defaults to SystemClock.
	Clock Clock
}

// RefreshTokenSource exchanges a refresh token for access tokens (OAuth 2.0 refresh_token grant)
// and caches each access token until one minute before it expires. It is safe for concurrent
// use: concurrent callers share one refresh.
type RefreshTokenSource struct {
	cfg     RefreshConfig
	mu      sync.Mutex
	refresh string
	access  string
	expiry  time.Time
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
	return &RefreshTokenSource{cfg: cfg, refresh: cfg.RefreshToken, access: cfg.AccessToken, expiry: cfg.Expiry}
}

// WithRefreshToken authenticates with an OAuth refresh token (see RefreshConfig).
func WithRefreshToken(cfg RefreshConfig) Option {
	return func(c *Client) error {
		if cfg.RefreshToken == "" || cfg.ClientID == "" {
			return errors.New("portos: WithRefreshToken needs RefreshToken and ClientID")
		}
		c.tokens = nil
		c.refreshCfg = &cfg
		return nil
	}
}

// expirySkew is how long before expiry a cached token is refreshed.
const expirySkew = time.Minute

// Token returns a cached access token or refreshes it.
func (s *RefreshTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.access != "" && (s.expiry.IsZero() || s.cfg.Clock.Now().Add(expirySkew).Before(s.expiry)) {
		return s.access, nil
	}
	return s.refreshLocked(ctx)
}

// Invalidate drops the cached access token so the next Token call refreshes.
func (s *RefreshTokenSource) Invalidate() {
	s.mu.Lock()
	s.access = ""
	s.mu.Unlock()
}

// OAuthError is an error response from the token endpoint (RFC 6749 section 5.2).
type OAuthError struct {
	StatusCode  int
	Code        string // e.g. "invalid_grant"
	Description string
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("portos: token endpoint: %d %s: %s", e.StatusCode, e.Code, e.Description)
	}
	return fmt.Sprintf("portos: token endpoint: %d %s", e.StatusCode, e.Code)
}

func (s *RefreshTokenSource) refreshLocked(ctx context.Context) (string, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.refresh}, "client_id": {s.cfg.ClientID}}
	if s.cfg.ClientSecret != "" {
		form.Set("client_secret", s.cfg.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("portos: token endpoint: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("portos: token endpoint: %w", err)
	}
	var tr struct {
		AccessToken      string `json:"access_token"`
		ExpiresIn        int64  `json:"expires_in"`
		RefreshToken     string `json:"refresh_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(data, &tr)
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		code := tr.Error
		if code == "" {
			code = http.StatusText(resp.StatusCode)
		}
		return "", &OAuthError{StatusCode: resp.StatusCode, Code: code, Description: tr.ErrorDescription}
	}
	s.access = tr.AccessToken
	s.expiry = time.Time{}
	if tr.ExpiresIn > 0 {
		s.expiry = s.cfg.Clock.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	if tr.RefreshToken != "" && tr.RefreshToken != s.refresh {
		s.refresh = tr.RefreshToken
		if s.cfg.OnRotate != nil {
			s.cfg.OnRotate(tr.RefreshToken)
		}
	}
	return s.access, nil
}
