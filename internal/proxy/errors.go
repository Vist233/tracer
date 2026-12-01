package proxy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

// Causes recorded on the upstream context when the gateway itself ends a request.
var (
	errHeaderTimeout = errors.New("upstream sent no response headers in time")
	errFirstContent  = errors.New("upstream sent no content in time")
	errIdle          = errors.New("upstream stream went silent")
	errTotal         = errors.New("request exceeded its total time")
	errClientWrite   = errors.New("client stopped reading")
)

// connectError maps a failure of the upstream call itself (before any response) to the error to
// send; ok is false when the client left (nothing to send).
func connectError(clientCtx, upCtx context.Context, err error, header, total time.Duration) (*protocol.Error, bool) {
	if clientCtx.Err() != nil {
		return nil, false
	}
	switch context.Cause(upCtx) {
	case errHeaderTimeout:
		return timeout("upstream sent no response within " + header.String()), true
	case errTotal:
		return timeout("request exceeded " + total.String()), true
	}
	// Dial errors, resets, refused connections: never echo the address or the error text.
	return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream unreachable"}, true
}

// streamError maps a failure while reading the stream.
func streamError(upCtx context.Context, idle, first, total time.Duration) *protocol.Error {
	switch context.Cause(upCtx) {
	case errFirstContent:
		return timeout("upstream sent no content within " + first.String())
	case errIdle:
		return timeout("upstream stream silent for " + idle.String())
	case errTotal:
		return timeout("request exceeded " + total.String())
	}
	return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream closed the stream early"}
}

// clientWriteError names a failed write to the client: only an expired write deadline means "stopped
// reading"; a reset or closed connection means the client left (BUG-16).
func clientWriteError(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return &protocol.Error{Status: http.StatusRequestTimeout, Code: protocol.CodeClientTimeout, Message: "client stopped reading"}
	}
	return protocol.ErrClientGone
}

func timeout(msg string) *protocol.Error {
	return &protocol.Error{Status: http.StatusGatewayTimeout, Code: protocol.CodeUpstreamTimeout, Message: msg}
}

// statusError maps a non-200 upstream answer. Client errors are passed through with the upstream's
// message, sanitized, in our format; errors the client cannot fix become 502 (D-43).
func statusError(status int, body []byte, up *Upstream) *protocol.Error {
	msg := extractErrorMessage(body)
	if msg == "" {
		msg = http.StatusText(status)
	}
	msg = sanitize(msg, up)
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return &protocol.Error{Status: status, Code: protocol.CodeInvalidRequest, Message: msg}
	case http.StatusNotFound:
		return &protocol.Error{Status: status, Code: protocol.CodeModelNotFound, Message: msg}
	case http.StatusRequestEntityTooLarge:
		return &protocol.Error{Status: status, Code: protocol.CodeRequestTooLarge, Message: msg}
	case http.StatusTooManyRequests:
		return &protocol.Error{Status: status, Code: protocol.CodeRateLimited, Message: msg, RetryAfter: 1}
	}
	// 401/403 mean our upstream credentials are wrong; 5xx is the upstream's fault.
	return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream error (" + http.StatusText(status) + ")"}
}

// notStreamError maps a 200 reply that is not an event stream.
func notStreamError(body []byte, up *Upstream) *protocol.Error {
	msg := "upstream did not answer with a stream"
	if m := extractErrorMessage(body); m != "" {
		msg = sanitize(m, up)
	}
	return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: msg}
}

// extractErrorMessage pulls error.message from an upstream JSON body, unwrapping nested JSON error
// strings when an aggregator (e.g. Command Code) embeds its upstream provider's error body inside
// message (BUG-42).
func extractErrorMessage(body []byte) string {
	msg := ""
	for range 3 {
		c, err := protocol.ClassifyChunk(body)
		if err != nil || c.Err == nil || c.Err.Message == "" {
			break
		}
		msg = c.Err.Message
		trimmed := strings.TrimSpace(msg)
		if !strings.HasPrefix(trimmed, "{") {
			break
		}
		body = []byte(trimmed)
	}
	return msg
}

// SaidLimit bounds a failure body kept for the owner: enough for any provider's error object.
const SaidLimit = 2048

// Scrub returns a failure body for the failure log: the upstream's address and key removed, at most
// SaidLimit bytes.
func (up *Upstream) Scrub(body []byte) string {
	if len(body) > SaidLimit {
		body = body[:SaidLimit]
	}
	msg := string(body)
	for _, secret := range []string{up.APIKey, up.BaseURL, up.host, up.hostname} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[upstream]")
		}
	}
	return msg
}

// sanitize removes the upstream's address and key from a message and bounds its length.
func sanitize(msg string, up *Upstream) string {
	for _, secret := range []string{up.APIKey, up.BaseURL, up.host, up.hostname} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[upstream]")
		}
	}
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}
	return msg
}
