// Package protocol speaks the OpenAI wire format just enough: the request fields the gateway
// reads, SSE framing, and the error format. It hides JSON layout and future protocols behind
// the same internal types. Stateless; imports nothing internal.
package protocol

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

// ErrClientGone reports that the client closed its connection: there is nobody to answer.
var ErrClientGone = errors.New("client gone")

// Stable error codes (phase-1.md P1-1). Clients and dashboards may depend on them; never rename.
const (
	CodeInvalidRequest      = "invalid_request"
	CodeNotFound            = "not_found"
	CodeMethodNotAllowed    = "method_not_allowed"
	CodeModelNotFound       = "model_not_found"
	CodeRequestTooLarge     = "request_too_large"
	CodeRequestTimeout      = "request_timeout"
	CodeInvalidAPIKey       = "invalid_api_key"
	CodeInsufficientBalance = "insufficient_balance"
	CodeRateLimited         = "rate_limited"
	CodeInternal            = "internal_error"
	CodeUpstream            = "upstream_error"
	CodeOverloaded          = "overloaded"
	CodeUpstreamTimeout     = "upstream_timeout"
	CodeClientTimeout       = "client_timeout" // recorded only: the client stopped reading mid-stream
)

// Error is a request-ending error in the OpenAI format. A stage returns *Error to end a request
// with a specific status; any other error becomes 500 internal_error.
type Error struct {
	Status     int
	Code       string
	Message    string
	Param      string
	RetryAfter int // seconds; sent as Retry-After when positive (503, 429)
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Type is the OpenAI error type for the status, which some client libraries switch on.
func (e *Error) Type() string {
	switch {
	case e.Status == http.StatusUnauthorized:
		return "authentication_error"
	case e.Status == http.StatusPaymentRequired:
		return "insufficient_quota"
	case e.Status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case e.Status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

type errorBody struct {
	Error errorFields `json:"error"`
}

type errorFields struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

// JSON returns the error body: {"error":{"message","type","param","code"}}; param is null when empty.
func (e *Error) JSON() []byte {
	f := errorFields{Message: e.Message, Type: e.Type(), Code: e.Code}
	if e.Param != "" {
		f.Param = &e.Param
	}
	b, _ := json.Marshal(errorBody{f}) // cannot fail: strings only
	return b
}

// WriteError writes e as a complete JSON response. Only valid before any byte of the body was sent.
func WriteError(w http.ResponseWriter, e *Error) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if e.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(append(e.JSON(), '\n'))
}

// Constructors for the errors the gateway itself produces.

func InvalidRequest(msg, param string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Message: msg, Param: param}
}

func NotFound(path string) *Error {
	return &Error{Status: http.StatusNotFound, Code: CodeNotFound, Message: "unknown path " + strconv.Quote(path)}
}

func MethodNotAllowed(method string) *Error {
	return &Error{Status: http.StatusMethodNotAllowed, Code: CodeMethodNotAllowed, Message: "method " + method + " not allowed"}
}

func RequestTooLarge(limit int64) *Error {
	return &Error{Status: http.StatusRequestEntityTooLarge, Code: CodeRequestTooLarge,
		Message: "request body exceeds " + strconv.FormatInt(limit, 10) + " bytes"}
}

func RequestTimeout() *Error {
	return &Error{Status: http.StatusRequestTimeout, Code: CodeRequestTimeout, Message: "request body not received in time"}
}

func Overloaded(msg string, retryAfter int) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: CodeOverloaded, Message: msg, RetryAfter: retryAfter}
}

func Internal() *Error {
	return &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "internal error"}
}
