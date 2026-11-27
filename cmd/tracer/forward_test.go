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

// A profile's forward_headers is the only way a client header reaches a provider (D-43): with opencode-go the
// session header passes as received; the client's key, cookies and every other header never do; with a profile
// that names nothing, not even the session header passes.
func TestForwardedHeadersEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		profile string
		want    string
	}{{"opencode-go", "conv-42"}, {"openai", ""}} {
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
				c.Channels[0].Profile = json.RawMessage(`"` + tc.profile + `"`)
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
