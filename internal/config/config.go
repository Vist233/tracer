// Package config holds the static configuration read once at start: listeners, timeouts (P1-2),
// size and capacity limits (P1-4, hop 1 caps), trusted proxy ranges, channels and routing (D-46 to D-51).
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

// Config is the whole static configuration. A field is in the file only if it is a fact about the
// outside the gateway cannot observe, or a preference only the owner has;
// everything tagged `json:"-"` is a constant with its reason in Default.
type Config struct {
	Listen           Listen              `json:"listen"`
	TrustedProxies   []string            `json:"trusted_proxies"` // CIDRs whose CF-Connecting-IP is believed
	Limits           Limits              `json:"limits"`
	UpstreamTimeouts UpstreamTimeouts    `json:"timeouts"`
	RequestLog       RequestLog          `json:"request_log"`
	Channels         []Channel           `json:"channels"`
	Routing          map[string][]string `json:"routing"` // public model → channel ids, in order
	Store            Store               `json:"store"`
	Journal          Journal             `json:"journal"`
	Queue            Queue               `json:"queue"`

	// Test changes timing constants, for tests and stress runs. Refused unless the public listener is
	// on a loopback address, so it cannot reach production by accident.
	Test *Timeouts `json:"test_timeouts,omitempty"`

	Timeouts Timeouts `json:"-"`
	Estimate Estimate `json:"-"`
	Pool     Pool     `json:"-"`
}

// UpstreamTimeouts exposes the workload-facing timeouts operators may tune in production for slow reasoning
// models (OP-1), while leaving internal and Cloudflare-coupled limits in Timeouts.
type UpstreamTimeouts struct {
	UpstreamHeader Duration `json:"upstream_header"`
	FirstToken     Duration `json:"first_token"`
	KeepAliveAfter Duration `json:"keep_alive_after"`
	// PrefillTokensPerSecond is the slowest prompt processing a healthy provider is allowed: the waits for the
	// upstream's headers and first content grow by one second per this many prompt tokens, because reading a
	// prompt takes time in proportion to its length (a fixed wait cuts large prompts off while they are being
	// read). 0 keeps the waits fixed.
	PrefillTokensPerSecond int `json:"prefill_tokens_per_second"`
}

// Access says who may use a channel.
const (
	AccessAll     = "all"
	AccessGranted = "granted" // only keys that were granted it (plan channels; keys come in step 4.1)
)

// Channel is one place requests can be sent: an address, a key, a profile and model names.
type Channel struct {
	ID        string            `json:"id"`
	BaseURL   string            `json:"base_url"`
	APIKeyEnv string            `json:"key_env"` // name of the environment variable holding the key
	APIKey    string            `json:"-"`       // filled by Load, never serialized
	Profile   json.RawMessage   `json:"profile"` // name of a built-in profile, or a profile object
	Models    map[string]string `json:"models"`  // public model → the channel's own model id
	Access    string            `json:"access"`  // default AccessAll
}

// Store names the persistent state (D-58). Without a PostgreSQL URL there are no client keys: every request is
// served, which the launch gate allows only on a loopback address.
type Store struct {
	PostgresEnv string `json:"postgres_env"`    // name of the environment variable holding the PostgreSQL URL
	Instance    string `json:"instance"`        // this process's name, for leases and logs (scale-out)
	PostgresURL string `json:"-"`               // filled by Load, never serialized
	AdminEnv    string `json:"admin_token_env"` // name of the environment variable holding the admin API token
	AdminToken  string `json:"-"`
	RedisEnv    string `json:"redis_env"` // optional: the environment variable holding a Redis URL; limits are shared (D-62)
	RedisURL    string `json:"-"`
}

// Estimate holds the token-estimate divisors (D-42, D-43): reserve high, settle low when unsure.
type Estimate struct {
	ReserveBytesPerToken float64 // 3.8: reservations and limits
	SettleBytesPerToken  float64 // 4: settlement without exact usage
}

// Pool sizes the upstream connection pool of one channel.
type Pool struct {
	MaxIdleConns    int
	IdleConnTimeout time.Duration
}

// RequestLog configures the one-line-per-request log (D-40, D-43).
type RequestLog struct {
	Dir       string `json:"dir"` // "" disables the file (tests, local runs)
	QueueSize int    `json:"-"`   // lines buffered before new ones are dropped (and counted)
	KeepDays  int    `json:"-"`   // 14
}

// Journal keeps every request in full, encrypted, on a local disk (internal/journal). It is optional: off when
// Dir is empty, or when no key is found (the gateway starts with a warning). It never affects requests.
type Journal struct {
	Dir        string   `json:"dir"`
	KeyFile    string   `json:"key_file"`    // a file holding the key: 64 hex digits (32 bytes)
	KeyEnv     string   `json:"key_env"`     // or an environment variable holding it; default TRACER_JOURNAL_KEY
	KeepDays   int      `json:"keep_days"`   // segments older than this are deleted; default 30
	QueueBytes int64    `json:"queue_bytes"` // records waiting in memory, at most; beyond it they are dropped (counted)
	SyncEvery  Duration `json:"sync_every"`  // a batch is written and synced this often; kill -9 loses at most this much
	Key        []byte   `json:"-"`
	Off        string   `json:"-"` // why it is off although Dir is set
}

// Queue lets a request wait, instead of 503, while every place for its model rests and the earliest is free again
// within MaxWait (and the client's own deadline); waiting requests are released round robin between keys.
type Queue struct {
	MaxWait  Duration `json:"max_wait"`  // 0: no queue
	PerKey   int      `json:"per_key"`   // waiting requests of one key, at most
	PerModel int      `json:"per_model"` // waiting requests for one model, at most
}

// Listen holds the three listener addresses.
type Listen struct {
	Public string `json:"public"`
	Admin  string `json:"admin"` // loopback only
	Ops    string `json:"ops"`   // loopback only
}

// Timeouts are per phase of a request.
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
	KeyReload       Duration `json:"key_reload"`       // how often keys are read again: the delay of a revocation
}

// Limits protect the gateway itself (hop 1).
type Limits struct {
	// MaxContextTokens is the longest context any configured model accepts. The per-model check
	// is the router's; this only sizes the front-door body limit.
	MaxContextTokens int64 `json:"max_context_tokens"`
	// MaxBodyBytes defaults to MaxContextTokens × BytesPerTokenBound when zero.
	MaxBodyBytes int64 `json:"-"`
	// MaxResponseBytes bounds a buffered non-stream response; same derivation (D-44).
	MaxResponseBytes int64 `json:"-"`
	MaxHeaderBytes   int   `json:"-"`
	// MaxOpenRequests caps requests in progress per instance (provisional until experiment E2).
	MaxOpenRequests int64 `json:"max_open_requests"`
	// BodyBudgetBytes caps the bytes of request bodies held in memory at once, over all requests.
	BodyBudgetBytes int64 `json:"body_budget_bytes"`
	// MaxSchedDelay: when the 99th percentile of the time a goroutine waits for a CPU exceeds it, new requests
	// are refused with 503 until it is below half (BUG-87: CPU overload queues work before the open-request cap
	// can see it). 0 turns the guard off.
	MaxSchedDelay Duration `json:"max_sched_delay"`
}

// BytesPerTokenBound is the upper bound of JSON body bytes per token: about 4 bytes of text per
// token, doubled for JSON escaping of non-ASCII text and message structure.
const BytesPerTokenBound = 8

// Default returns the configuration used when the file does not set a field.
func Default() Config {
	return Config{
		Listen: Listen{Public: ":8080", Admin: "127.0.0.1:8081", Ops: "127.0.0.1:9090"},
		UpstreamTimeouts: UpstreamTimeouts{
			UpstreamHeader: D(30 * time.Second),
			FirstToken:     D(120 * time.Second),
			KeepAliveAfter: D(70 * time.Second),
			// The slowest successful prompt in the 2c2g run read about 2,000 tokens per second (27k tokens in
			// 13.5 s); half that leaves room, and a 1M-token prompt still fits in stream_total.
			PrefillTokensPerSecond: 1000,
		},
		Timeouts: Timeouts{
			ClientHeader:    D(10 * time.Second),
			ClientBody:      D(30 * time.Second),
			UpstreamConnect: D(3 * time.Second),
			UpstreamHeader:  D(30 * time.Second),
			FirstToken:      D(120 * time.Second),
			IdleGap:         D(60 * time.Second),
			ClientWrite:     D(30 * time.Second),
			StreamTotal:     D(30 * time.Minute),
			NonStreamTotal:  D(10 * time.Minute),
			ClientIdle:      D(120 * time.Second),
			Drain:           D(30 * time.Second),
			KeepAliveAfter:  D(70 * time.Second),
			KeepAliveEvery:  D(20 * time.Second),
			KeyReload:       D(5 * time.Second),
		},
		Limits: Limits{
			MaxContextTokens: 1_000_000,
			MaxHeaderBytes:   64 << 10,
			MaxOpenRequests:  10_000,
			MaxSchedDelay:    D(20 * time.Millisecond),
			BodyBudgetBytes:  256 << 20,
		},
		Estimate:   Estimate{ReserveBytesPerToken: 3.8, SettleBytesPerToken: 4},
		RequestLog: RequestLog{QueueSize: 8192, KeepDays: 14},
		Journal:    Journal{KeyEnv: "TRACER_JOURNAL_KEY", KeepDays: 30, QueueBytes: 64 << 20, SyncEvery: D(200 * time.Millisecond)},
		Queue:      Queue{MaxWait: D(10 * time.Second), PerKey: 8, PerModel: 1000},
		// One idle connection per open request at the cap, so a full gateway never redials.
		Pool: Pool{MaxIdleConns: 10_000, IdleConnTimeout: 90 * time.Second},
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
