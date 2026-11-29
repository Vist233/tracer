// Package route decides in which order the places that serve a model are tried. It is the seam for the
// allocation algorithm: policies over a table, with no I/O.
package route

import (
	"cmp"
	"hash/crc32"
	"slices"
	"sync/atomic"
	"time"
)

// Row is one place in the table of one decision.
type Row struct {
	Channel  string
	Feasible bool
	Why      string    // why not, when it is not
	Until    time.Time // when it may be, if known
	Inflight int64
}

// Policy returns indices of rows in the order to try them. key identifies the request's conversation (see
// SessionKey), 0 when none is known; a policy may ignore it. It must not mutate the rows and must be safe for
// concurrent calls.
type Policy func(key uint64, rows []Row) []int

// Ordered tries the feasible rows in the owner's order.
func Ordered(_ uint64, rows []Row) []int { return feasible(rows) }

func feasible(rows []Row) []int {
	out := make([]int, 0, len(rows))
	for i, r := range rows {
		if r.Feasible {
			out = append(out, i)
		}
	}
	return out
}

// NewRoundRobin returns a policy that rotates which feasible row is tried first on each decision,
// keeping the remaining feasible rows in rotated order for failover.
func NewRoundRobin() Policy {
	var next atomic.Uint64
	return func(_ uint64, rows []Row) []int { return rotate(feasible(rows), &next) }
}

func rotate(order []int, next *atomic.Uint64) []int {
	n := len(order)
	if n <= 1 {
		return order
	}
	start := int((next.Add(1) - 1) % uint64(n))
	if start == 0 {
		return order
	}
	out := make([]int, n)
	copy(out, order[start:])
	copy(out[n-start:], order[:start])
	return out
}

// NewAffinity returns a policy that keeps each conversation on one channel, so the provider's prompt cache,
// which holds the conversation's earlier turns, is hit. Each key ranks the channels by a hash of (key,
// channel) (rendezvous hashing): the first feasible one in its ranking is tried first and the rest follow in
// ranking order for failover. A channel that rests moves only its own conversations, to their second
// choice, and they return when it is feasible again; adding or removing a channel moves only the
// conversations that rank it first. Requests without a key rotate, as with NewRoundRobin.
func NewAffinity() Policy {
	var next atomic.Uint64
	return func(key uint64, rows []Row) []int {
		order := feasible(rows)
		if key == 0 {
			return rotate(order, &next)
		}
		if len(order) > 1 {
			score := make([]uint64, len(rows))
			for _, i := range order {
				score[i] = Score(key, rows[i].Channel)
			}
			slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(score[b], score[a]) })
		}
		return order
	}
}

// Score is the rendezvous weight of a channel for a key: deterministic across processes and restarts, so
// several gateways send one conversation to the same channel.
func Score(key uint64, channel string) uint64 {
	h := uint64(14695981039346656037) // FNV-1a of the channel id
	for i := 0; i < len(channel); i++ {
		h = (h ^ uint64(channel[i])) * 1099511628211
	}
	return mix(key ^ mix(h))
}

// mix is the splitmix64 finalizer: every input bit affects every output bit.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// sessionSpan is how much of a conversation's opening SessionKey reads: its first and last sessionSpan
// bytes, so the cost is bounded whatever the prompt's size, and two conversations that share a long system
// prompt but open with different user messages still get different keys.
const sessionSpan = 8 << 10

// SessionKey is the key of a conversation. explicit, when not empty, is an identity the client gave (a
// prompt_cache_key, a session header); otherwise opening is the conversation's opening bytes (its messages
// up to and including the first user message), which every later turn repeats unchanged. The key is never 0
// unless both are empty.
func SessionKey(explicit, opening []byte) uint64 {
	var h uint64
	switch {
	case len(explicit) > 0:
		h = hash64(1, explicit)
	case len(opening) > 2*sessionSpan:
		h = hash64(2, opening[:sessionSpan]) ^ mix(hash64(3, opening[len(opening)-sessionSpan:])+uint64(len(opening)))
	case len(opening) > 0:
		h = hash64(2, opening)
	default:
		return 0
	}
	if h == 0 {
		h = 1
	}
	return h
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// hash64 is a hardware CRC-32C of b (gigabytes per second, stable across processes), tagged with its domain
// and spread over 64 bits. It is for spreading load, not for security: two conversations that collide only
// share a channel.
func hash64(domain uint64, b []byte) uint64 {
	return mix(domain<<32 | uint64(crc32.Checksum(b, castagnoli)))
}

// Apply runs a policy and keeps the promises of the seam whatever it does: only feasible rows, each once.
// A policy that panics or returns an index that does not exist falls back to Ordered; ok is false then.
func Apply(p Policy, key uint64, rows []Row) (order []int, ok bool) {
	defer func() {
		if recover() != nil {
			order, ok = feasible(rows), false
		}
	}()
	seen := make([]bool, len(rows))
	raw := p(key, rows)
	order = raw[:0:0]
	for _, i := range raw {
		if i < 0 || i >= len(rows) {
			return feasible(rows), false
		}
		if rows[i].Feasible && !seen[i] {
			seen[i] = true
			order = append(order, i)
		}
	}
	return order, true
}

// Earliest is the first time any row may become feasible, zero if unknown.
func Earliest(rows []Row) time.Time {
	var t time.Time
	for _, r := range rows {
		if !r.Until.IsZero() && (t.IsZero() || r.Until.Before(t)) {
			t = r.Until
		}
	}
	return t
}
