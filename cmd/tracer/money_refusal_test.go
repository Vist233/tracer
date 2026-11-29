package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Vist233/tracer/internal/config"
)

// OP-6, over TCP: a Command Code channel whose account is empty answers 400 "insufficient credits". The client gets
// its answer from the next channel, never the provider's refusal, and the empty channel is not asked again while
// it rests.
func TestOP6AnEmptyCommandCodeAccountFailsOver(t *testing.T) {
	var empty atomic.Int64
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		empty.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`))
	}))
	t.Cleanup(a.Close)
	b := fakeUpstream(t, 0, 2)
	g := start(t, a.URL, func(c *config.Config) {
		c.Channels[0].Profile = json.RawMessage(`"commandcode"`)
		c.Channels = append(c.Channels, config.Channel{ID: "second", BaseURL: b.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}})
		c.Routing["qwen3.6"] = []string{"fake", "second"}
	})
	for i := range 2 {
		resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || strings.Contains(sb.String(), "credits") {
			t.Fatalf("request %d: status %d body %q: the client saw the empty account", i, resp.StatusCode, sb.String())
		}
	}
	if n := empty.Load(); n != 1 {
		t.Fatalf("the empty channel was asked %d times, want once (then it rests)", n)
	}
}
