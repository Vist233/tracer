package protocol

import (
	"encoding/json"
	"testing"
)

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("rewrite produced invalid JSON: %v\n%s", err, b)
	}
	return m
}

func TestApplyNothingReturnsOriginal(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`)
	c, _ := ParseChat(body)
	out := c.Apply(Rewrite{IncludeUsage: true, Model: "m"})
	if &out[0] != &body[0] {
		t.Fatal("copied although nothing changed")
	}
}

func TestApplyIncludeUsageEveryShape(t *testing.T) {
	cases := map[string]string{
		"absent":       `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`,
		"null":         `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":null}`,
		"empty object": `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{}}`,
		"other option": `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"continuous_usage_stats":false}}`,
		"false":        `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":false}}`,
		"spaces":       `{ "model" : "m" , "messages":[{"role":"user","content":"x"}] , "stream" : true , "stream_options" : { } } `,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := ParseChat([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			out := c.Apply(Rewrite{IncludeUsage: true})
			m := decode(t, out)
			so, _ := m["stream_options"].(map[string]any)
			if so["include_usage"] != true {
				t.Fatalf("include_usage not set: %s", out)
			}
			// The result must parse again with no duplicate fields.
			if c2, err := ParseChat(out); err != nil || !c2.IncludeUsage {
				t.Fatalf("re-parse: %v %+v\n%s", err, c2, out)
			}
			if name == "other option" && so["continuous_usage_stats"] != false {
				t.Fatal("other option lost")
			}
		})
	}
}

func TestApplyNonStreamLeavesUsageAlone(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`)
	c, _ := ParseChat(body)
	if out := c.Apply(Rewrite{IncludeUsage: true}); string(out) != string(body) {
		t.Fatalf("non-stream request changed: %s", out)
	}
}

func TestApplyModelAndUsageTogetherPreserveEverythingElse(t *testing.T) {
	body := `{"model":"alias","temperature":0.70,"messages":[{"role":"user","content":"x"}],"stream":true,"tools":[{"type":"function","function":{"name":"f"}}],"big":12345678901234567890}`
	c, _ := ParseChat([]byte(body))
	out := c.Apply(Rewrite{Model: "Qwen/Qwen3-32B\"x", IncludeUsage: true})
	want := `{"model":"Qwen/Qwen3-32B\"x","temperature":0.70,"messages":[{"role":"user","content":"x"}],"stream":true,"tools":[{"type":"function","function":{"name":"f"}}],"big":12345678901234567890,"stream_options":{"include_usage":true}}`
	if string(out) != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
}
