package proxy

import (
	"net/http"
	"strconv"
)

// setUpstreamHeaders writes the complete header set sent upstream. It is a whitelist: nothing from
// the client's request is copied, so the client's key, IP, cookies and any unknown header can never
// leak to a third party (D-43, wire-contract.md §3).
func setUpstreamHeaders(h http.Header, requestID, apiKey string, stream bool, length int) {
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(length))
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
	h.Set("Accept-Encoding", "identity")
	h.Set("User-Agent", "tracer")
	h.Set("X-Request-Id", requestID)
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
}

// forwardHeaders copies the client headers a channel's profile names (rc.Forward), as received. A value longer
// than 256 bytes or with anything but visible ASCII and spaces is not sent: a stable session id needs neither.
func forwardHeaders(h, client http.Header, names []string) {
	for _, name := range names {
		v := client.Get(name)
		if v == "" || len(v) > 256 {
			continue
		}
		ok := true
		for i := 0; i < len(v); i++ {
			if v[i] < 0x20 || v[i] > 0x7e {
				ok = false
				break
			}
		}
		if ok {
			h.Set(name, v)
		}
	}
}

// setStreamHeaders writes the response headers of a stream (wire-contract.md §2).
func setStreamHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
}
