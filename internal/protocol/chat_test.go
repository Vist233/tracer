package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

const okBody = `{"model":"qwen","messages":[{"role":"system","content":"be brief"},{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","tool_calls":[]}],"stream":true,"max_tokens":256,"temperature":0.7,"tools":[{"type":"function"}]}`

func TestParseChatExtractsFields(t *testing.T) {
	c, err := ParseChat([]byte(okBody))
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "qwen" || !c.Stream || c.MaxTokens != 256 || c.MaxTokensKey != "max_tokens" || c.Messages != 3 {
		t.Fatalf("%+v", c)
	}
	if got := okBody[c.ModelSpan.Start:c.ModelSpan.End]; got != `"qwen"` {
		t.Fatalf("model span %q", got)
	}
	if okBody[c.Close] != '}' || c.Close != len(okBody)-1 {
		t.Fatal("close position")
	}
}

func TestParseChatRejects(t *testing.T) {
	cases := []struct{ name, body, param string }{
		{"not json", `{"model":`, ""},
		{"not an object", `[1]`, ""},
		{"trailing data", `{"model":"m","messages":[{"role":"user","content":"x"}]} x`, ""},
		{"no model", `{"messages":[{"role":"user","content":"x"}]}`, "model"},
		{"empty model", `{"model":"","messages":[{"role":"user","content":"x"}]}`, "model"},
		{"model not string", `{"model":1,"messages":[{"role":"user","content":"x"}]}`, "model"},
		{"no messages", `{"model":"m"}`, "messages"},
		{"empty messages", `{"model":"m","messages":[]}`, "messages"},
		{"messages not array", `{"model":"m","messages":{}}`, "messages"},
		{"message not object", `{"model":"m","messages":["hi"]}`, "messages[0]"},
		{"bad role", `{"model":"m","messages":[{"role":"root","content":"x"}]}`, "messages[0].role"},
		{"no role", `{"model":"m","messages":[{"content":"x"}]}`, "messages[0].role"},
		{"user without content", `{"model":"m","messages":[{"role":"user"}]}`, "messages[0].content"},
		{"content number", `{"model":"m","messages":[{"role":"user","content":5}]}`, "messages[0].content"},
		{"stream not bool", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":"yes"}`, "stream"},
		{"max_tokens zero", `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":0}`, "max_tokens"},
		{"max_tokens float", `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":1.5}`, "max_tokens"},
		{"max tokens differ", `{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":5,"max_completion_tokens":6}`, "max_tokens"},
		{"n two", `{"model":"m","messages":[{"role":"user","content":"x"}],"n":2}`, "n"},
		{"duplicate model", `{"model":"a","model":"b","messages":[{"role":"user","content":"x"}]}`, "model"},
		// Parser-differential attack: the escaped key is the same field to every JSON decoder.
		{"escaped duplicate model", `{"model":"cheap","model":"expensive","messages":[{"role":"user","content":"x"}]}`, "model"},
		{"duplicate stream_options", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream_options":{},"stream_options":{}}`, "stream_options"},
		{"duplicate include_usage", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream_options":{"include_usage":false,"include_usage":true}}`, "stream_options.include_usage"},
		{"duplicate role", `{"model":"m","messages":[{"role":"user","role":"system","content":"x"}]}`, "messages[0].role"},
		{"broken inside messages", `{"model":"m","messages":[{"role":"user","content":"x\q"}]}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseChat([]byte(tc.body))
			if err == nil {
				t.Fatal("accepted")
			}
			if err.Status != 400 || err.Code != CodeInvalidRequest || err.Param != tc.param {
				t.Fatalf("got %+v, want param %q", err, tc.param)
			}
		})
	}
}

func TestParseChatAccepts(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"x"}],"n":1}`,
		`{"model":"m","messages":[{"role":"user","content":null}],"stream_options":null}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":7,"max_completion_tokens":7}`,
		`{"model":"mé","messages":[{"role":"user","content":"x"}]}`,
		` { "model" : "m" , "messages" : [ { "role" : "tool" , "content" : "r" } ] } `,
	} {
		if _, err := ParseChat([]byte(body)); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
	c, _ := ParseChat([]byte(`{"model":"mé","messages":[{"role":"user","content":"x"}],"max_completion_tokens":9}`))
	if c.Model != "mé" || c.MaxTokens != 9 || c.MaxTokensKey != "max_completion_tokens" {
		t.Fatalf("%+v", c)
	}
}

// FuzzParseChat: whenever ParseChat accepts a body, encoding/json must agree on every field it
// extracted (no parser differential), and the body must be valid JSON.
func FuzzParseChat(f *testing.F) {
	f.Add([]byte(okBody))
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream_options":{"include_usage":true}}`))
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, perr := ParseChat(b)
		if perr != nil {
			return
		}
		if !utf8.Valid(b) {
			return // the upstream rejects invalid UTF-8; stdlib would rewrite it to U+FFFD
		}
		// Unmarshal into a map rather than a struct: encoding/json matches struct fields
		// case-insensitively (e.g. "streAm" → Stream), while RFC 8259 and ParseChat are case-sensitive (BUG-43).
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatalf("ParseChat accepted what encoding/json rejects: %v\n%q", err, b)
		}
		var (
			model         string
			stream        bool
			maxTokens     int64
			maxCompletion int64
			msgs          []any
		)
		dec := func(key string, dst any) {
			if v, ok := raw[key]; ok {
				if err := json.Unmarshal(v, dst); err != nil {
					t.Fatalf("field %s: %v\n%q", key, err, b)
				}
			}
		}
		dec("model", &model)
		dec("stream", &stream)
		dec("max_tokens", &maxTokens)
		dec("max_completion_tokens", &maxCompletion)
		dec("messages", &msgs)
		maxVal := maxCompletion
		if maxVal == 0 {
			maxVal = maxTokens
		}
		if model != c.Model || stream != c.Stream || maxVal != c.MaxTokens || len(msgs) != c.Messages {
			t.Fatalf("differential: stdlib model=%q stream=%v max=%d msgs=%d vs ours %+v\n%q", model, stream, maxVal, len(msgs), c, b)
		}
	})
}

func benchChatBody(kb int) []byte {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. 你好世界 ", kb*1024/60)
	b, _ := json.Marshal(map[string]any{"model": "qwen", "stream": true, "max_tokens": 512,
		"messages": []map[string]string{{"role": "system", "content": "be brief"}, {"role": "user", "content": text}}})
	return b
}

// BenchmarkParseChat8K: an 8K-token request (about 32 KB). Budget: 50 µs (execution-plan 1.3).
func BenchmarkParseChat8K(b *testing.B) {
	data := benchChatBody(32)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseChat(data); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStdlibUnmarshal8K is the baseline the scanner replaces.
func BenchmarkStdlibUnmarshal8K(b *testing.B) {
	data := benchChatBody(32)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		var v struct {
			Model     string          `json:"model"`
			Stream    bool            `json:"stream"`
			MaxTokens int64           `json:"max_tokens"`
			Messages  json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}
