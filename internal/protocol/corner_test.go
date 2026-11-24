package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const msgs = `"messages":[{"role":"user","content":"x"}]`

func TestNullOptionalFieldsMeanNotSet(t *testing.T) {
	c, err := ParseChat([]byte(`{"model":"m",` + msgs + `,"stream":null,"max_tokens":null,"max_completion_tokens":null,"n":null,"logprobs":null,"stream_options":null,"temperature":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Stream || c.MaxTokens != 0 || c.Logprobs {
		t.Fatalf("%+v", c)
	}
	for _, body := range []string{
		`{"model":null,` + msgs + `}`,
		`{"model":"m","messages":null}`,
		`{"model":"m",` + msgs + `,"stream":null,"stream":true}`, // a duplicate is a duplicate, null or not
	} {
		if _, err := ParseChat([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestNumericBoundaries(t *testing.T) {
	cases := map[string]bool{ // max_tokens value → accepted
		"1": true, "9223372036854775807": true, "9223372036854775808": false,
		"0": false, "-1": false, "1.0": false, "1e3": false, `"5"`: false,
	}
	for v, ok := range cases {
		_, err := ParseChat([]byte(`{"model":"m",` + msgs + `,"max_tokens":` + v + `}`))
		if (err == nil) != ok {
			t.Errorf("max_tokens %s: accepted %v, want %v (%v)", v, err == nil, ok, err)
		}
	}
	if _, err := ParseChat([]byte(`{"model":"m",` + msgs + `,"n":1.0}`)); err == nil {
		t.Error("n 1.0 accepted")
	}
}

// Keys with the same names nested elsewhere (tools, content parts) are not the top-level fields.
func TestNestedNamesAreNotTopLevelFields(t *testing.T) {
	body := `{"model":"a","tools":[{"model":"b","stream":"x","messages":[]}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","role":"evil","model":"c"}]}],"metadata":{"max_tokens":-5}}`
	c, err := ParseChat([]byte(body))
	if err != nil || c.Model != "a" || c.Messages != 1 || c.MaxTokens != 0 {
		t.Fatalf("err %v chat %+v", err, c)
	}
}

func TestManyMessages(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"model":"m","messages":[`)
	for i := 0; i < 10000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"role":"user","content":"message %d"}`, i)
	}
	b.WriteString(`]}`)
	c, err := ParseChat([]byte(b.String()))
	if err != nil || c.Messages != 10000 {
		t.Fatalf("err %v messages %d", err, c.Messages)
	}
}

func TestApplyCornerShapes(t *testing.T) {
	// Escaped model value, trailing whitespace after the object, newlines inside.
	body := "{\n  \"model\": \"q\\u0077en\",\n  \"messages\": [{\"role\":\"user\",\"content\":\"x\"}],\n  \"stream\": true\n}\n\n"
	c, err := ParseChat([]byte(body))
	if err != nil || c.Model != "qwen" {
		t.Fatalf("err %v model %q", err, c.Model)
	}
	out := c.Apply(Rewrite{Model: "upstream-id", IncludeUsage: true})
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid after rewrite: %v\n%s", err, out)
	}
	if m["model"] != "upstream-id" || !strings.HasSuffix(string(out), "}\n\n") {
		t.Fatalf("rewrite wrong: %s", out)
	}
	c2, err := ParseChat(out)
	if err != nil || !c2.IncludeUsage || c2.Model != "upstream-id" {
		t.Fatalf("re-parse: %v %+v", err, c2)
	}
}

func TestLogprobsTruthyVariants(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "false": false, `"true"`: true, "1": true, "0": true, `{}`: true, "null": false} {
		c, err := ParseChat([]byte(`{"model":"m",` + msgs + `,"logprobs":` + v + `}`))
		if err != nil || c.Logprobs != want {
			t.Errorf("logprobs %s: %v err %v, want %v", v, c.Logprobs, err, want)
		}
	}
}

func TestSSEByteOrderMarkIsIgnored(t *testing.T) {
	for _, stream := range []string{"\xEF\xBB\xBFdata: a\n\n", "\xEF\xBB\xBFdata: a", "\xEF\xBB"} {
		got := collect(strings.NewReader(stream))
		want := "a"
		if stream == "\xEF\xBB" {
			want = ""
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%q: got %q", stream, got)
		}
	}
	// A BOM in the middle of a stream is data, not stripped.
	if got := collect(strings.NewReader("data: a\n\n\xEF\xBB\xBFdata: b\n\n")); len(got) != 1 {
		t.Errorf("mid-stream BOM: %q", got)
	}
}

func TestChunkCornerValues(t *testing.T) {
	cases := []struct {
		data string
		want Usage
	}{
		{`{"usage":{"prompt_tokens":10.0,"completion_tokens":2.7}}`, Usage{PromptTokens: 10, CompletionTokens: 2}},
		{`{"usage":{"prompt_tokens":-3,"completion_tokens":"4"}}`, Usage{}},
		{`{"usage":{"prompt_tokens":5,"prompt_tokens_details":null,"completion_tokens_details":{"reasoning_tokens":null}}}`, Usage{PromptTokens: 5}},
		{`{"usage":{"prompt_tokens":1e3}}`, Usage{PromptTokens: 1000}},
	}
	for _, tc := range cases {
		c, err := ClassifyChunk([]byte(tc.data))
		if err != nil || !c.HasUsage || c.Usage != tc.want {
			t.Errorf("%s: usage %+v err %v, want %+v", tc.data, c.Usage, err, tc.want)
		}
	}
	// Odd shapes must not be mistaken for anything.
	for _, d := range []string{`{"error":"just a string"}`, `{"choices":"x"}`, `{"choices":[1,"a",null]}`, `{"usage":[1]}`} {
		c, err := ClassifyChunk([]byte(d))
		if err != nil || c.Err != nil || c.HasUsage || c.HasContent {
			t.Errorf("%s: %+v %v", d, c, err)
		}
	}
}
