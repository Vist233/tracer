package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Vist233/tracer/internal/config"
)

// A profile's forward_headers is the only way a client header reaches a provider (D-43): a profile naming the
// session header passes it as received; the client's key, cookies and every other header never do; with a profile
// that names nothing, not even the session header passes. opencode-go no longer forwards it: the gateway sets it
// (D-73, TestOpenCodeGetsTheGatewaysSession).
func TestForwardedHeadersEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		profile string
		want    string
	}{{`{"id":"fw","forward_headers":["x-opencode-session"]}`, "conv-42"}, {`"openai"`, ""}} {
		t.Run(tc.profile, func(t *testing.T) {
			ok := fakeUpstream(t, 0, 2)
			var mu sync.Mutex
			var seen http.Header
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = r.Header.Clone()
				mu.Unlock()
				ok.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(up.Close)
			g := start(t, up.URL, func(c *config.Config) {
				c.Channels[0].Profile = json.RawMessage(tc.profile)
				c.Channels[0].APIKey = "upstream-key"
			})
			req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(streamBody()))
			req.Header.Set("Authorization", "Bearer client-key")
			req.Header.Set("Cookie", "c=1")
			req.Header.Set("X-Opencode-Session", "conv-42")
			req.Header.Set("X-Other", "nope")
			req.Header.Set("X-Forwarded-For", "10.0.0.1")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			if resp.StatusCode != 200 || seen == nil {
				t.Fatalf("status %d, upstream saw %v", resp.StatusCode, seen)
			}
			if got := seen.Get("X-Opencode-Session"); got != tc.want {
				t.Errorf("session header upstream %q, want %q", got, tc.want)
			}
			if seen.Get("Authorization") != "Bearer upstream-key" || seen.Get("Cookie") != "" || seen.Get("X-Other") != "" || seen.Get("X-Forwarded-For") != "" {
				t.Errorf("leaked or wrong: %v", seen)
			}
		})
	}
}

// D-73 (SEC-5, SEC-7), over TCP: a plain OpenAI request (no session header) reaches an opencode-go channel with
// x-opencode-session set by the gateway, the same value on the next turn; a session the client names is never
// sent as written.
func TestOpenCodeGetsTheGatewaysSession(t *testing.T) {
	ok := fakeUpstream(t, 0, 2)
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-Opencode-Session"))
		mu.Unlock()
		ok.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(up.Close)
	g := start(t, up.URL, func(c *config.Config) { c.Channels[0].Profile = json.RawMessage(`"opencode-go"`) })
	send := func(body, session string) {
		t.Helper()
		req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(body))
		if session != "" {
			req.Header.Set("X-Opencode-Session", session)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	turn1 := `{"model":"qwen3.6","stream":true,"messages":[{"role":"system","content":"agent"},{"role":"user","content":"fix the bug"}]}`
	turn2 := `{"model":"qwen3.6","stream":true,"messages":[{"role":"system","content":"agent"},{"role":"user","content":"fix the bug"},{"role":"assistant","content":"done"},{"role":"user","content":"thanks"}]}`
	send(turn1, "")
	send(turn2, "")
	send(turn1, "CANARY-9")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 || len(seen[0]) != 32 || seen[1] != seen[0] {
		t.Fatalf("upstream saw sessions %q: want one 32-digit value for both turns", seen)
	}
	if seen[2] == "CANARY-9" || strings.Contains(seen[2], "CANARY") || seen[2] == "" {
		t.Fatalf("the client's session went upstream as %q", seen[2])
	}
}
