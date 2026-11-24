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
	} {
		if f.v <= 0 {
			bad("timeouts."+f.name, "must be positive, got %s", f.v.Std())
		}
	}
	if t.IdleGap.Std() >= cloudflareIdle {
		bad("timeouts.idle_gap", "must be under Cloudflare's %s idle cut, got %s", cloudflareIdle, t.IdleGap.Std())
	}
	if t.KeepAliveAfter.Std() >= cloudflareIdle || t.KeepAliveEvery.Std() >= cloudflareIdle {
		bad("timeouts.keep_alive_after", "keep-alive must start and repeat within Cloudflare's %s idle cut", cloudflareIdle)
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

	u := c.Upstream
	if pu, err := url.Parse(u.BaseURL); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		bad("upstream.base_url", "want an http(s) URL, got %q", u.BaseURL)
	}
	if u.APIKeyEnv != "" && u.APIKey == "" {
		bad("upstream.api_key_env", "environment variable %s is empty", u.APIKeyEnv)
	}
	if u.MaxIdleConns <= 0 {
		bad("upstream.max_idle_conns", "must be positive")
	}
	if u.IdleConnTimeout <= 0 {
		bad("upstream.idle_conn_timeout", "must be positive")
	}
	return errors.Join(errs...)
}
