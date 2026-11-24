// Package config holds the static configuration read once at start: listeners, timeouts (P1-2),
// size and capacity limits (P1-4, hop 1 caps), trusted proxy ranges and the phase-1 upstream.
//
// Hides: file format, defaults, secret lookup from the environment, validation.
// Invariant: a Config returned by Load is valid; secrets are never part of the JSON form
// (fields tagged `json:"-"`), so printing or saving a Config cannot leak them.
package config

import (
	"encoding/json"
	"fmt"
	"time"
)

// Config is the whole static configuration.
type Config struct {
	Listen         Listen     `json:"listen"`
	Timeouts       Timeouts   `json:"timeouts"`
	Limits         Limits     `json:"limits"`
	TrustedProxies []string   `json:"trusted_proxies"` // CIDRs whose CF-Connecting-IP is believed
	Upstream       Upstream   `json:"upstream"`
	Estimate       Estimate   `json:"estimate"`
	RequestLog     RequestLog `json:"request_log"`
}

// Estimate holds the token-estimate divisors (D-42, D-43): reserve high, settle low when unsure.
type Estimate struct {
	ReserveBytesPerToken float64 `json:"reserve_bytes_per_token"` // 3.8: reservations and limits
	SettleBytesPerToken  float64 `json:"settle_bytes_per_token"`  // 4: settlement without exact usage
}

// RequestLog configures the one-line-per-request log (D-40, D-43).
type RequestLog struct {
	Dir       string `json:"dir"`        // "" disables the file (tests, local runs)
	QueueSize int    `json:"queue_size"` // lines buffered before new ones are dropped (and counted)
	KeepDays  int    `json:"keep_days"`  // 14
}

// Listen holds the three listener addresses.
type Listen struct {
	Public string `json:"public"`
	Admin  string `json:"admin"` // loopback only
	Ops    string `json:"ops"`   // loopback only
}

// Timeouts are per phase of a request (phase-1.md P1-2).
type Timeouts struct {
	ClientHeader    Duration `json:"client_header"`
	ClientBody      Duration `json:"client_body"`
	UpstreamConnect Duration `json:"upstream_connect"`
	UpstreamHeader  Duration `json:"upstream_header"`
	FirstToken      Duration `json:"first_token"`
	IdleGap         Duration `json:"idle_gap"`
	ClientWrite     Duration `json:"client_write"`
	StreamTotal     Duration `json:"stream_total"`
	NonStreamTotal  Duration `json:"non_stream_total"`
	ClientIdle      Duration `json:"client_idle"` // keep-alive connection with no request
	Drain           Duration `json:"drain"`
	KeepAliveAfter  Duration `json:"keep_alive_after"` // non-stream: start sending spaces (D-44)
	KeepAliveEvery  Duration `json:"keep_alive_every"` // non-stream: interval between spaces
}

// Limits protect the gateway itself (hop 1).
type Limits struct {
	// MaxContextTokens is the longest context any configured model accepts. The per-model check
	// is the router's; this only sizes the front-door body limit.
	MaxContextTokens int64 `json:"max_context_tokens"`
	// MaxBodyBytes defaults to MaxContextTokens × BytesPerTokenBound when zero.
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// MaxResponseBytes bounds a buffered non-stream response; same derivation (D-44).
	MaxResponseBytes int64 `json:"max_response_bytes"`
	MaxHeaderBytes   int   `json:"max_header_bytes"`
	// MaxOpenRequests caps requests in progress per instance (provisional until experiment E2).
	MaxOpenRequests int64 `json:"max_open_requests"`
	// BodyBudgetBytes caps the bytes of request bodies held in memory at once, over all requests.
	BodyBudgetBytes int64 `json:"body_budget_bytes"`
}

// BytesPerTokenBound is the upper bound of JSON body bytes per token: about 4 bytes of text per
// token, doubled for JSON escaping of non-ASCII text and message structure.
const BytesPerTokenBound = 8

// Upstream is the single upstream of phase 1 (channels replace it in phase 3).
type Upstream struct {
	Name            string   `json:"name"`
	BaseURL         string   `json:"base_url"`
	Models          []string `json:"models"`      // listed by /v1/models; phase 1 forwards any model name
	APIKeyEnv       string   `json:"api_key_env"` // name of the environment variable holding the key
	APIKey          string   `json:"-"`           // filled from APIKeyEnv by Load, never serialized
	MaxIdleConns    int      `json:"max_idle_conns"`
	IdleConnTimeout Duration `json:"idle_conn_timeout"`
}

// Default returns the configuration used when the file does not set a field.
func Default() Config {
	return Config{
		Listen: Listen{Public: ":8080", Admin: "127.0.0.1:8081", Ops: "127.0.0.1:9090"},
		Timeouts: Timeouts{
			ClientHeader:    D(10 * time.Second),
			ClientBody:      D(30 * time.Second),
			UpstreamConnect: D(3 * time.Second),
			UpstreamHeader:  D(15 * time.Second),
			FirstToken:      D(120 * time.Second),
			IdleGap:         D(60 * time.Second),
			ClientWrite:     D(30 * time.Second),
			StreamTotal:     D(30 * time.Minute),
			NonStreamTotal:  D(10 * time.Minute),
			ClientIdle:      D(120 * time.Second),
			Drain:           D(30 * time.Second),
			KeepAliveAfter:  D(30 * time.Second),
			KeepAliveEvery:  D(20 * time.Second),
		},
		Limits: Limits{
			MaxContextTokens: 1_000_000,
			MaxHeaderBytes:   64 << 10,
			MaxOpenRequests:  10_000,
			BodyBudgetBytes:  256 << 20,
		},
		Upstream: Upstream{
			Name:            "mock",
			BaseURL:         "http://127.0.0.1:18001",
			MaxIdleConns:    1024,
			IdleConnTimeout: D(90 * time.Second),
		},
		Estimate:   Estimate{ReserveBytesPerToken: 3.8, SettleBytesPerToken: 4},
		RequestLog: RequestLog{QueueSize: 8192, KeepDays: 14},
	}
}

// Duration is a time.Duration written as a Go duration string in JSON ("10s", "30m").
type Duration time.Duration

// D converts a time.Duration.
func D(d time.Duration) Duration { return Duration(d) }

// Std returns the standard library value.
func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"10s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}
