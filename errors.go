package portos

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/models"
)

// APIError is a non-2xx response. Code and Family come from the contract's Error schema
// (see the models.ErrorCode and models.ErrorFamily constants); they are empty when the body
// was not a Port OS error.
type APIError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// OperationID is the operation that failed, e.g. "sendMessage".
	OperationID string
	// Code names the specific failure, e.g. models.ErrorCodeNotFound.
	Code models.ErrorCode
	// Family is the broad class, e.g. models.ErrorFamilyNotFound.
	Family models.ErrorFamily
	// Message says what failed and what to do next.
	Message string
	// Details holds the optional typed details, raw.
	Details json.RawMessage
	// RetryAfter is the server's Retry-After, when sent.
	RetryAfter time.Duration
	// RequestID is the X-Request-Id response header, when sent.
	RequestID string
	// Body is the raw response body (at most 64 KiB).
	Body []byte
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if e.Code != "" {
		return fmt.Sprintf("portos: %s: %d %s (%s/%s)", e.OperationID, e.StatusCode, msg, e.Family, e.Code)
	}
	return fmt.Sprintf("portos: %s: %d %s", e.OperationID, e.StatusCode, msg)
}

// IsCode reports whether err is an *APIError with the given code.
func IsCode(err error, code models.ErrorCode) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// IsFamily reports whether err is an *APIError of the given family.
func IsFamily(err error, family models.ErrorFamily) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Family == family
}

// IsStatus reports whether err is an *APIError with the given HTTP status.
func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == status
}

func newAPIError(req *api.Request, resp *http.Response, body []byte) *APIError {
	e := &APIError{StatusCode: resp.StatusCode, OperationID: req.OperationID, RequestID: resp.Header.Get("X-Request-Id")}
	if len(body) > 64<<10 {
		e.Body = body[:64<<10]
	} else {
		e.Body = body
	}
	if ra, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
		e.RetryAfter = ra
	}
	var wire struct {
		Code    models.ErrorCode   `json:"code"`
		Family  models.ErrorFamily `json:"family"`
		Message string             `json:"message"`
		Details json.RawMessage    `json:"details"`
	}
	if json.Unmarshal(body, &wire) == nil {
		e.Code, e.Family, e.Message, e.Details = wire.Code, wire.Family, wire.Message, wire.Details
	}
	return e
}
