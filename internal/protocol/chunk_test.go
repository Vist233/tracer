package protocol

import (
	"encoding/json"
	"testing"
)

func TestClassifyChunk(t *testing.T) {
	cases := []struct {
		name, data string
		want       Chunk
	}{
		{"token", `{"choices":[{"delta":{"content":"Hi"},"finish_reason":null}],"usage":null}`,
			Chunk{HasContent: true}},
		{"role only", `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, Chunk{}},
		{"reasoning", `{"choices":[{"delta":{"reasoning_content":"hmm"}}]}`, Chunk{HasContent: true}},
		{"tool call", `{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, Chunk{HasContent: true}},
		{"finish", `{"choices":[{"delta":{},"finish_reason":"length"}]}`, Chunk{FinishReason: "length"}},
		{"usage", `{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":2,"total_tokens":22,"prompt_tokens_details":{"cached_tokens":16},"completion_tokens_details":{"reasoning_tokens":1}}}`,
			Chunk{HasUsage: true, Usage: Usage{PromptTokens: 20, CompletionTokens: 2, TotalTokens: 22, CachedTokens: 16, ReasoningTokens: 1}}},
		{"usage with spaces", `{ "usage" : { "prompt_tokens" : 3 } }`, Chunk{HasUsage: true, Usage: Usage{PromptTokens: 3}}},
		// The model writes the text "usage":{"prompt_tokens":999} — it is inside a string, escaped,
		// so it can never be read as the usage member.
		{"usage text in content", `{"choices":[{"delta":{"content":"\"usage\":{\"prompt_tokens\":999}"}}],"usage":null}`,
			Chunk{HasContent: true}},
		// A provider-specific object that happens to contain a "usage" key is not the usage member.
		{"nested usage key", `{"choices":[],"x_provider":{"usage":{"prompt_tokens":999}}}`, Chunk{}},
		{"usage in tool args", `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"usage\":{}}"}}]}}]}`,
			Chunk{HasContent: true}},
		{"error", `{"error":{"message":"context too long","code":400}}`,
			Chunk{Err: &Error{Status: 502, Code: CodeUpstream, Message: "context too long"}}},
		{"non-stream response", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
			Chunk{HasContent: true, FinishReason: "stop", HasUsage: true, Usage: Usage{PromptTokens: 5, CompletionTokens: 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyChunk([]byte(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if (got.Err == nil) != (tc.want.Err == nil) || (got.Err != nil && *got.Err != *tc.want.Err) {
				t.Fatalf("err %+v, want %+v", got.Err, tc.want.Err)
			}
			got.Err, tc.want.Err = nil, nil
			got.Choices = 0 // checked in TestChunkChoicesCount
			if got != tc.want {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestClassifyChunkRejectsBrokenJSON(t *testing.T) {
	for _, d := range []string{`{"choices":[`, `not json`, `{"usage":{"prompt_tokens":1}} extra`} {
		if _, err := ClassifyChunk([]byte(d)); err == nil {
			t.Errorf("accepted %q", d)
		}
	}
}

// BenchmarkClassifyChunk: the structural scan of one typical token event. Budget: 1 µs.
func BenchmarkClassifyChunk(b *testing.B) {
	data := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"qwen","choices":[{"index":0,"delta":{"content":" token"},"logprobs":null,"finish_reason":null}],"usage":null}`)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ClassifyChunk(data); err != nil {
			b.Fatal(err)
		}
	}
}

func TestChunkChoicesCount(t *testing.T) {
	for data, want := range map[string]int{
		`{"choices":[],"usage":{"prompt_tokens":1}}`:                                    0, // usage-only: may be dropped
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1}}`: 1, // usage on the finish event: must be forwarded
		`{"choices":[{"index":0},{"index":1}]}`:                                         2,
		`{"usage":null}`:                                                                0,
	} {
		c, err := ClassifyChunk([]byte(data))
		if err != nil || c.Choices != want {
			t.Errorf("%s: choices %d err %v, want %d", data, c.Choices, err, want)
		}
	}
}

// BUG-20: a JSON text cut inside a string panicked (slice bounds), and one cut later reported facts
// from the half it had seen. Every prefix of a full event must give an error and no facts.
func TestBUG20EveryPrefixIsAnErrorWithoutFacts(t *testing.T) {
	for _, ev := range []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":"h\u00e9"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"completion_tokens_details":{"reasoning_tokens":1}}}`,
		`{"error":{"message":"a \"b\"","type":"x","code":"y"}}`,
	} {
		for i := range len(ev) {
			c, err := ClassifyChunk([]byte(ev[:i]))
			if err == nil || c != (Chunk{}) {
				t.Fatalf("prefix %d %q: %+v %v", i, ev[:i], c, err)
			}
		}
		if _, err := ClassifyChunk([]byte(ev)); err != nil {
			t.Fatal(err)
		}
	}
}

// FuzzClassifyChunk: never panics; facts only from valid JSON (checked against encoding/json).
func FuzzClassifyChunk(f *testing.F) {
	f.Add([]byte(`{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1}}`))
	f.Add([]byte(`{"error":{"message":"m"}}`))
	f.Add([]byte(`{"choices":[{"delta":{"content":"x"},"finish_reason":"st`))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := ClassifyChunk(b)
		if err != nil && c != (Chunk{}) {
			t.Fatalf("facts from an invalid event: %+v", c)
		}
		if err == nil && !json.Valid(b) {
			t.Fatalf("accepted invalid JSON %q", b)
		}
	})
}
