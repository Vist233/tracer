// Package auth answers one question before a request's body is read: whose key is this? It keeps the usable
// keys in an immutable table that a background reload replaces whole, so the request path takes no lock and
// does no I/O. Only SHA-256 hashes are kept: 256 random bits leave nothing to guess, so a slow password hash
// would buy nothing (step-4-accounts.md §5).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"llmgateway/internal/protocol"
	"llmgateway/internal/reqctx"
)

// Salt is an account's cache salt: the first 8 hex characters of SHA-256 of "llmgw:" and its id. It needs no
// secret: the gateway always puts it first in the prompt, so nobody controls the prefix even knowing another
// account's salt (D-62).
func Salt(accountID int64) string {
	h := sha256.Sum256([]byte("llmgw:" + strconv.FormatInt(accountID, 10)))
	return hex.EncodeToString(h[:4])
}

// KeyLen is the length of a key: "sk-" and 43 base64url characters (256 bits).
const KeyLen = 3 + 43

// Generate returns a new key, its SHA-256 and its prefix (shown in lists to recognise it). The one place that
// knows the key format; Who reads it back.
func Generate() (key string, hash [32]byte, prefix string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	key = "sk-" + base64.RawURLEncoding.EncodeToString(b[:])
	return key, sha256.Sum256([]byte(key)), key[:8]
}

// Entry is one usable key, as the store reads it.
type Entry struct {
	Hash    [32]byte
	Expires time.Time // zero: never
	Who     reqctx.Principal
}

type entry struct {
	expires time.Time
	who     *reqctx.Principal
}

// Keys is safe for concurrent use. The zero value refuses everybody.
type Keys struct {
	tab atomic.Pointer[map[[32]byte]entry]
}

// Load replaces the table. A request that has already looked its key up keeps what it found.
func (k *Keys) Load(es []Entry) {
	m := make(map[[32]byte]entry, len(es))
	for i := range es {
		who := es[i].Who
		m[es[i].Hash] = entry{expires: es[i].Expires, who: &who}
	}
	k.tab.Store(&m)
}

// Len is the number of usable keys.
func (k *Keys) Len() int {
	if m := k.tab.Load(); m != nil {
		return len(*m)
	}
	return 0
}

var errInvalid = &protocol.Error{Status: http.StatusUnauthorized, Code: protocol.CodeInvalidAPIKey,
	Message: "invalid API key: send Authorization: Bearer sk-..."}

// Who reads the Authorization header. Every refusal is the same answer, so it says nothing about which keys
// exist; the time is the same too, since a wrong key costs one hash and one map lookup like a right one.
func (k *Keys) Who(h http.Header, now time.Time) (*reqctx.Principal, *protocol.Error) {
	key, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok || len(key) != KeyLen || !strings.HasPrefix(key, "sk-") {
		return nil, errInvalid
	}
	m := k.tab.Load()
	if m == nil {
		return nil, errInvalid
	}
	e, ok := (*m)[sha256.Sum256([]byte(key))]
	if !ok || (!e.expires.IsZero() && !now.Before(e.expires)) {
		return nil, errInvalid
	}
	return e.who, nil
}
