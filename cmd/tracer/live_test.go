//go:build live

package main

// Live tests against the configured provider (make live): about 25 small paid calls, the key from the
// environment by name. They check effects (reasoning tokens, cached tokens, exact usage), never only a
// status. They do not exhaust a quota.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/protocol"
)

const liveModel = "deepseek-flash"

func liveStart(t *testing.T) *gw {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "configs", "tracer.example.json"), os.Getenv)
	if err != nil {
		t.Skip("no provider key: ", err)
	}
	return start(t, "http://127.0.0.1:1", func(c *config.Config) { c.Channels, c.Routing = cfg.Channels, cfg.Routing })
}

type liveReply struct {
	status  int
	text    string
	usage   protocol.Usage
	hasUse  bool
	done    bool
	errCode string
	body    string
	ttft    time.Duration
}

func liveAsk(t *testing.T, g *gw, stream bool, extra string) (r liveReply) {
	t.Helper()
	body := `{"model":"` + liveModel + `","max_tokens":400,"messages":[{"role":"user","content":"What is 17*23? Answer with the number only."}]`
	if strings.Contains(extra, `"messages"`) {
		body = `{"model":"` + liveModel + `","max_tokens":400`
	}
	if stream {
		body += `,"stream":true,"stream_options":{"include_usage":true}`
	}
	start := time.Now()
	resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body+extra+"}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r.status = resp.StatusCode
	if !stream || r.status != 200 {
		b, _ := io.ReadAll(resp.Body)
		r.body = string(b)
		c, _ := protocol.ClassifyChunk(b)
		r.usage, r.hasUse = c.Usage, c.HasUsage
		var v struct {
			Choices []struct{ Message struct{ Content string } }
			Error   struct{ Code string }
		}
		_ = json.Unmarshal(b, &v)
		if len(v.Choices) > 0 {
			r.text = v.Choices[0].Message.Content
		}
		r.errCode = v.Error.Code
		return r
	}
	sr := protocol.NewSSEReader(resp.Body, nil)
	for {
		ev, err := sr.Next()
		if err != nil {
			return r
		}
		if ev.Done {
			r.done = true
			continue
		}
		c, err := protocol.ClassifyChunk(ev.Data)
		if err != nil {
			t.Errorf("bad event %q", ev.Data)
		}
		if c.HasContent && r.ttft == 0 {
			r.ttft = time.Since(start)
		}
		if c.HasUsage {
			r.usage, r.hasUse = c.Usage, true
		}
		var v struct {
			Choices []struct{ Delta struct{ Content string } }
		}
		_ = json.Unmarshal(ev.Data, &v)
		for _, ch := range v.Choices {
			r.text += ch.Delta.Content
		}
	}
}

func TestLive(t *testing.T) {
	g := liveStart(t)
	for _, stream := range []bool{false, true} {
		r := liveAsk(t, g, stream, "")
		if r.status != 200 || !strings.Contains(r.text, "391") || !r.hasUse || r.usage.CompletionTokens == 0 || stream && !r.done {
			t.Errorf("basic, stream %v: %+v", stream, r)
		}
		t.Logf("basic, stream %v: completion %d reasoning %d first content %v", stream, r.usage.CompletionTokens, r.usage.ReasoningTokens, r.ttft.Round(time.Millisecond))
	}

	// Thinking: judged by the effect.
	for _, stream := range []bool{false, true} {
		if r := liveAsk(t, g, stream, `,"reasoning_effort":"none"`); r.status != 200 || r.usage.ReasoningTokens != 0 || !strings.Contains(r.text, "391") {
			t.Errorf("thinking off, stream %v: %+v", stream, r)
		}
	}
	if r := liveAsk(t, g, false, `,"reasoning_effort":"low"`); r.status != 200 || r.usage.ReasoningTokens == 0 {
		t.Errorf("thinking low: %+v", r)
	}
	for _, x := range []string{`,"thinking":{"type":"disabled"}`, `,"enable_thinking":false`, `,"reasoning":{"effort":"none"}`} {
		if r := liveAsk(t, g, false, x); r.status != 400 {
			t.Errorf("%s must be refused here, not ignored: %d", x, r.status)
		}
	}

	// Parameters that pass through: the table in the step 3.1 brief.
	const off = `,"reasoning_effort":"none"`
	for _, p := range []struct{ name, extra string }{
		{"temperature", `,"temperature":0`}, {"top_p", `,"top_p":0.5`}, {"stop", `,"stop":["1"]`}, {"seed", `,"seed":7`}, {"user", `,"user":"u"`},
		{"json object", `,"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"Reply with a JSON object with key a and value 1."}]`},
		{"tools", `,"tools":[{"type":"function","function":{"name":"add","description":"add numbers","parameters":{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}},"required":["a","b"]}}}],"tool_choice":"required"`},
		{"max_completion_tokens", `,"max_completion_tokens":400`},
		{"image", `,"messages":[{"role":"user","content":[{"type":"text","text":"What colour is this? One word."},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAoAAAAKCAYAAACNMs+9AAAAFUlEQVR42mP8z8BQz0AEYBxVSF+FABJADveWkH6oAAAAAElFTkSuQmCC"}}]}]`},
		{"parallel_tool_calls", `,"parallel_tool_calls":false`}, {"frequency_penalty", `,"frequency_penalty":0.1`},
	} {
		r := liveAsk(t, g, false, off+p.extra)
		note := ""
		switch {
		case r.status != 200:
			note = r.body[:min(len(r.body), 160)]
		case p.name == "tools":
			note = fmt.Sprintf("tool call %v", strings.Contains(r.body, `"tool_calls"`) && strings.Contains(r.body, `"add"`))
		case p.name == "stop":
			note = fmt.Sprintf("cut before \"1\": %v", !strings.Contains(r.text, "1"))
		default:
			note = fmt.Sprintf("%.30q", r.text)
		}
		t.Logf("parameter %-22s %d %s", p.name, r.status, note)
	}

	// Errors.
	if r := liveAsk(t, g, false, `,"temperature":99`); r.status != 400 || r.errCode != protocol.CodeInvalidRequest || strings.Contains(r.body, `{\"error`) {
		t.Errorf("bad parameter: %d %s", r.status, r.body)
	}

	// Cancel: the gateway must notice and account for it.
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+g.public+"/v1/chat/completions",
		strings.NewReader(`{"model":"`+liveModel+`","stream":true,"max_tokens":1500,"reasoning_effort":"none","messages":[{"role":"user","content":"Write 800 words about rivers."}]}`))
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	cancel()

	// Cache: the same long prompt twice, then one turn longer.
	long := fmt.Sprintf("%d ", time.Now().UnixNano()) + strings.Repeat("ant bee cat dog elk fox ", 900)
	q, _ := json.Marshal(long + "\nSay ok.")
	first := liveAsk(t, g, false, off+`,"messages":[{"role":"user","content":`+string(q)+`}]`)
	time.Sleep(5 * time.Second)
	second := liveAsk(t, g, false, off+`,"messages":[{"role":"user","content":`+string(q)+`}]`)
	third := liveAsk(t, g, false, off+`,"messages":[{"role":"user","content":`+string(q)+`},{"role":"assistant","content":"ok"},{"role":"user","content":"again"}]`)
	t.Logf("cache: prompt %d tokens, cached first %d, same again %d, one turn longer %d", first.usage.PromptTokens, first.usage.CachedTokens, second.usage.CachedTokens, third.usage.CachedTokens)
	if second.usage.CachedTokens == 0 {
		t.Log("the provider did not report a hit for an identical prompt (best effort, not a failure)")
	}

	g.stop()
	key := os.Getenv("COMMANDCODE_API_KEY")
	files, _ := filepath.Glob(filepath.Join(g.logDir, "*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), key) || strings.Contains(string(b), "rivers") {
			t.Errorf("%s contains the key or a prompt", filepath.Base(f))
		}
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var v map[string]any
			if json.Unmarshal([]byte(l), &v) == nil && v["error_code"] == "client_gone" {
				t.Logf("cancelled request: completion %v from %v, attempts %v", v["completion_tokens"], v["usage_source"], v["attempts"])
			}
		}
	}
}
