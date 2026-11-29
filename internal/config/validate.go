package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"time"
)

// cloudflareIdle is how long Cloudflare keeps a proxied connection with no bytes before cutting it.
const cloudflareIdle = 100 * time.Second

// Validate rejects configurations that cannot work, naming the field. All problems are reported
// at once.
func (c *Config) Validate() error {
	var errs []error
	bad := func(field, format string, a ...any) {
		errs = append(errs, fmt.Errorf("config: %s: %s", field, fmt.Sprintf(format, a...)))
	}

	checkAddr := func(field, addr string, loopbackOnly bool) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			bad(field, "want host:port, got %q", addr)
			return
		}
		if loopbackOnly {
			ip, err := netip.ParseAddr(host)
			if host != "localhost" && (err != nil || !ip.IsLoopback()) {
				bad(field, "must listen on a loopback address, got %q", host)
			}
		}
	}
	checkAddr("listen.public", c.Listen.Public, false)
	checkAddr("listen.admin", c.Listen.Admin, true)
	checkAddr("listen.ops", c.Listen.Ops, true)

	t := c.Timeouts
	for _, f := range []struct {
		name string
		v    Duration
	}{
		{"client_header", t.ClientHeader}, {"client_body", t.ClientBody},
		{"upstream_connect", t.UpstreamConnect}, {"upstream_header", t.UpstreamHeader},
		{"first_token", t.FirstToken}, {"idle_gap", t.IdleGap}, {"client_write", t.ClientWrite},
		{"stream_total", t.StreamTotal}, {"non_stream_total", t.NonStreamTotal},
		{"client_idle", t.ClientIdle}, {"drain", t.Drain},
		{"keep_alive_after", t.KeepAliveAfter}, {"keep_alive_every", t.KeepAliveEvery},
		{"key_reload", t.KeyReload},
	} {
		if f.v <= 0 {
			bad("timeouts."+f.name, "must be positive, got %s", f.v.Std())
		}
	}
	if t.KeyReload > 0 && t.KeyReload.Std() < time.Second {
		bad("timeouts.key_reload", "must be at least 1s, got %s", t.KeyReload.Std())
	}
	if t.IdleGap.Std() >= cloudflareIdle {
		bad("timeouts.idle_gap", "must be under Cloudflare's %s idle cut, got %s", cloudflareIdle, t.IdleGap.Std())
	}
	if t.KeepAliveAfter.Std() >= cloudflareIdle || t.KeepAliveEvery.Std() >= cloudflareIdle {
		bad("timeouts.keep_alive_after", "keep-alive must start and repeat within Cloudflare's %s idle cut", cloudflareIdle)
	}
	if c.UpstreamTimeouts.PrefillTokensPerSecond < 0 {
		bad("timeouts.prefill_tokens_per_second", "must not be negative")
	}
	if t.UpstreamHeader > t.FirstToken {
		bad("timeouts.upstream_header", "longer than first_token")
	}
	if t.FirstToken > t.StreamTotal {
		bad("timeouts.first_token", "longer than stream_total")
	}

	l := c.Limits
	if l.MaxContextTokens <= 0 {
		bad("limits.max_context_tokens", "must be positive")
	}
	if l.MaxBodyBytes <= 0 {
		bad("limits.max_body_bytes", "must be positive")
	}
	if l.MaxResponseBytes <= 0 {
		bad("limits.max_response_bytes", "must be positive")
	}
	if l.MaxHeaderBytes < 4<<10 {
		bad("limits.max_header_bytes", "must be at least 4096, got %d", l.MaxHeaderBytes)
	}
	if l.MaxOpenRequests <= 0 {
		bad("limits.max_open_requests", "must be positive")
	}
	if l.MaxSchedDelay < 0 {
		bad("limits.max_sched_delay", "must not be negative (0 turns the guard off)")
	}
	if l.BodyBudgetBytes < l.MaxBodyBytes {
		bad("limits.body_budget_bytes", "smaller than max_body_bytes (%d < %d): the largest request could never be admitted", l.BodyBudgetBytes, l.MaxBodyBytes)
	}

	for i, cidr := range c.TrustedProxies {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			bad(fmt.Sprintf("trusted_proxies[%d]", i), "not a CIDR: %q", cidr)
		}
	}

	e := c.Estimate
	if e.ReserveBytesPerToken < 1 || e.SettleBytesPerToken < 1 {
		bad("estimate", "bytes per token must be at least 1")
	} else if e.ReserveBytesPerToken > e.SettleBytesPerToken {
		bad("estimate.reserve_bytes_per_token", "larger than settle_bytes_per_token: reservations would estimate fewer tokens than settlement")
	}
	if c.RequestLog.QueueSize <= 0 || c.RequestLog.KeepDays <= 0 {
		bad("request_log", "queue_size and keep_days must be positive")
	}

	loopback := func() bool {
		host, _, err := net.SplitHostPort(c.Listen.Public)
		ip, err2 := netip.ParseAddr(host)
		return host == "localhost" || err == nil && err2 == nil && ip.IsLoopback()
	}
	if c.Test != nil && !loopback() {
		bad("test_timeouts", "only allowed when listen.public is a loopback address")
	}
	ids := map[string]Channel{}
	if st := c.Store; st.PostgresEnv != "" {
		if st.PostgresURL == "" {
			bad("store.postgres_env", "environment variable %s is empty", st.PostgresEnv)
		}
		if st.Instance == "" {
			bad("store.instance", "a name for this process is required with a store")
		}
		if st.AdminEnv != "" && len(st.AdminToken) < 32 {
			bad("store.admin_token_env", "environment variable %s must hold at least 32 characters", st.AdminEnv)
		}
	}
	if st := c.Store; st.RedisEnv != "" {
		if st.PostgresEnv == "" {
			bad("store.redis_env", "Redis shares limits of keys, which need store.postgres_env")
		}
		if st.RedisURL == "" {
			bad("store.redis_env", "environment variable %s is empty", st.RedisEnv)
		}
	}
	for i, ch := range c.Channels {
		f := func(name string) string { return fmt.Sprintf("channels[%d].%s", i, name) }
		if !validID(ch.ID) {
			bad(f("id"), "want 1 to 40 of a-z 0-9 - _, got %q", ch.ID)
		} else if _, dup := ids[ch.ID]; dup {
			bad(f("id"), "%q is used twice", ch.ID)
		}
		ids[ch.ID] = ch
		if pu, err := url.Parse(ch.BaseURL); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" || pu.User != nil || pu.RawQuery != "" {
			bad(f("base_url"), "want an http(s) URL without credentials or query, got %q", ch.BaseURL)
		}
		if ch.APIKeyEnv != "" && ch.APIKey == "" {
			bad(f("key_env"), "environment variable %s is empty", ch.APIKeyEnv)
		}
		if len(ch.Profile) == 0 {
			bad(f("profile"), "required: a built-in name or a profile object")
		}
		if len(ch.Models) == 0 {
			bad(f("models"), "required: public model to the channel's model id")
		}
		for pub, up := range ch.Models {
			if pub == "" || up == "" {
				bad(f("models"), "empty model name in %q: %q", pub, up)
			}
		}
		// The launch gate (D-51, A3): without client keys (store.postgres_env), whoever reaches the public
		// address spends the upstream key or uses granted channels.
		hasKeys := c.Store.PostgresEnv != ""
		if ch.APIKeyEnv != "" && !loopback() && !hasKeys {
			bad(f("key_env"), "a channel with a key needs client keys (store.postgres_env); without them listen.public must be a loopback address")
		}
		switch ch.Access {
		case AccessAll:
		case AccessGranted:
			if !loopback() && !hasKeys {
				bad(f("access"), "granted channels need client keys (store.postgres_env); without them listen.public must be a loopback address")
			}
		default:
			bad(f("access"), "want %q or %q, got %q", AccessAll, AccessGranted, ch.Access)
		}
	}
	for model, order := range c.Routing {
		if len(order) == 0 {
			bad("routing."+model, "needs at least one channel")
		}
		seen := map[string]bool{}
		for _, id := range order {
			ch, ok := ids[id]
			switch {
			case !ok:
				bad("routing."+model, "unknown channel %q", id)
			case seen[id]:
				bad("routing."+model, "channel %q listed twice", id)
			case ch.Models[model] == "":
				bad("routing."+model, "channel %q has no model id for it", id)
			}
			seen[id] = true
		}
	}
	if j := c.Journal; j.Dir != "" {
		if j.KeepDays < 0 {
			bad("journal.keep_days", "must be 0 (keep) or positive, got %d", j.KeepDays)
		}
		if j.QueueBytes <= 0 {
			bad("journal.queue_bytes", "must be positive, got %d", j.QueueBytes)
		}
		if j.SyncEvery.Std() <= 0 {
			bad("journal.sync_every", "must be positive")
		}
	}
	if q := c.Queue; q.MaxWait.Std() < 0 || q.MaxWait.Std() > 10*time.Minute {
		bad("queue.max_wait", "must be between 0 (no queue) and 10m")
	} else if q.MaxWait.Std() > 0 && (q.PerKey < 1 || q.PerModel < q.PerKey) {
		bad("queue", "per_key must be at least 1 and per_model at least per_key (got %d, %d)", q.PerKey, q.PerModel)
	}
	return errors.Join(errs...)
}

func validID(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return len(s) > 0 && len(s) <= 40
}
