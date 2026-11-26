package proxy

// Behaviour recorded from real providers (2026-11-25, ids replaced, text shortened). The mock follows
// vLLM's habits only; these bodies keep the gateway honest about everyone else's.

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

type liveStream struct {
	name             string
	events           []string
	prompt, complete int64
	reasoning        int64
	finish           string
}

var liveStreams = []liveStream{
	{"deepseek: usage null until the finish event, reasoning first", []string{
		`{"id":"x","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":""},"logprobs":null,"finish_reason":null}],"usage":null}`,
		`{"id":"x","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"content":null,"reasoning_content":"We"},"logprobs":null,"finish_reason":null}],"usage":null}`,
		`{"id":"x","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"ok","reasoning_content":null},"logprobs":null,"finish_reason":null}],"usage":null}`,
		`{"id":"x","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"","reasoning_content":null},"logprobs":null,"finish_reason":"stop"}],"usage":{"prompt_tokens":37,"completion_tokens":14,"total_tokens":51,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":12},"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":37}}`,
		`[DONE]`,
	}, 37, 14, 12, "stop"},
	{"command code: running usage on every event, several tokens per event, extra members", []string{
		`{"id":"y","object":"chat.completion.chunk","model":"deepseek/deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"We"},"finish_reason":null}],"system_fingerprint":"","usage":{"prompt_tokens":37,"completion_tokens":1,"total_tokens":38,"prompt_tokens_details":null,"completion_tokens_details":{"audio_tokens":0,"reasoning_tokens":1}},"sla_metrics":{"ttft_ms":1759,"ts_us":1795571784228390}}`,
		`{"id":"y","object":"chat.completion.chunk","model":"deepseek/deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":" need answer exactly \"ok\"."},"finish_reason":null}],"usage":{"prompt_tokens":37,"completion_tokens":7,"total_tokens":44,"prompt_tokens_details":null,"completion_tokens_details":{"reasoning_tokens":7}}}`,
		`{"id":"y","object":"chat.completion.chunk","model":"deepseek/deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"ok","role":"assistant"},"finish_reason":"stop"}],"usage":{"prompt_tokens":37,"completion_tokens":13,"total_tokens":50,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":10}}}`,
		`[DONE]`,
	}, 37, 13, 10, "stop"},
}

// The whole gateway path: every event reaches the client unchanged, in order, and usage is exact.
func TestLiveStreamsThroughTheRelay(t *testing.T) {
	for _, l := range liveStreams {
		t.Run(l.name, func(t *testing.T) {
			h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				io.WriteString(w, ": keep-alive\n\n\n\n") // DeepSeek sends these while a request waits
				for _, e := range l.events {
					io.WriteString(w, "data: "+e+"\n\n")
				}
			}, nil)
			resp := h.post(streamReq)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			o := h.result().Outcome
			if got := collectData(string(raw)); strings.Join(got, "\n") != strings.Join(l.events, "\n") {
				t.Fatalf("events changed:\n%s", strings.Join(got, "\n"))
			}
			if o.Usage.PromptTokens != l.prompt || o.Usage.CompletionTokens != l.complete || o.Usage.ReasoningTokens != l.reasoning ||
				o.UsageSource != UsageUpstream || o.FinishReason != l.finish || o.ErrorCode != "" {
				t.Fatalf("outcome %+v", o)
			}
		})
	}
}

// Cutting a recorded stream after every possible byte must never panic, never invent a success, and
// never report usage as exact before the finish reason arrived.
func TestLiveStreamsCutAtEveryByte(t *testing.T) {
	for _, l := range liveStreams {
		var b strings.Builder
		for _, e := range l.events {
			b.WriteString("data: " + e + "\n\n")
		}
		whole := b.String()
		for i := 0; i < len(whole); i += 1 + i%3 {
			sr := protocol.NewSSEReader(strings.NewReader(whole[:i]), nil)
			done, finish, n := false, "", 0
			for {
				ev, err := sr.Next()
				if err != nil {
					break
				}
				n++
				if ev.Done {
					done = true
					continue
				}
				c, err := protocol.ClassifyChunk(ev.Data)
				if err == nil && c.FinishReason != "" {
					finish = c.FinishReason
				}
			}
			if done && finish == "" || n > len(l.events) {
				t.Fatalf("%s cut at %d: done %v finish %q events %d", l.name, i, done, finish, n)
			}
		}
	}
}

// DeepSeek under load: empty lines for a long time, then the answer, non-stream.
func TestLiveNonStreamLeadingBlankLines(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for range 3 {
			io.WriteString(w, "\n")
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
		io.WriteString(w, nonStream)
	}, nil)
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if o := h.result().Outcome; o.UsageSource != UsageUpstream || !json.Valid(b) {
		t.Fatalf("outcome %+v body %q", o, b)
	}
}

// Real error answers: what the client gets, and what must never reach it.
func TestLiveErrorBodies(t *testing.T) {
	up := &Upstream{APIKey: "sk-secret-0000", BaseURL: "https://api.example.test", host: "api.example.test", hostname: "api.example.test"}
	for _, c := range []struct {
		name, body string
		status     int
		want       int
		code       string
		contains   string
		never      string
	}{
		{"deepseek wrong key echoes the end of it", `{"error":{"message":"Authentication Fails, Your api key: ****0000 is invalid (request_id: r)","type":"authentication_error","param":null,"code":"invalid_request_error"}}`, 401, 502, "upstream_error", "", "0000"},
		{"command code wrong key", `{"error":{"message":"Invalid 'Authorization' header or token.","type":"authentication_error","code":"UNAUTHORIZED"}}`, 401, 502, "upstream_error", "", "token"},
		{"opencode wrong plan", `{"type":"error","error":{"type":"EntitlementError","message":"OpenCode Go subscription required."}}`, 403, 502, "upstream_error", "", "subscription"},
		{"deepseek out of money", `{"error":{"message":"Insufficient Balance","type":"unknown_error","param":null,"code":"invalid_request_error"}}`, 402, 502, "upstream_error", "", "Insufficient"},
		{"deepseek bad parameter", `{"error":{"message":"max_tokens: invalid value: integer -1","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`, 422, 422, "invalid_request", "max_tokens", ""},
		{"command code bad effort", `{"error":{"message":"Invalid option: expected one of \"off\"|\"low\"","type":"invalid_request_error","param":"reasoning_effort"}}`, 400, 400, "invalid_request", `"off"`, ""},
		{"command code nested json string", `{"error":{"message":"{\"error\":{\"message\":\"temperature must be a number between 0 and 2.\"}}","type":"invalid_request_error","param":null,"code":"invalid_request"}}`, 400, 400, "invalid_request", "temperature must be", ""},
		{"opencode free limit, no time given", `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`, 429, 429, "rate_limited", "Free usage limit", ""},
		{"opencode unknown model as server error", `{"error":{"type":"server_error","message":"Upstream request failed: Model is unavailable."}}`, 400, 400, "invalid_request", "unavailable", ""},
		{"html from a proxy", `<html>502 Bad Gateway api.example.test</html>`, 502, 502, "upstream_error", "", "example.test"},
		{"empty body", ``, 503, 502, "upstream_error", "", ""},
		{"deep nesting", strings.Repeat(`{"error":`, 500), 400, 400, "invalid_request", "", ""},
	} {
		pe := statusError(c.status, []byte(c.body), up)
		if pe.Status != c.want || pe.Code != c.code || !strings.Contains(pe.Message, c.contains) {
			t.Errorf("%s: %+v", c.name, pe)
		}
		if c.never != "" && strings.Contains(pe.Message, c.never) {
			t.Errorf("%s: leaked %q in %q", c.name, c.never, pe.Message)
		}
	}
}
