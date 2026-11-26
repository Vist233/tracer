package store

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Vist233/tracer/internal/budget"
)

// Limits shares limits between gateways through Redis (optional, D-58, D-62). It implements budget.Shared with two
// Lua scripts, each one atomic round trip. Money never goes through Redis.
type Limits struct {
	c             *redis.Client
	take, acquire *redis.Script
}

var _ budget.Shared = (*Limits)(nil)

//go:embed lua/take.lua
var takeLua string

//go:embed lua/acquire.lua
var acquireLua string

// OpenRedis connects to the Redis named by url (redis://host:port/db). Only a bad URL is an error. warning is not
// empty when Redis is unreachable now (limits count per gateway until it answers) or may lose the limits under
// memory pressure (an eviction policy other than noeviction: limits would silently reset).
func OpenRedis(ctx context.Context, url string) (l *Limits, warning string, err error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, "", fmt.Errorf("store: redis: %w", err)
	}
	opt.MaxRetries = -1              // one try: a failure means "count here" (R-d), never a hidden retry on the request path
	opt.ContextTimeoutEnabled = true // a call's deadline bounds socket reads and writes too (BUG-59; the default read timeout is 3 s)
	c := redis.NewClient(opt)
	if err := c.Ping(ctx).Err(); err != nil { // Redis is optional: unreachable at start is an outage like any other (BUG-62)
		return &Limits{c: c, take: redis.NewScript(takeLua), acquire: redis.NewScript(acquireLua)},
			"redis is not reachable at start (" + err.Error() + "): limits count per gateway until it is", nil
	}
	if v, err := c.ConfigGet(ctx, "maxmemory-policy").Result(); err == nil && v["maxmemory-policy"] != "noeviction" {
		warning = "redis maxmemory-policy is " + v["maxmemory-policy"] + ", not noeviction: limits may be evicted and reset"
	}
	return &Limits{c: c, take: redis.NewScript(takeLua), acquire: redis.NewScript(acquireLua)}, warning, nil
}

// Close closes the connections.
func (l *Limits) Close() { l.c.Close() }

// key gives every name its own hash slot ({…}), so each script touches one slot in a cluster too.
func key(name string) string { return "tracer:{" + name + "}" }

// Take takes at least need and up to want tokens from the shared bucket.
func (l *Limits) Take(ctx context.Context, name string, limit int64, per time.Duration, need, want int64) (int64, time.Duration, error) {
	return l.takeAt(ctx, name, limit, per, need, want, "")
}

func (l *Limits) takeAt(ctx context.Context, name string, limit int64, per time.Duration, need, want int64, now string) (int64, time.Duration, error) {
	args := []any{limit, per.Milliseconds(), need, want}
	if now != "" {
		args = append(args, now)
	}
	r, err := l.take.Run(ctx, l.c, []string{key(name)}, args...).Int64Slice()
	if err != nil || len(r) != 2 {
		return 0, 0, fmt.Errorf("store: redis take: %v", err)
	}
	return r[0], time.Duration(r[1]) * time.Millisecond, nil
}

// Acquire takes a slot of name for id until ttl if fewer than limit are held.
func (l *Limits) Acquire(ctx context.Context, name, id string, limit int64, ttl time.Duration) (bool, error) {
	n, err := l.acquire.Run(ctx, l.c, []string{key(name)}, id, limit, ttl.Milliseconds()).Int64()
	if err != nil {
		return false, fmt.Errorf("store: redis acquire: %w", err)
	}
	return n == 1, nil
}

// Release gives the slot of id back; releasing twice is harmless.
func (l *Limits) Release(ctx context.Context, name, id string) error {
	if err := l.c.ZRem(ctx, key(name), id).Err(); err != nil {
		return fmt.Errorf("store: redis release: %w", err)
	}
	return nil
}
