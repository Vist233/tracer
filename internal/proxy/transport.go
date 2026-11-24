// Package proxy is hops 9–10: it sends the request to the upstream and relays the answer back,
// event by event, while recording what happened (D-43, D-44).
//
// Hides: connection pooling, header hygiene, per-phase timers, the relay loop, usage interception
// and estimation, non-stream buffering and keep-alive, upstream error mapping.
//
// Invariants:
//   - every way a request can end (client gone, drain, total time, first-content or idle timer,
//     failed write) cancels one context, and the upstream request carries it, so the upstream stops;
//   - events are forwarded as received; the body is copied at most once (protocol.Apply);
//   - no extra goroutine per stream (timers live in the runtime's timer heap);
//   - after the first byte to the client, errors travel as an SSE error event (P1-5).
package proxy

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Upstream is one OpenAI-compatible server with its own connection pool (P1-8).
type Upstream struct {
	Name     string
	BaseURL  string // no trailing slash
	APIKey   string // never logged
	host     string // host:port
	hostname string // host without port: messages may name it bare
	client   *http.Client
}

// UpstreamOptions configure the pool.
type UpstreamOptions struct {
	MaxIdleConns    int
	IdleConnTimeout time.Duration
	ConnectTimeout  time.Duration
}

// NewUpstream builds the upstream and its transport.
func NewUpstream(name, baseURL, apiKey string, o UpstreamOptions) (*Upstream, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("proxy: bad upstream base URL")
	}
	t := &http.Transport{
		Proxy:               nil, // never through an environment proxy
		DialContext:         (&net.Dialer{Timeout: o.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        o.MaxIdleConns,
		MaxIdleConnsPerHost: o.MaxIdleConns, // the default of 2 would open a new connection per request
		IdleConnTimeout:     o.IdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression:  true, // events must arrive one by one, not inside a gzip stream
		ForceAttemptHTTP2:   false,
		// No ResponseHeaderTimeout here: it applies to streams only (a non-stream response's headers
		// come when generation ends), so the stage enforces it with its own timer.
	}
	return &Upstream{
		Name:     name,
		BaseURL:  strings.TrimRight(baseURL, "/"),
		APIKey:   apiKey,
		host:     u.Host,
		hostname: u.Hostname(),
		client: &http.Client{
			Transport:     t,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// CloseIdle closes pooled connections (shutdown, tests).
func (u *Upstream) CloseIdle() { u.client.CloseIdleConnections() }
