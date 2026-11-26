package provider

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"llmgateway/internal/protocol"
)

func chat(t testing.TB, extra string) *protocol.Chat {
	t.Helper()
	c, perr := protocol.ParseChat([]byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"x"}]` + extra + `}`))
	if perr != nil {
		t.Fatal(perr)
	}
	return c
}

func translate(t testing.TB, p *Profile, extra string) (string, *protocol.Error) {
	t.Helper()
	b, perr := p.Translate(chat(t, extra), "up/model")
	return string(b.Bytes()), perr
}

// The measured table (step-3.1 brief §1.1), as request bodies.
func TestCommandCodeRequests(t *testing.T) {
	p := builtin(t, "commandcode")
	head := `{"model":"up/model","messages":[{"role":"user","content":"x"}]`
	for in, want := range map[string]string{
		"":                                `,"reasoning_effort":"off"}`, // D-24: off unless asked (BUG-31)
		`,"reasoning_effort":"none"`:      `,"reasoning_effort":"off"}`,
		`,"reasoning_effort":"n\u006fne"`: `,"reasoning_effort":"off"}`,
		`,"reasoning_\u0065ffort":"none"`: `,"reasoning_\u0065ffort":"off"}`,
		`,"reasoning_effort":"low"`:       `,"reasoning_effort":"low"}`,
		`,"reasoning_effort":null`:        `,"reasoning_effort":"off"}`,
		`,"reasoning_effort":"high"`:      `,"reasoning_effort":"high"}`,
		`,"user":"u","seed":7,"tools":[]`: `,"user":"u","seed":7,"tools":[],"reasoning_effort":"off"}`,
		`,"thinking":null`:                `,"thinking":null,"reasoning_effort":"off"}`,
		`,"stream":true`:                  `,"stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"off"}`,
	} {
		got, perr := translate(t, p, in)
		if perr != nil || got != head+want {
			t.Errorf("%s:\n got %s %v\nwant %s", in, got, perr, head+want)
		}
	}
	for _, in := range []string{`,"thinking":{"type":"disabled"}`, `,"enable_thinking":false`, `,"chat_template_kwargs":{"enable_thinking":false}`, `,"reasoning":{"effort":"none"}`, `,"th\u0069nking":{}`, `,"reasoning_effort":"low","reasoning_effort":"none"`} {
		if got, perr := translate(t, p, in); perr == nil || perr.Status != 400 {
			t.Errorf("%s was not refused: %s", in, got)
		}
	}
}

func TestEveryOperation(t *testing.T) {
	p, err := Parse([]byte(`{"id":"x","extends":"commandcode","request":[
		{"member":"a","rename":"b"},{"member":"c","clamp":[1,10]},{"member":"d","drop":true},{"member":"e","default":1},
		{"member":"f","when":{"k": true},"set":{"k":false}},{"member":"g","refuse":"no"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		// The base profile's rules come first: its default adds reasoning_effort before this one adds e (BUG-31).
		`,"a":1`:                           `,"b":1,"reasoning_effort":"off","e":1}`,
		`,"c":50`:                          `,"c":10,"reasoning_effort":"off","e":1}`,
		`,"c":0`:                           `,"c":1,"reasoning_effort":"off","e":1}`,
		`,"c":5`:                           `,"c":5,"reasoning_effort":"off","e":1}`,
		`,"c":"x"`:                         `,"c":"x","reasoning_effort":"off","e":1}`,
		`,"d":[1],"e":2`:                   `,"e":2,"reasoning_effort":"off"}`,
		`,"e":null`:                        `,"e":1,"reasoning_effort":"off"}`,
		`,"f":{"k":true}`:                  `,"f":{"k":false},"reasoning_effort":"off","e":1}`,
		`,"f":{"k":false}`:                 `,"f":{"k":false},"reasoning_effort":"off","e":1}`,
		`,"reasoning_effort":"none","d":1`: `,"reasoning_effort":"off","e":1}`,
	} {
		got, perr := translate(t, p, in)
		if perr != nil || !strings.HasSuffix(got, "]"+want) {
			t.Errorf("%s: %s %v", in, got, perr)
		}
	}
	for _, in := range []string{`,"g":1`, `,"a":1,"b":2`, `,"a":1,"a":2`} {
		if _, perr := translate(t, p, in); perr == nil {
			t.Errorf("%s accepted", in)
		}
	}
}

func TestBadProfiles(t *testing.T) {
	for _, raw := range []string{`"nope"`, `"../x"`, `{}`, `{"id":"x","unknown":1}`, `{"id":"x","extends":"nope"}`,
		`{"id":"x","request":[{"member":"model","set":"y"}]}`, `{"id":"x","request":[{"member":"messages","drop":true}]}`,
		`{"id":"x","request":[{"member":"a","rename":"model"}]}`, `{"id":"x","request":[{"member":"a"}]}`,
		`{"id":"x","request":[{"member":"a","drop":true,"refuse":"x"}]}`, `{"id":"x","request":[{"member":"","drop":true}]}`,
		`{"id":"x","request":[{"member":"a","clamp":[5,1]}]}`, `{"id":"x","request":[{"member":"a\"","drop":true}]}`,
		`{"id":"x","errors":[{"status":400,"kind":"nope"}]}`, `{"id":"x","errors":[{"status":400,"kind":"rate"}]}`,
		`{"id":"x","errors":[{"kind":"client"}]}`, `{"id":"x","errors":[{"status":1,"kind":"client","field":"z"}]}`, `5`} {
		if _, err := Parse(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// FuzzTranslate: any accepted request gives valid JSON with the channel's model, whatever the profile does.
func FuzzTranslate(f *testing.F) {
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"a":1,"d":2,"stream":true,"stream_options":null}`))
	p, err := Parse([]byte(`{"id":"x","extends":"commandcode","request":[{"member":"a","rename":"b"},{"member":"d","drop":true},{"member":"e","default":1},{"member":"max_tokens","clamp":[1,10]}]}`))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		c, perr := protocol.ParseChat(body)
		if perr != nil || !json.Valid(body) {
			return
		}
		out, perr := p.Translate(c, "up/model")
		if perr != nil {
			return
		}
		b := out.Bytes()
		c2, perr := protocol.ParseChat(b)
		if perr != nil || c2.Model != "up/model" || len(b) != out.Len() || !json.Valid(b) || c2.Stream && !c2.IncludeUsage {
			t.Fatalf("%v: %q from %q", perr, b, body)
		}
		if _, n := c2.Find("d"); n != 0 {
			t.Fatal("d was not dropped")
		}
	})
}

func BenchmarkCommandCodeTranslate8K(b *testing.B) {
	c, perr := protocol.ParseChat([]byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"%s"}],"reasoning_effort":"none"}`, strings.Repeat("x", 31<<10))))
	if perr != nil {
		b.Fatal(perr)
	}
	p := builtin(b, "commandcode")
	b.ReportAllocs()
	for b.Loop() {
		if _, perr := p.Translate(c, "deepseek/deepseek-v4.1-flash"); perr != nil {
			b.Fatal(perr)
		}
	}
}

// BUG-54: budget reserves the worst case with the model's output cap, so the request sent upstream must carry
// that cap: missing max_tokens is added, a larger one lowered, a smaller one kept (failed first).
func TestTheBudgetsCapReachesTheUpstream(t *testing.T) {
	p := builtin(t, "openai")
	for _, c := range []struct{ extra, want string }{
		{``, `"max_tokens":100`},
		{`,"max_tokens":5000`, `"max_tokens":100`},
		{`,"max_completion_tokens":5000`, `"max_completion_tokens":100`},
		{`,"max_tokens":50`, `"max_tokens":50`},
	} {
		ch := chat(t, c.extra)
		ch.CapTokens = 100
		b, perr := p.Translate(ch, "up/model")
		if perr != nil {
			t.Fatal(perr)
		}
		got := string(b.Bytes())
		if !strings.Contains(got, c.want) || strings.Count(got, "max_") != 1 {
			t.Errorf("%q: %s", c.extra, got)
		}
	}
}

// The cache salt (P4-9, D-62): first in the prompt as a message, or as a member, never for an empty salt.
func TestSalt(t *testing.T) {
	cc := builtin(t, "commandcode")
	vllm, err := Parse([]byte(`{"id":"vllm","salt":"member:cache_salt"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		p     *Profile
		extra string
		salt  string
		want  string
	}{
		{cc, ``, "a3f9c1e2", `"messages":[{"role":"system","content":"[a3f9c1e2]"},{"role":"user"`},
		{cc, ``, "", `"messages":[{"role":"user"`},
		{vllm, ``, "a3f9c1e2", `"cache_salt":"a3f9c1e2"`},
		{vllm, `,"cache_salt":"mine"`, "a3f9c1e2", `"cache_salt":"a3f9c1e2"`}, // the client cannot choose another account's
		{builtin(t, "openai"), ``, "a3f9c1e2", `"messages":[{"role":"user"`},
	} {
		ch := chat(t, c.extra)
		ch.Salt = c.salt
		b, perr := c.p.Translate(ch, "up/model")
		if perr != nil {
			t.Fatal(perr)
		}
		got := string(b.Bytes())
		if !strings.Contains(got, c.want) || !json.Valid(b.Bytes()) {
			t.Errorf("%s salt %q: %s", c.p.ID, c.salt, got)
		}
	}
	if _, err := Parse([]byte(`{"id":"x","salt":"front"}`)); err == nil {
		t.Error("an unknown salt place was accepted")
	}
	ext, err := Parse([]byte(`{"id":"cc2","extends":"commandcode"}`))
	if err != nil || ext.Salt != "message" {
		t.Errorf("extends did not keep the salt: %v %v", ext, err)
	}
}
