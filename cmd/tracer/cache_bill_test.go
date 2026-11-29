package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
)

// The client pays for its own cache misses, never for the gateway's (D-70), end to end with the database. One
// conversation, two caching providers in order. Turn 2 finds a refusing (429) and is served by b, which never saw
// the conversation; turn 3 goes back to a. With input at 1 µ$ a token and cached input and output free, a client
// whose conversation had stayed on one provider pays exactly its last turn's prompt; that is the bill here too.
func TestTheClientPaysOnlyItsOwnCacheMissesWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	a, b := &cacheUpstream{prefixes: map[string]bool{}}, &cacheUpstream{prefixes: map[string]bool{}}
	var refuse atomic.Bool
	sa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse.Load() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
			return
		}
		a.ServeHTTP(w, r)
	}))
	defer sa.Close()
	sb := httptest.NewServer(b)
	defer sb.Close()
	g := start(t, sa.URL, func(c *config.Config) {
		withStore(url)(c)
		c.Channels = []config.Channel{
			{ID: "a", BaseURL: sa.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"m": "m"}},
			{ID: "b", BaseURL: sb.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"m": "m"}},
		}
		c.Routing = map[string][]string{"m": {"a", "b"}}
	})
	adm := adminAPI(t, g.admin)
	if code, v := adm("POST", "/admin/prices", `{"model":"m","input":1000000,"cached":0,"output":0,"max_output":8}`); code != 201 {
		t.Fatalf("price: %d %v", code, v)
	}
	const credit = 100_000_000
	code, v := adm("POST", "/admin/users", fmt.Sprintf(`{"name":"agent","credit_micro_usd":%d}`, credit))
	key, _ := v["key"].(string)
	if code != 201 || key == "" {
		t.Fatalf("register: %d %v", code, v)
	}
	time.Sleep(1200 * time.Millisecond) // the next key reload

	msgs := agentOpening(1)
	var last int64
	send := func(n int) {
		t.Helper()
		body := `{"model":"m","max_tokens":8,"messages":[` + msgs + `]}`
		req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("turn %d: %d %s", n, resp.StatusCode, b)
		}
		last, _ = msgBytes(t, msgs)
		msgs += agentStep(1, n)
	}
	send(1) // a
	refuse.Store(true)
	send(2) // a refuses: b, a miss the gateway caused
	refuse.Store(false)
	time.Sleep(2500 * time.Millisecond) // a's rest ends
	send(3)                             // a again: it holds turn 1, not turn 2
	send(4)                             // a: the provider's own cache
	time.Sleep(1500 * time.Millisecond) // the last flush
	if a.requests != 3 || b.requests != 1 {
		t.Fatalf("a served %d, b %d: the test did not move the conversation", a.requests, b.requests)
	}
	var balance int64
	if err := db.QueryRow(context.Background(), `SELECT balance FROM accounts WHERE id = 1`).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	charged := credit - balance
	providers := (a.prompt - a.cached) + (b.prompt - b.cached) // what the providers billed as uncached
	t.Logf("client charged %d µ$, providers billed %d uncached tokens, last prompt %d", charged, providers, last)
	if charged != last {
		t.Fatalf("charged %d, want the last prompt %d (as if the conversation had stayed on one provider)", charged, last)
	}
	if providers <= charged {
		t.Fatalf("providers billed %d uncached tokens, not more than the client's %d: nothing was moved", providers, charged)
	}
	if got := metric(t, g.ops, "tracer_cache_credit_tokens_total"); got != fmt.Sprint(providers-charged) {
		t.Fatalf("credit metric %s, want %d", got, providers-charged)
	}
}
