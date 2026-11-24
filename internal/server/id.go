package server

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// newID returns a 128-bit request id as 32 hex characters: a 48-bit Unix millisecond timestamp
// followed by 80 random bits (the UUIDv7 layout without version bits).
//
// Why this shape: the id is the idempotency key of every write about the request (journal,
// ledger), so it must be unique; it is also a PostgreSQL primary key, so it should be time-ordered:
// new rows land at the right end of the B-tree index instead of on random pages, and sorting by id
// is sorting by time. 80 random bits make collisions within one millisecond negligible.
func newID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	_, _ = rand.Read(b[6:]) // crypto/rand.Read never returns an error (Go 1.24+)
	return hex.EncodeToString(b[:])
}

// sanitizeClientID keeps a client-supplied request id only if it is short printable ASCII, so it
// can be echoed and logged safely.
func sanitizeClientID(s string) string {
	if len(s) == 0 || len(s) > 128 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return ""
		}
	}
	return s
}
