# portos-go

[![Go Reference](https://pkg.go.dev/badge/github.com/portpowered/portos-go.svg)](https://pkg.go.dev/github.com/portpowered/portos-go)

Go SDK for the Port OS API. Go 1.24, standard library only.

## Install

```sh
go get github.com/portpowered/portos-go
```

## Authentication

Every request asks a `portos.Credentials` for its `Authorization` header and tells it about a 401, after which the
request is sent once more with fresh credentials. The options below build one for you. Without any, `NewClient`
uses `PORTOS_ACCESS_TOKEN` (or `PORTOS_TOKEN`) when set. Tokens, secrets, refresh tokens, DPoP keys and proofs are
never logged.

**Static token**, e.g. from `port auth token` (`PORTOS_ACCESS_TOKEN="$(port auth token)" ./my-script`):

```go
client, err := portos.NewClient(portos.WithToken(os.Getenv("PORTOS_ACCESS_TOKEN")))
```

**Token callback**, for apps that keep tokens in their own store:

```go
client, err := portos.NewClient(portos.WithTokenSource(portos.TokenFunc(func(ctx context.Context) (string, error) {
	return loadTokenFromVault(ctx) // your own token store; called before every request
})))
```

**Refresh token.** The access token is renewed 60 s before it expires (on the client's clock) and after a 401.
Concurrent requests share one refresh. Refresh tokens rotate on every use, so persist the new one from `OnTokens`:

```go
client, err := portos.NewClient(portos.WithRefreshToken(portos.RefreshConfig{
	ClientID:     clientID,
	RefreshToken: savedRefreshToken,
	OnTokens: func(t portos.Token) {
		saveRefreshToken(t.RefreshToken) // refresh tokens rotate: persist every new one
	},
}))
```

**Client credentials**, for servers and automation (see [Client IDs](https://portoperatingsystem.com/docs/client-ids)).
A new token is requested shortly before each one expires:

```go
client, err := portos.NewClient(portos.WithClientCredentials(portos.ClientCredentialsConfig{
	ClientID:     os.Getenv("PORTOS_CLIENT_ID"),
	ClientSecret: os.Getenv("PORTOS_CLIENT_SECRET"),
	Scopes:       []string{"endpoint:read", "message:send"},
	// AuthStyle: portos.AuthStyleBasic, // default: client_id and client_secret in the form body
}))
```

**Authorization code with PKCE** (S256), for desktop and CLI apps. `NewLoopbackRedirect` receives the redirect on
`127.0.0.1`; register `http://127.0.0.1/callback` as a redirect URI of your client. Web apps call
`CreateAuthorizationRequest` with their own redirect URI and keep the returned request (state and code verifier) in
the session until the redirect arrives.

```go
oauth := portos.NewOAuth(portos.OAuthConfig{ClientID: clientID}) // a public client sends no secret
redirect, err := portos.NewLoopbackRedirect(0)                   // http://127.0.0.1:<free port>/callback
if err != nil {
	return err
}
defer redirect.Close()
req, err := oauth.CreateAuthorizationRequest(redirect.RedirectURI(), "endpoint:read", "message:send")
if err != nil {
	return err
}
fmt.Println("Open this URL to sign in:", req.URL)
code, state, err := redirect.Wait(ctx)
if err != nil {
	return err
}
tok, err := oauth.ExchangeCode(ctx, req, code, state) // checks state, sends the PKCE verifier
if err != nil {
	return err
}
client, err := portos.NewClient(portos.WithTokenSource(oauth.RefreshTokenSource(tok, saveTokens)))
```

**Device code** (RFC 8628), for TVs and headless devices. Polling waits on the client's clock and handles
`authorization_pending`, `slow_down`, `expired_token` and `access_denied`. The device authorization and revocation
endpoints come from the server's `/.well-known/oauth-authorization-server` metadata (`oauth.Discover`).

```go
oauth := portos.NewOAuth(portos.OAuthConfig{
	ClientID: deviceClientID,
	Resource: portos.DefaultBaseURL, // needed by self-registered device clients
})
da, err := oauth.StartDeviceAuthorization(ctx, "endpoint:read", "message:send")
if err != nil {
	return err
}
fmt.Printf("On your phone, open %s and enter %s\n", da.VerificationURI, da.UserCode)
tok, err := oauth.PollDeviceToken(ctx, da) // waits da.Interval between polls; backs off on slow_down
if err != nil {
	return err
}
client, err := portos.NewClient(portos.WithTokenSource(oauth.RefreshTokenSource(tok, saveTokens)))
```

**Revocation** (RFC 7009):

```go
err := oauth.Revoke(ctx, tok.RefreshToken, "refresh_token") // sign out
```

**DPoP** (RFC 9449). Proofs are ES256 JWTs (`typ: dpop+jwt`, the public `jwk`, `htm`, `htu`, `iat`, `jti`, and
`ath` on API requests). Token requests carry a proof, so the server binds the tokens to the key. An access token the
server returns as `token_type: DPoP` is sent as `Authorization: DPoP <token>` with a proof; a `Bearer` one is sent
as a bearer token. Port OS currently binds refresh tokens and issues bearer access tokens. `DPoP-Nonce` is stored
per server and a `use_dpop_nonce` answer is retried once. The key is any `crypto.Signer` with a P-256 key, so it
can stay in a hardware module or KMS; `NewDPoP(nil)` generates an in-memory one. The device flow always uses DPoP
and generates a key when you give none (`oauth.DPoP()`). Persist the key to refresh after a restart.

```go
key, err := portos.GenerateDPoPKey() // or any crypto.Signer with a P-256 key (HSM, KMS, ...)
if err != nil {
	return err
}
dpop, err := portos.NewDPoP(key)
if err != nil {
	return err
}
oauth := portos.NewOAuth(portos.OAuthConfig{ClientID: clientID, DPoP: dpop})
da, err := oauth.StartDeviceAuthorization(ctx, "endpoint:read") // every token request carries a proof
if err != nil {
	return err
}
tok, err := oauth.PollDeviceToken(ctx, da) // the refresh token is now bound to key
if err != nil {
	return err
}
client, err := portos.NewClient(
	portos.WithDPoP(dpop), // DPoP-bound access tokens go out as "DPoP <token>" with a proof
	portos.WithTokenSource(oauth.RefreshTokenSource(tok, saveTokens)),
)
```

## First calls

```go
ctx := context.Background()
for ep, err := range client.ListEndpoints(ctx, nil) { // every page
	if err != nil { return err }
	fmt.Println(ep.ID, ep.Name.Value)
}
for ep, err := range client.QueryEndpoints(ctx, portos.Match("type", "LIGHT")) { ... }
mr, err := client.Control(ctx, portos.EndpointTarget(id), power.TurnOff()) // POST /message-requests
mr, err = client.WaitForResult(ctx, mr.ID) // long-polls until SUCCEEDED, PARTIALLY_SUCCEEDED or FAILED
st, err := client.ReadAttribute(ctx, id, power.Namespace, power.AttributePower)
on, err := power.DecodePower(st.Value)
```

Every contract operation is a method on a service of `Client`, such as `client.Endpoints.List`,
`client.EndpointSimulators.Upsert` or `client.Messages.UpsertRequest`. Errors are `*portos.APIError` with
`Code`, `Family`, `StatusCode` and `RequestID`. Use `portos.IsCode`, `portos.IsFamily` or `portos.IsStatus` to check them.

## Configuration

**HTTP client.** Inject any `*http.Client`, and so any `http.RoundTripper` (proxies, tracing, mTLS, fakes). The auth
options send their token, device and revocation requests through it too.

```go
httpClient := &http.Client{
	Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 16},
}
client, err := portos.NewClient(
	portos.WithHTTPClient(httpClient), // any http.RoundTripper; token requests use it too
	portos.WithToken(os.Getenv("PORTOS_ACCESS_TOKEN")),
)
```

**Retries, throttling, timeouts and hooks.** Defaults: 3 attempts, 0.5 s first backoff doubling to at most 8 s with
jitter, retry on 429, 502, 503 and 504, honour `Retry-After` up to 60 s; 30 s per attempt, 10 s to connect; no
throttle. Idempotent requests (GET, PUT, DELETE, and writes with an idempotency key) retry on network errors and
those statuses. Other writes retry only on 429 or 503 with `Retry-After`, which says the request was not processed.
The throttle caps requests in flight and runs a requests-per-second token bucket; every attempt counts.

```go
client, err := portos.NewClient(
	portos.WithBaseURL("https://api.portoperatingsystem.com"),
	portos.WithTimeout(30*time.Second),        // each attempt
	portos.WithConnectTimeout(10*time.Second), // the client's own transport
	portos.WithRetry(portos.RetryPolicy{
		MaxAttempts:       5,
		BaseDelay:         500 * time.Millisecond,
		MaxDelay:          8 * time.Second,
		Multiplier:        2,
		Jitter:            true,
		RetryableStatuses: portos.DefaultRetryableStatuses, // 429, 502, 503, 504
		MaxRetryAfter:     time.Minute,
	}),
	portos.WithThrottle(portos.Throttle{MaxConcurrent: 4, RequestsPerSecond: 10, Burst: 20}),
	portos.WithUserAgent("my-app/1.2"),
	portos.WithHeader("X-Team", "home"),
	portos.WithObserver(func(e portos.Exchange) { // Authorization and DPoP arrive redacted
		log.Printf("%s %s -> %d in %s (request %s)", e.Method, e.URL, e.StatusCode, e.Duration, e.RequestID)
	}),
)
```

**Per-request options** override the client for the calls made with a context, and `WithResponseInfo` exposes the
final status, headers and request ID:

```go
ctx = portos.WithRequestOptions(ctx, portos.RequestOptions{
	Timeout:        90 * time.Second,
	Retry:          &portos.NoRetry,
	Header:         http.Header{"Prefer": {"wait=60"}},
	IdempotencyKey: "order-42", // writes with a key are safe to retry
})
var info portos.ResponseInfo
page, err := client.Endpoints.List(portos.WithResponseInfo(ctx, &info), nil)
if err != nil {
	return err // an *portos.APIError carries RequestID too
}
log.Printf("%d endpoints (request %s)", len(page.Results), info.RequestID)
```

More behaviour:

- **Idempotency keys:** writes (POST/PUT/PATCH/DELETE) send an `Idempotency-Key`, the same one on every retry of a call. Set your own with `RequestOptions.IdempotencyKey` or `portos.WithIdempotencyKey(ctx, key)`; an operation's `IdempotencyKey` param wins over both.
- **Concurrency:** deletes and replaces take `If-Match` (the resource's `etag` field). `DeleteSimulator` and `DeleteSubscription` read it for you when you pass `""`. `portos.WithResponseHeader(ctx, &h)` stores the headers of any response, such as `ETag`.
- **Clock:** `WithClock` replaces the time source for retry waits, throttling, token expiry and DPoP `iat`.
- **User-Agent:** `portos-go/<version> contract/<contract version>`, plus your `WithUserAgent` suffix.

## Testing your integration

Point the client at an `httptest.Server` (or inject an `http.Client` whose `Transport` is your own
`http.RoundTripper`), assert the request, return a canned response, and pass a fake `portos.Clock` so retries do not
wait. This test runs in this repository's suite:

```go
func TestControlTurnsOnTheLight(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/message-requests" ||
			r.Header.Get("Authorization") != "Bearer test-token" ||
			!strings.Contains(string(body), `"name":"turn-on"`) {
			t.Errorf("unexpected request: %s %s %s", r.Method, r.URL.Path, body)
		}
		if calls.Add(1) == 1 { // throttle the first attempt
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m1","status":"QUEUED"}`)
	}))
	defer srv.Close()

	clock := &fakeClock{now: time.Unix(0, 0)}
	client, err := portos.NewClient(
		portos.WithBaseURL(srv.URL),
		portos.WithToken("test-token"),
		portos.WithClock(clock), // retries wait on the fake clock: the test never sleeps
	)
	if err != nil {
		t.Fatal(err)
	}
	mr, err := client.Control(context.Background(), portos.EndpointTarget("light-1"), power.TurnOn())
	if err != nil || mr.ID != "m1" {
		t.Fatalf("Control = %+v, %v", mr, err)
	}
	if calls.Load() != 2 || len(clock.sleeps) != 1 || clock.sleeps[0] != 2*time.Second {
		t.Fatalf("calls = %d, sleeps = %v", calls.Load(), clock.sleeps)
	}
}

// fakeClock is a portos.Clock whose Sleep records the wait and moves time on at once.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return ctx.Err()
}

```

To fake the token endpoint as well, serve it from the same test server and set `TokenURL` in `RefreshConfig`,
`ClientCredentialsConfig` or `OAuthConfig` to its URL.

## Models

| Contract | Go |
|---|---|
| optional field | pointer (`portos.Ptr(v)` builds one) |
| nullable field | `portos.Opt[T]` (`Some(v)`, `Null[T]()`, unset) |
| enum | open string type with constants; unknown values round-trip |
| union | raw JSON plus `As<Variant>()` accessors and `Discriminator()` when the contract names one; unknown variants are kept |
| `additionalProperties` | `AdditionalProperties` map, merged into the JSON |

## Naming

A method is its operationId in Pascal case, with the noun of the operation's tag removed:
`listEndpoints` → `Endpoints.List`, `endpointQuery` → `Endpoints.Query`,
`upsertSimulator` → `EndpointSimulators.Upsert`, `getMessageRequest` → `Messages.GetRequest`.
If removing the noun would leave nothing, or two methods would collide, the full name is kept.
Paginated operations also have `<Method>All`, which returns an `iter.Seq2` over every page.
Params structs are `<OperationId>Params`. A capability interface is the package
`generated/capabilities/<name>`, with one builder per message and a `Decode<Attribute>` per attribute.

## Regenerate

`generated/` is written only by [portos-sdkgen](https://github.com/portpowered/portos-sdkgen), from the
`@portpowered/reference-data` release that [`contract.json`](contract.json) names, with the portos-sdkgen version it
pins. CI regenerates and fails on any difference, so never edit `generated/` by hand. A daily workflow proposes
newer contract releases; see [RELEASING.md](RELEASING.md).

```sh
make generate      # or: go generate ./...  (needs Go and bash; PORTOS_SDKGEN=../portos-sdkgen uses a local checkout)
make test          # go vet + go test (fake transport and clock, no network)
PORTOS_ACCESS_TOKEN=... make live   # reads, plus one simulator it creates and deletes
```

## Examples

- `examples/list-endpoints` lists your endpoints.
- `examples/control-simulator` creates a simulated light, turns it on and off, then deletes it.

See [CHANGELOG.md](CHANGELOG.md) for what changed in each release.
