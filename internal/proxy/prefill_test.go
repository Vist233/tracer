package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

// A provider reads a prompt in time proportional to its length, so the waits for its headers grow with the
// request: a large prompt whose headers come after the fixed wait is not cut off (it was in the 2c2g run: every
// failover was a 115–247 KB prompt cut at the fixed 15 s), and a small one still is.
func TestTheHeaderWaitGrowsWithThePrompt(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond) // reading the prompt; the fixed wait is 300 ms
		sse(w, 0, `{"choices":[{"delta":{"content":"ok"}}]}`, `[DONE]`)
	}
	big := `{"model":"m","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("x", 4000) + `"}]}`
	for _, c := range []struct {
		name string
		rate float64 // bytes per second
		body string
		ok   bool
	}{
		{"fixed wait cuts a large prompt", 0, big, false},
		{"a large prompt gets its reading time", 4000, big, true}, // ~1 s more
		{"a small prompt does not", 4000, streamReq, false},       // ~20 ms more
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, slow, func(s *Sender) { s.T.PrefillBytesPerSecond = c.rate })
			resp := h.post(c.body)
			resp.Body.Close()
			rc := h.result()
			if ok := rc.Outcome.ErrorCode == ""; ok != c.ok {
				t.Fatalf("status %d, error %q, want ok=%v", resp.StatusCode, rc.Outcome.ErrorCode, c.ok)
			}
			if !c.ok && rc.Outcome.ErrorCode != protocol.CodeUpstreamTimeout {
				t.Fatalf("error %q, want a timeout", rc.Outcome.ErrorCode)
			}
		})
	}
}

func TestPrefill(t *testing.T) {
	if d := (Timeouts{PrefillBytesPerSecond: 4000}).prefill(400_000); d != 100*time.Second {
		t.Fatal(d)
	}
	if d := (Timeouts{}).prefill(400_000); d != 0 {
		t.Fatal(d)
	}
}
