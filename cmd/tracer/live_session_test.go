//go:build live

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Vist233/tracer/internal/config"
)

// D-73, live: a plain OpenAI request with no x-opencode-session reaches OpenCode Go through the gateway and is
// answered (it was a 400 before the gateway set the header); the conversation's next turn is answered too and its
// usage says how much of the prompt the provider found cached. Four small paid calls.
func TestLiveOpenCodeWithoutASessionHeader(t *testing.T) {
	key := os.Getenv("OPENCODE_API_KEY")
	if key == "" {
		t.Skip("OPENCODE_API_KEY not set")
	}
	g := start(t, "http://127.0.0.1:1", func(c *config.Config) {
		c.Channels = []config.Channel{{ID: "opencode", BaseURL: "https://opencode.ai/inference/go", APIKey: key,
			Profile: json.RawMessage(`"opencode-go"`), Models: map[string]string{"deepseek-flash": "deepseek-v4.1-flash"}}}
		c.Routing = map[string][]string{"deepseek-flash": {"opencode"}}
	})
	system := strings.Repeat("You are a careful assistant for a Go gateway project. Answer in one word. ", 40)
	history := `{"role":"system","content":"` + system + `"},{"role":"user","content":"Say ok."}`
	for turn := range 4 {
		body := `{"model":"deepseek-flash","max_tokens":32,"messages":[` + history + `]}`
		resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("turn %d: %d %s", turn, resp.StatusCode, b)
		}
		var out struct {
			Usage struct {
				Prompt  int64 `json:"prompt_tokens"`
				Details struct {
					Cached int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(b, &out)
		t.Logf("turn %d: 200, prompt %d, cached %d", turn, out.Usage.Prompt, out.Usage.Details.Cached)
		history += `,{"role":"assistant","content":"ok"},{"role":"user","content":"Again, say ok."}`
	}
}
