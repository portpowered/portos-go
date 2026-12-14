package portos

import (
	"context"
	"net/http"
	"time"

	"github.com/portpowered/portos-go/generated/api"
)

// Exchange describes one attempt of an API request, for WithObserver. Credential headers are
// redacted.
type Exchange struct {
	// OperationID is the contract operation, e.g. "listEndpoints".
	OperationID string
	Method      string
	URL         string
	// Attempt counts from 0; retries and the re-send after a 401 increase it.
	Attempt int
	// RequestHeader is what was sent, with Authorization, DPoP, Cookie and Proxy-Authorization redacted.
	RequestHeader http.Header
	// StatusCode is 0 when no response arrived (see Err).
	StatusCode int
	// ResponseHeader is what came back, with Set-Cookie redacted.
	ResponseHeader http.Header
	// RequestID is the response's X-Request-Id.
	RequestID string
	// Duration is the time to the response headers, on the client's clock.
	Duration time.Duration
	// Err is the transport error, if any.
	Err error
}

// Redacted is the value that replaces credential headers in an Exchange.
const Redacted = "REDACTED"

var sensitiveHeaders = []string{"Authorization", "Dpop", "Cookie", "Set-Cookie", "Proxy-Authorization"}

// RedactHeaders returns a copy of h with credential headers (Authorization, DPoP, Cookie,
// Set-Cookie, Proxy-Authorization) replaced by Redacted.
func RedactHeaders(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		return http.Header{}
	}
	for _, k := range sensitiveHeaders {
		if _, ok := out[http.CanonicalHeaderKey(k)]; ok {
			out[http.CanonicalHeaderKey(k)] = []string{Redacted}
		}
	}
	return out
}

func (c *Client) observe(req *api.Request, hreq *http.Request, resp *http.Response, err error, attempt int, started time.Time) {
	if c.observer == nil || hreq == nil {
		return
	}
	e := Exchange{OperationID: req.OperationID, Method: hreq.Method, URL: hreq.URL.String(), Attempt: attempt,
		RequestHeader: RedactHeaders(hreq.Header), Duration: c.clock.Now().Sub(started), Err: err}
	if resp != nil {
		e.StatusCode, e.ResponseHeader, e.RequestID = resp.StatusCode, RedactHeaders(resp.Header), requestID(resp.Header)
	}
	c.observer(e)
}

func requestID(h http.Header) string { return h.Get("X-Request-Id") }

// RequestOptions override the client's settings for the calls made with one context (see
// WithRequestOptions). Zero fields keep the client's settings.
type RequestOptions struct {
	// Timeout bounds each attempt.
	Timeout time.Duration
	// Retry replaces the retry policy, e.g. &portos.NoRetry.
	Retry *RetryPolicy
	// Header is added to the request, over the client's default headers.
	Header http.Header
	// IdempotencyKey is sent as Idempotency-Key on writes, and makes them safe to retry.
	IdempotencyKey string
}

type requestOptionsCtx struct{}

// WithRequestOptions returns a context whose calls use opts:
//
//	ctx := portos.WithRequestOptions(ctx, portos.RequestOptions{Timeout: 90 * time.Second, Retry: &portos.NoRetry})
func WithRequestOptions(ctx context.Context, opts RequestOptions) context.Context {
	return context.WithValue(ctx, requestOptionsCtx{}, opts)
}

// ResponseInfo is the status, headers and request ID of a call's final response.
type ResponseInfo struct {
	StatusCode int
	Header     http.Header
	// RequestID is the X-Request-Id header; quote it when reporting a problem.
	RequestID string
}

type responseInfoCtx struct{}

// WithResponseInfo returns a context that makes calls store their final response's status,
// headers and request ID in *info, for generated methods that return only the decoded body.
func WithResponseInfo(ctx context.Context, info *ResponseInfo) context.Context {
	return context.WithValue(ctx, responseInfoCtx{}, info)
}
