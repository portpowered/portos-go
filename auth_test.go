package portos

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rt adapts a function to an http.RoundTripper.
type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func form(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	b, _ := io.ReadAll(r.Body)
	v, err := url.ParseQuery(string(b))
	if err != nil {
		t.Fatalf("form body %q: %v", b, err)
	}
	return v
}

// verifyProof checks a DPoP proof's signature against the JWK in its own header and returns its claims.
func verifyProof(t *testing.T, proof string) map[string]any {
	t.Helper()
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("proof has %d parts", len(parts))
	}
	var header struct {
		Typ string            `json:"typ"`
		Alg string            `json:"alg"`
		JWK map[string]string `json:"jwk"`
	}
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if err := json.Unmarshal(hb, &header); err != nil || header.Typ != "dpop+jwt" || header.Alg != "ES256" || header.JWK["kty"] != "EC" || header.JWK["crv"] != "P-256" || header.JWK["d"] != "" {
		t.Fatalf("proof header %s", hb)
	}
	x, _ := base64.RawURLEncoding.DecodeString(header.JWK["x"])
	y, _ := base64.RawURLEncoding.DecodeString(header.JWK["y"])
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("proof signature does not verify with its jwk")
	}
	var claims map[string]any
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(cb, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestPKCEAuthorizationRequestAndCodeExchange(t *testing.T) {
	var got url.Values
	httpc := &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://auth.test/auth/token" || r.Header.Get("Authorization") != "" {
			t.Errorf("token request %s, Authorization %q", r.URL, r.Header.Get("Authorization"))
		}
		got = form(t, r)
		return respond(200, `{"access_token":"a1","token_type":"Bearer","expires_in":"86400","refresh_token":"r1"}`)(r)
	})}
	clk := &fakeClock{now: time.Unix(1000, 0)}
	o := NewOAuth(OAuthConfig{ClientID: "app", AuthorizationURL: "https://auth.test/oauth/authorize", TokenURL: "https://auth.test/auth/token", HTTPClient: httpc, Clock: clk})
	ar, err := o.CreateAuthorizationRequest("http://127.0.0.1:5000/callback", "endpoint:read", "message:send")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(ar.URL)
	q := u.Query()
	sum := sha256.Sum256([]byte(ar.CodeVerifier))
	if u.Host != "auth.test" || u.Path != "/oauth/authorize" || q.Get("response_type") != "code" || q.Get("client_id") != "app" ||
		q.Get("redirect_uri") != ar.RedirectURI || q.Get("state") != ar.State || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || q.Get("scope") != "endpoint:read message:send" {
		t.Fatalf("authorization URL %s", ar.URL)
	}
	if len(ar.CodeVerifier) != 43 || len(ar.State) < 16 {
		t.Errorf("verifier %d chars, state %d chars", len(ar.CodeVerifier), len(ar.State))
	}

	if _, err := o.ExchangeCode(context.Background(), ar, "code1", "forged"); !errors.Is(err, ErrStateMismatch) || got != nil {
		t.Fatalf("state mismatch: err %v, request sent %v", err, got != nil)
	}
	tok, err := o.ExchangeCode(context.Background(), ar, "code1", ar.State)
	if err != nil {
		t.Fatal(err)
	}
	want := url.Values{"grant_type": {"authorization_code"}, "code": {"code1"}, "redirect_uri": {ar.RedirectURI}, "code_verifier": {ar.CodeVerifier}, "client_id": {"app"}}
	if got.Encode() != want.Encode() {
		t.Errorf("exchange body %v, want %v", got, want)
	}
	if tok.AccessToken != "a1" || tok.RefreshToken != "r1" || !tok.Expiry.Equal(time.Unix(1000+86400, 0)) {
		t.Errorf("token %+v", tok)
	}
}

func TestRefreshSingleFlightAndRotation(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	httpc := &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		f := form(t, r)
		if f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "r1" || f.Get("client_id") != "cli" || f.Get("client_secret") != "" {
			t.Errorf("refresh body %v", f)
		}
		<-release
		return respond(200, `{"access_token":"a2","token_type":"Bearer","expires_in":3600,"refresh_token":"r2"}`)(r)
	})}
	var mu sync.Mutex
	var persisted []Token
	var rotated string
	src := NewRefreshTokenSource(RefreshConfig{RefreshToken: "r1", ClientID: "cli", TokenURL: "https://auth.test/token", HTTPClient: httpc,
		Clock:    &fakeClock{now: time.Unix(0, 0)},
		OnTokens: func(tk Token) { mu.Lock(); persisted = append(persisted, tk); mu.Unlock() },
		OnRotate: func(r string) { rotated = r }})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tok, err := src.Token(context.Background()); err != nil || tok != "a2" {
				t.Errorf("Token = %q, %v", tok, err)
			}
		}()
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("token endpoint called %d times, want 1", calls.Load())
	}
	if len(persisted) != 1 || persisted[0].RefreshToken != "r2" || persisted[0].AccessToken != "a2" || rotated != "r2" {
		t.Fatalf("persisted %+v, rotated %q", persisted, rotated)
	}
}

func TestClientCredentialsBodyAndBasic(t *testing.T) {
	for _, style := range []AuthStyle{AuthStyleInBody, AuthStyleBasic} {
		var req *http.Request
		var body url.Values
		ft := rt(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "auth.test" {
				req, body = r, form(t, r)
				return respond(200, `{"access_token":"cc","token_type":"Bearer","expires_in":3600}`)(r)
			}
			if r.Header.Get("Authorization") != "Bearer cc" {
				t.Errorf("API Authorization %q", r.Header.Get("Authorization"))
			}
			return respond(200, `{"results":[]}`)(r)
		})
		// The token request goes through the client's injected transport.
		c, err := NewClient(WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}), WithClock(&fakeClock{}),
			WithClientCredentials(ClientCredentialsConfig{ClientID: "port1/systems/zero/oauth-clients/c 1", ClientSecret: "s+cret", AuthStyle: style,
				Scopes: []string{"endpoint:read", "message:send"}, TokenURL: "https://auth.test/auth/token"}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		if body.Get("grant_type") != "client_credentials" || body.Get("scope") != "endpoint:read message:send" {
			t.Errorf("body %v", body)
		}
		user, pass, basic := req.BasicAuth()
		switch style {
		case AuthStyleInBody:
			if basic || body.Get("client_id") != "port1/systems/zero/oauth-clients/c 1" || body.Get("client_secret") != "s+cret" {
				t.Errorf("post style: basic %v, body %v", basic, body)
			}
		case AuthStyleBasic:
			if !basic || user != url.QueryEscape("port1/systems/zero/oauth-clients/c 1") || pass != "s%2Bcret" || body.Has("client_id") || body.Has("client_secret") {
				t.Errorf("basic style: %q %q, body %v", user, pass, body)
			}
		}
	}
}

func TestDeviceCodePollingWithSlowDown(t *testing.T) {
	var proofs []map[string]any
	answers := []string{`{"error":"authorization_pending"}`, `{"error":"slow_down"}`, `{"access_token":"dev","token_type":"Bearer","expires_in":60,"refresh_token":"dr"}`}
	httpc := &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		proofs = append(proofs, verifyProof(t, r.Header.Get("DPoP")))
		f := form(t, r)
		switch r.URL.String() {
		case "https://auth.test/auth/device-authorization":
			if f.Get("client_id") != "tv" || f.Get("scope") != "endpoint:read" || f.Get("resource") != "https://api.test" {
				t.Errorf("device authorization body %v", f)
			}
			return respond(200, `{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://x.test/verify","expires_in":1800,"interval":5}`)(r)
		case "https://auth.test/auth/token":
			if f.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || f.Get("device_code") != "dc" || f.Get("client_id") != "tv" {
				t.Errorf("poll body %v", f)
			}
			a := answers[0]
			answers = answers[1:]
			if strings.Contains(a, "error") {
				return respond(400, a)(r)
			}
			return respond(200, a)(r)
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	})}
	// Discovery (a GET without a proof) finds the device authorization endpoint.
	discovery := httpc.Transport
	httpc.Transport = rt(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return respond(200, `{"issuer":"https://auth.test","device_authorization_endpoint":"https://auth.test/auth/device-authorization"}`)(r)
		}
		return discovery.RoundTrip(r)
	})
	clk := &fakeClock{now: time.Unix(0, 0)}
	o := NewOAuth(OAuthConfig{ClientID: "tv", TokenURL: "https://auth.test/auth/token", Resource: "https://api.test", HTTPClient: httpc, Clock: clk})
	da, err := o.StartDeviceAuthorization(context.Background(), "endpoint:read")
	if err != nil {
		t.Fatal(err)
	}
	if da.UserCode != "ABCD-1234" || da.Interval != 5*time.Second || !da.ExpiresAt.Equal(time.Unix(1800, 0)) {
		t.Fatalf("device authorization %+v", da)
	}
	tok, err := o.PollDeviceToken(context.Background(), da)
	if err != nil || tok.AccessToken != "dev" {
		t.Fatalf("token %+v, %v", tok, err)
	}
	if len(clk.sleeps) != 2 || clk.sleeps[0] != 5*time.Second || clk.sleeps[1] != 10*time.Second {
		t.Errorf("sleeps %v, want [5s 10s]", clk.sleeps)
	}
	if len(proofs) != 4 || proofs[0]["htu"] != "https://auth.test/auth/device-authorization" || proofs[1]["htu"] != "https://auth.test/auth/token" || o.DPoP() == nil {
		t.Errorf("proofs %v", proofs)
	}

	// expired_token is an *OAuthError; running out of time is ErrDeviceCodeExpired.
	answers = []string{`{"error":"expired_token"}`}
	var oe *OAuthError
	if _, err := o.PollDeviceToken(context.Background(), da); !errors.As(err, &oe) || oe.Code != "expired_token" {
		t.Errorf("expired_token: %v", err)
	}
	answers = []string{`{"error":"authorization_pending"}`}
	late := *da
	late.ExpiresAt = clk.now.Add(3 * time.Second)
	if _, err := o.PollDeviceToken(context.Background(), &late); !errors.Is(err, ErrDeviceCodeExpired) {
		t.Errorf("deadline: %v", err)
	}
}

func TestDPoPProofClaims(t *testing.T) {
	d, err := NewDPoP(nil)
	if err != nil {
		t.Fatal(err)
	}
	d.Clock = &fakeClock{now: time.Unix(1700000000, 0)}
	p1, _ := d.Proof("get", "https://API.test/endpoints?owner=~caller#frag", "tok")
	p2, _ := d.Proof("POST", "https://auth.test/auth/token", "")
	c1, c2 := verifyProof(t, p1), verifyProof(t, p2)
	ath := sha256.Sum256([]byte("tok"))
	if c1["htm"] != "GET" || c1["htu"] != "https://api.test/endpoints" || c1["iat"] != float64(1700000000) || c1["ath"] != base64.RawURLEncoding.EncodeToString(ath[:]) {
		t.Errorf("resource proof claims %v", c1)
	}
	if c2["htm"] != "POST" || c2["htu"] != "https://auth.test/auth/token" || c2["ath"] != nil || c2["nonce"] != nil {
		t.Errorf("token proof claims %v", c2)
	}
	if c1["jti"] == "" || c1["jti"] == c2["jti"] {
		t.Errorf("jti not unique: %v %v", c1["jti"], c2["jti"])
	}
	if len(d.Thumbprint()) != 43 {
		t.Errorf("thumbprint %q", d.Thumbprint())
	}
	if _, err := NewDPoP(&rsaLikeSigner{}); err == nil {
		t.Error("a non-P-256 key was accepted")
	}
}

type rsaLikeSigner struct{ ecdsa.PrivateKey }

func (rsaLikeSigner) Public() crypto.PublicKey { return "not an EC key" }

func TestDPoPBoundRefreshNonceRetries(t *testing.T) {
	d, _ := NewDPoP(nil)
	var tokenProofs, apiProofs []map[string]any
	var apiAuth []string
	tokenCalls, apiCalls := 0, 0
	ft := rt(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "auth.test" {
			tokenProofs = append(tokenProofs, verifyProof(t, r.Header.Get("DPoP")))
			tokenCalls++
			if tokenCalls == 1 {
				return respond(400, `{"error":"use_dpop_nonce","error_description":"nonce required"}`, "DPoP-Nonce", "n-auth")(r)
			}
			return respond(200, `{"access_token":"bound","token_type":"DPoP","expires_in":3600,"refresh_token":"r2"}`)(r)
		}
		apiProofs = append(apiProofs, verifyProof(t, r.Header.Get("DPoP")))
		apiAuth = append(apiAuth, r.Header.Get("Authorization"))
		apiCalls++
		if apiCalls == 1 {
			return respond(401, `{}`, "WWW-Authenticate", `DPoP error="use_dpop_nonce", error_description="Resource server requires nonce"`, "DPoP-Nonce", "n-api")(r)
		}
		return respond(200, `{"results":[]}`)(r)
	})
	c, err := NewClient(WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}), WithClock(&fakeClock{now: time.Unix(0, 0)}), WithDPoP(d),
		WithRefreshToken(RefreshConfig{RefreshToken: "r1", ClientID: "cli", TokenURL: "https://auth.test/auth/token"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(tokenProofs) != 2 || tokenProofs[0]["nonce"] != nil || tokenProofs[1]["nonce"] != "n-auth" {
		t.Errorf("token proofs %v", tokenProofs)
	}
	if tokenCalls != 2 || apiCalls != 2 || apiAuth[0] != "DPoP bound" || apiAuth[1] != "DPoP bound" || apiProofs[1]["nonce"] != "n-api" || apiProofs[1]["htu"] != "https://api.test/endpoints" {
		t.Errorf("api: auth %v proofs %v (token calls %d)", apiAuth, apiProofs, tokenCalls)
	}
}

func TestBearerTokenTypeIgnoresDPoPOnResourceRequests(t *testing.T) {
	// Port OS binds the refresh token to the key but issues Bearer access tokens: those go out
	// as plain bearer tokens with no proof.
	d, _ := NewDPoP(nil)
	var refreshProof string
	ft := rt(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "auth.test" {
			refreshProof = r.Header.Get("DPoP")
			return respond(200, `{"access_token":"plain","token_type":"Bearer","expires_in":3600}`)(r)
		}
		if r.Header.Get("Authorization") != "Bearer plain" || r.Header.Get("DPoP") != "" {
			t.Errorf("API headers %v", r.Header)
		}
		return respond(200, `{"results":[]}`)(r)
	})
	c, _ := NewClient(WithBaseURL("https://api.test"), WithHTTPClient(&http.Client{Transport: ft}), WithDPoP(d),
		WithRefreshToken(RefreshConfig{RefreshToken: "r1", ClientID: "cli", TokenURL: "https://auth.test/auth/token"}))
	if _, err := c.Endpoints.List(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if claims := verifyProof(t, refreshProof); claims["htu"] != "https://auth.test/auth/token" {
		t.Errorf("refresh proof %v", claims)
	}
}

func TestRevokeUsesDiscoveredEndpoint(t *testing.T) {
	var seen []string
	httpc := &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Method+" "+r.URL.String())
		if r.Method == http.MethodGet {
			return respond(200, `{"issuer":"https://auth.test","revocation_endpoint":"https://auth.test/auth/revoke"}`)(r)
		}
		if f := form(t, r); f.Get("token") != "r1" || f.Get("token_type_hint") != "refresh_token" || f.Get("client_id") != "app" {
			t.Errorf("revoke body %v", f)
		}
		return respond(200, ``)(r)
	})}
	o := NewOAuth(OAuthConfig{ClientID: "app", TokenURL: "https://auth.test/auth/token", HTTPClient: httpc})
	for i := 0; i < 2; i++ {
		if err := o.Revoke(context.Background(), "r1", "refresh_token"); err != nil {
			t.Fatal(err)
		}
	}
	want := "GET https://auth.test/.well-known/oauth-authorization-server,POST https://auth.test/auth/revoke,POST https://auth.test/auth/revoke"
	if strings.Join(seen, ",") != want {
		t.Errorf("requests %v", seen)
	}
}

func TestLoopbackRedirect(t *testing.T) {
	l, err := NewLoopbackRedirect(0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	resp, err := http.Get(l.RedirectURI() + "?code=c1&state=s1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	code, state, err := l.Wait(context.Background())
	if err != nil || code != "c1" || state != "s1" || !strings.HasPrefix(l.RedirectURI(), "http://127.0.0.1:") {
		t.Fatalf("code %q state %q err %v", code, state, err)
	}
}
