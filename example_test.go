package portos_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	portos "github.com/portpowered/portos-go"
)

// The README's snippets live here, between "README:<name>" and "README:end" markers, so they
// compile with every test run; TestReadmeSnippets checks the README carries them unchanged.

func use(*portos.Client, error) error { return nil }

func saveRefreshToken(string)                            {}
func saveTokens(portos.Token)                            {}
func loadTokenFromVault(context.Context) (string, error) { return "", nil }

func authStatic() error {
	// README:static
	client, err := portos.NewClient(portos.WithToken(os.Getenv("PORTOS_ACCESS_TOKEN")))
	// README:end
	return use(client, err)
}

func authCallback() error {
	// README:callback
	client, err := portos.NewClient(portos.WithTokenSource(portos.TokenFunc(func(ctx context.Context) (string, error) {
		return loadTokenFromVault(ctx) // your own token store; called before every request
	})))
	// README:end
	return use(client, err)
}

func authRefresh(clientID, savedRefreshToken string) error {
	// README:refresh
	client, err := portos.NewClient(portos.WithRefreshToken(portos.RefreshConfig{
		ClientID:     clientID,
		RefreshToken: savedRefreshToken,
		OnTokens: func(t portos.Token) {
			saveRefreshToken(t.RefreshToken) // refresh tokens rotate: persist every new one
		},
	}))
	// README:end
	return use(client, err)
}

func authClientCredentials() error {
	// README:client-credentials
	client, err := portos.NewClient(portos.WithClientCredentials(portos.ClientCredentialsConfig{
		ClientID:     os.Getenv("PORTOS_CLIENT_ID"),
		ClientSecret: os.Getenv("PORTOS_CLIENT_SECRET"),
		Scopes:       []string{"endpoint:read", "message:send"},
		// AuthStyle: portos.AuthStyleBasic, // default: client_id and client_secret in the form body
	}))
	// README:end
	return use(client, err)
}

func authPKCE(ctx context.Context, clientID string) error {
	// README:pkce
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
	// README:end
	return use(client, err)
}

func authDevice(ctx context.Context, deviceClientID string) error {
	// README:device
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
	// README:end
	return use(client, err)
}

func authRevoke(ctx context.Context, oauth *portos.OAuth, tok *portos.Token) error {
	// README:revoke
	err := oauth.Revoke(ctx, tok.RefreshToken, "refresh_token") // sign out
	// README:end
	return err
}

func authDPoP(ctx context.Context, clientID string) error {
	// README:dpop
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
	// README:end
	return use(client, err)
}

func configHTTPClient() error {
	// README:http-client
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 16},
	}
	client, err := portos.NewClient(
		portos.WithHTTPClient(httpClient), // any http.RoundTripper; token requests use it too
		portos.WithToken(os.Getenv("PORTOS_ACCESS_TOKEN")),
	)
	// README:end
	return use(client, err)
}

func configRetry() error {
	// README:config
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
	// README:end
	return use(client, err)
}

func configPerRequest(ctx context.Context, client *portos.Client) error {
	// README:per-request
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
	// README:end
	return nil
}

var _ = []any{authStatic, authCallback, authRefresh, authClientCredentials, authPKCE, authDevice, authRevoke, authDPoP, configHTTPClient, configRetry, configPerRequest}
