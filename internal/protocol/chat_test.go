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
		{"escaped duplicate model", `{"model":"cheap","mo\u0064el":"expensive","messages":[{"role":"user","content":"x"}]}`, "model"},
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

// A Go upstream folds JSON struct field names. Reject alternate spellings before
// forwarding them, even when the canonical spelling is absent or follows them.
func TestParseChatRejectsCaseAliases(t *testing.T) {
	fields := map[string]string{
		"model": `"other"`, "messages": `[]`, "stream": `false`,
		"stream_options": `{}`, "max_tokens": `7`, "max_completion_tokens": `7`,
		"n": `2`, "logprobs": `true`,
	}
	base := `"model":"m","messages":[{"role":"user","content":"x"}]`
	for field, value := range fields {
		for _, alias := range []string{strings.ToUpper(field), strings.ToUpper(field[:1]) + field[1:]} {
			for _, body := range []string{
				`{` + base + `,"` + alias + `":` + value + `}`,
				`{"` + alias + `":` + value + `,` + base + `}`,
				`{` + base + `,"` + alias + `":null}`,
			} {
				if _, err := ParseChat([]byte(body)); err == nil || err.Status != 400 || err.Param != field {
					t.Errorf("accepted alias %s: %s, error=%v", alias, body, err)
				}
			}
		}
	}
	for _, tc := range []struct{ body, param string }{
		{`{` + base + `,"\u004dodel":"other"}`, "model"},
		{`{` + base + `,"ſtream":false}`, "stream"},
		{`{"model":"m","messages":[{"role":"user","Role":"system","content":"x"}]}`, "messages[0].role"},
		{`{"model":"m","messages":[{"role":"user","content":"x","Content":null}]}`, "messages[0].content"},
		{`{` + base + `,"stream_options":{"Include_Usage":false}}`, "stream_options.include_usage"},
	} {
		if _, err := ParseChat([]byte(tc.body)); err == nil || err.Status != 400 || err.Param != tc.param {
			t.Errorf("accepted alias: %s, error=%v", tc.body, err)
		}
	}
}

// FuzzParseChat: whenever ParseChat accepts a body, encoding/json must agree on every field it
// extracted (no parser differential), and the body must be valid JSON.
func FuzzParseChat(f *testing.F) {
	f.Add([]byte(okBody))
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream_options":{"include_usage":true}}`))
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`))
	f.Add([]byte(`{"model":"m","Model":"other","messages":[{"role":"user","content":"x"}]}`))
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"ſtream":false}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, perr := ParseChat(b)
		if perr != nil {
			return
		}
		if !utf8.Valid(b) {
			return // the upstream rejects invalid UTF-8; stdlib would rewrite it to U+FFFD
		}
		// Check both upstream styles: exact-name maps and case-insensitive Go structs.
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
		var folded struct {
			Model               string            `json:"model"`
			Stream              bool              `json:"stream"`
			MaxTokens           int64             `json:"max_tokens"`
			MaxCompletionTokens int64             `json:"max_completion_tokens"`
			Messages            []json.RawMessage `json:"messages"`
			StreamOptions       *struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.Unmarshal(b, &folded); err != nil {
			t.Fatalf("case-insensitive upstream rejects accepted request: %v\n%q", err, b)
		}
		if folded.Model != model || folded.Stream != stream || folded.MaxTokens != maxTokens || folded.MaxCompletionTokens != maxCompletion || len(folded.Messages) != len(msgs) || (folded.StreamOptions != nil && folded.StreamOptions.IncludeUsage) != c.IncludeUsage {
			t.Fatalf("case-insensitive upstream disagrees: %+v vs %+v\n%q", folded, c, b)
		}
	})
}

func TestCaseGuardPreservesExtensionsAndEscapedCanonicalNames(t *testing.T) {
	body := `{"mo\u0064el":"m","messages":[{"ro\u006ce":"user","con\u0074ent":"x"}],"st\u0072eam":true,"stream_options":{"include_\u0075sage":false,"vendor":1},"max_\u0074okens":5,"VendorOption":{"Model":"opaque","Max_Tokens":999},"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"Model":{"type":"string"}}}}}]}`
	c := mustParse(t, body)
	if !c.Stream || c.MaxTokens != 5 || c.IncludeUsage {
		t.Fatalf("bad extraction: %+v", c)
	}
	out := c.Apply(Rewrite{Model: "upstream/m", IncludeUsage: true})
	var before, after map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &after); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"VendorOption", "tools", "messages"} {
		if string(before[field]) != string(after[field]) {
			t.Errorf("changed opaque field %s", field)
		}
	}
	reparsed := mustParse(t, string(out))
	if reparsed.Model != "upstream/m" || !reparsed.IncludeUsage || reparsed.MaxTokens != 5 {
		t.Fatalf("bad rewrite: %s", out)
	}
}

func benchChatBody(kb int) []byte {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. 你好世界 ", kb*1024/60)
	b, _ := json.Marshal(map[string]any{"model": "qwen", "stream": true, "max_tokens": 512,
		"messages": []map[string]string{{"role": "system", "content": "be brief"}, {"role": "user", "content": text}}})
	return b
}

// BenchmarkParseChat8K: an 8K-token request (about 32 KB). Budget: 50 µs.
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
