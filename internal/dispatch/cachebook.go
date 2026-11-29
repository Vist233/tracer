package dispatch

import (
	"sync"
	"time"
)

// The cache book decides whose a cache miss is (D-70). A provider caches what it has seen; a conversation's
// next turn finds its earlier turns cached only on the channel that served them. If the gateway sends the turn
// elsewhere (a rest, a failover, round robin), the miss is the gateway's: the client is billed as if the earlier
// turn's prompt had been cached. A miss on the same channel is the provider's, and the client pays what the
// provider reports.
const (
	// cacheMemory is how long a turn's cache is assumed to live at its provider; after it a miss is nobody's
	// fault. Providers keep caches from minutes to hours; agent turns come seconds apart.
	cacheMemory = 30 * time.Minute
	// bookSize bounds the conversations remembered (about 64 bytes each): 64k is a few megabytes.
	bookSize = 1 << 16
)

type lastTurn struct {
	channel string
	prompt  int64
	at      time.Time
}

type cacheBook struct {
	mu sync.Mutex
	m  map[uint64]lastTurn
}

func newCacheBook() *cacheBook { return &cacheBook{m: make(map[uint64]lastTurn)} }

// served records a turn of conversation key on channel and returns the prompt tokens the client is billed as
// cached beyond what the provider reported: the earlier turn's prompt (at most this one's) when the earlier
// turn was on another channel within cacheMemory, less what was cached anyway.
func (b *cacheBook) served(key uint64, channel string, prompt, cached int64, now time.Time) (credit int64) {
	if key == 0 || channel == "" || prompt <= 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.m[key]; ok && prev.channel != channel && now.Sub(prev.at) < cacheMemory {
		credit = max(min(prev.prompt, prompt)-cached, 0)
	}
	if _, ok := b.m[key]; !ok && len(b.m) >= bookSize {
		b.evict(now)
	}
	b.m[key] = lastTurn{channel: channel, prompt: prompt, at: now}
	return credit
}

// evict drops the expired turns, or one turn when none has expired.
func (b *cacheBook) evict(now time.Time) {
	for k, t := range b.m {
		if now.Sub(t.at) >= cacheMemory {
			delete(b.m, k)
		}
	}
	if len(b.m) >= bookSize {
		for k := range b.m {
			delete(b.m, k)
			break
		}
	}
}
