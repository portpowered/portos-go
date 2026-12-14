# Changelog

## v0.2.0 (2026-12-13)

Authentication, configuration and testability per the shared Port OS SDK spec.

### Added

- **Auth flows:** `WithClientCredentials` / `ClientCredentialsSource` (form body or HTTP Basic via `AuthStyle`);
  `OAuth` with `CreateAuthorizationRequest` + `ExchangeCode` (authorization code with PKCE S256 and a state check),
  `LoopbackRedirect` for desktop and CLI sign-in, `StartDeviceAuthorization` + `PollDeviceToken` (RFC 8628, with
  `slow_down` and expiry on the injected clock), `Revoke` (RFC 7009), `Discover` (RFC 8414 metadata), and
  `RefreshTokenSource` to continue from the tokens a flow returned.
- **DPoP (RFC 9449):** `NewDPoP` (ES256 over any P-256 `crypto.Signer`, or a generated in-memory key), `WithDPoP`,
  `DPoPCredentials`. Token requests carry proofs; DPoP-bound access tokens are sent as `Authorization: DPoP` with a
  proof carrying `ath`; `DPoP-Nonce` is stored per server and `use_dpop_nonce` is retried once.
- **Credentials interface:** `Credentials` (`Authorize`, `Unauthorized`), `WithCredentials`, `BearerCredentials`,
  and `Token` (access token, type, refresh token, expiry, scope).
- **Refresh:** `RefreshConfig.OnTokens` receives every new token set (persist the rotated refresh token); concurrent
  callers share one in-flight refresh; `AuthStyle`, `Resource`, `TokenType`, `DPoP` fields; `RefreshTokenSource.Current`.
- **Configuration:** `RetryPolicy.MaxAttempts`, `Multiplier`, `Jitter`, `RetryableStatuses`; `NoRetry`;
  `DefaultRetryableStatuses`; `WithThrottle(Throttle{MaxConcurrent, RequestsPerSecond, Burst})` (off by default);
  `WithConnectTimeout`; `WithHeader`; `WithObserver(func(Exchange))` with credential headers redacted
  (`RedactHeaders`); `WithRequestOptions(ctx, RequestOptions{Timeout, Retry, Header, IdempotencyKey})`;
  `WithResponseInfo(ctx, &info)` for the final status, headers and request ID.
- `PORTOS_TOKEN` is read when `PORTOS_ACCESS_TOKEN` is unset.
- README sections Authentication, Configuration and Testing your integration. Every snippet is compiled in the test
  suite, and a test fails when the README drifts from it.

### Changed (breaking at 0.x)

- `DefaultRetryPolicy` now makes 3 attempts in all (it made 4: `MaxRetries: 3`). Set `MaxAttempts` to keep 4.
  `RetryPolicy.MaxRetries` is deprecated and applies only when `MaxAttempts` is 0.
- A `RetryPolicy` you build yourself has no jitter unless you set `Jitter: true`, and the backoff grows by
  `Multiplier` (2 when unset).
- A write with `RequestOptions.IdempotencyKey` is retried like an idempotent request.
- A failure to get credentials (for example `invalid_grant` from the token endpoint) is no longer retried as a
  network error; it is returned at once.
- The default HTTP client now has a 10 s connect timeout (`WithConnectTimeout`).
- Token-endpoint `expires_in` is accepted as a number or a numeric string.

## v0.1.0 (2026-12-11)

First release: generated models, services and capability builders for the Port OS contract, static, callback and
refresh-token auth, retries with `Retry-After`, idempotency keys, typed `APIError`, pagination iterators.
