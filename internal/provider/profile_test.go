package provider

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Vist233/tracer/internal/protocol"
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

// Measured provider rules, as request bodies.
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

// BUG-57: the budget's cap and a profile rule on the same member edited the same bytes twice (a panic, 500), and
// rules never saw an added max_tokens (a default added a second one). The cap now goes through the member's
// rules: a clamp or set bounds it further, a rename renames it, a drop drops it (failed first).
func TestBUG57TheCapGoesThroughTheRules(t *testing.T) {
	for _, c := range []struct{ rules, extra, want, not string }{
		{`[{"member":"max_tokens","clamp":[1,4096]}]`, `,"max_tokens":100000`, `"max_tokens":4096`, ``},
		{`[{"member":"max_tokens","clamp":[1,99999]}]`, `,"max_tokens":100000`, `"max_tokens":8192`, ``},
		{`[{"member":"max_tokens","default":1000}]`, ``, `"max_tokens":8192`, `"max_tokens":1000`},
		{`[{"member":"max_tokens","rename":"max_completion_tokens"}]`, ``, `"max_completion_tokens":8192`, `"max_tokens"`},
		{`[{"member":"max_tokens","rename":"max_completion_tokens"}]`, `,"max_tokens":100000`, `"max_completion_tokens":8192`, `"max_tokens"`},
		{`[{"member":"max_tokens","set":2000}]`, `,"max_tokens":100000`, `"max_tokens":2000`, ``},
	} {
		p, err := Parse([]byte(`{"id":"x","request":` + c.rules + `}`))
		if err != nil {
			t.Fatal(err)
		}
		ch := chat(t, c.extra)
		ch.CapTokens = 8192
		b, perr := p.Translate(ch, "up/model")
		if perr != nil {
			t.Fatalf("%s %s: %v", c.rules, c.extra, perr)
		}
		got := string(b.Bytes())
		if !strings.Contains(got, c.want) || (c.not != "" && strings.Contains(got, c.not)) || !json.Valid(b.Bytes()) || strings.Count(got, "max_") != 1 {
			t.Errorf("%s %s: %s", c.rules, c.extra, got)
		}
	}
}

// BUG-58: a client that sent max_tokens and max_completion_tokens (equal, allowed) had only one capped.
func TestBUG58BothTokenFieldsAreCapped(t *testing.T) {
	ch := chat(t, `,"max_tokens":50000,"max_completion_tokens":50000`)
	ch.CapTokens = 100
	b, perr := builtin(t, "openai").Translate(ch, "up/model")
	if perr != nil {
		t.Fatal(perr)
	}
	got := string(b.Bytes())
	if !strings.Contains(got, `"max_tokens":100`) || !strings.Contains(got, `"max_completion_tokens":100`) {
		t.Errorf("%s", got)
	}
}

// BUG-81: a clamp whose lower bound is above the budget's cap raised max_tokens past the reservation; the
// cap may only go down (BUG-54), so a rule never sends more than the worst case assumed.
func TestBUG81AClampNeverRaisesTheCap(t *testing.T) {
	for _, extra := range []string{``, `,"max_tokens":100000`, `,"max_completion_tokens":100000`} {
		for _, rules := range []string{
			`[{"member":"max_tokens","clamp":[16,4096]}]`,
			`[{"member":"max_completion_tokens","clamp":[16,4096]}]`,
			`[{"member":"max_tokens","set":50}]`,
		} {
			p, err := Parse([]byte(`{"id":"x","request":` + rules + `}`))
			if err != nil {
				t.Fatal(err)
			}
			ch := chat(t, extra)
			ch.CapTokens = 10
			b, perr := p.Translate(ch, "up/model")
			if perr != nil {
				t.Fatalf("%s %s: %v", rules, extra, perr)
			}
			got := string(b.Bytes())
			if !strings.Contains(got, `_tokens":10`) || strings.Contains(got, `_tokens":16`) || strings.Contains(got, `_tokens":50`) {
				t.Errorf("%s %s: %s (cap 10)", rules, extra, got)
			}
		}
	}
}

// forward_headers is the one door in the header whitelist (D-43): only x- names that cannot carry a credential.
func TestForwardHeaders(t *testing.T) {
	for name, want := range map[string]bool{
		"x-opencode-session": true, "X-Session-Id": true, "x-trace": true,
		"authorization": false, "cookie": false, "x-api-key": false, "x-auth-user": false, "x-access-token": false,
		"x-forwarded-for": false, "x-real-ip": false, "x-request-id": false, "x-secret-thing": false, "session": false,
		"x-bad name": false, "x-": true,
	} {
		if got := ForwardableHeader(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	for _, raw := range []string{`{"id":"p","forward_headers":["authorization"]}`, `{"id":"p","forward_headers":["x-api-key"]}`, `{"id":"p","forward_headers":["x-forwarded-for"]}`} {
		if _, err := Parse(json.RawMessage(raw)); err == nil {
			t.Errorf("%s accepted", raw)
		}
	}
	p, err := Parse(json.RawMessage(`"opencode-go"`))
	if err != nil || len(p.Forward) != 1 || p.Forward[0] != "x-opencode-session" {
		t.Fatalf("opencode-go: %+v %v", p, err)
	}
	q, err := Parse(json.RawMessage(`{"id":"mine","extends":"opencode-go","forward_headers":["x-other"]}`))
	if err != nil || strings.Join(q.Forward, ",") != "x-opencode-session,x-other" {
		t.Fatalf("extends: %+v %v", q, err)
	}
}

// BUG-89: Parse stopped after the first JSON value and ignored trailing data.
func TestBUG89ProfileRejectsTrailingData(t *testing.T) {
	for _, raw := range []string{`{"id":"p"}}`, `{"id":"p"}{"id":"q"}`, `{"id":"p"} junk`} {
		if _, err := Parse(json.RawMessage(raw)); err == nil {
			t.Errorf("Parse accepted trailing data: %s", raw)
		}
	}
}

// BUG-93: sameValue compared raw client JSON bytes against compacted r.When, so whitespace inside objects or
// arrays bypassed profile "when" rules.
func TestBUG93SameValueIgnoresWhitespace(t *testing.T) {
	p, err := Parse([]byte(`{"id":"x","request":[
		{"member":"thinking","when":{"type": "disabled"},"refuse":"no disabled"},
		{"member":"arr","when":[1, 2],"set":[3,4]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := translate(t, p, `,"thinking": { "type": "disabled" }`); perr == nil || perr.Status != 400 {
		t.Fatalf("whitespace inside object bypassed when rule: %v", perr)
	}
	got, perr := translate(t, p, `,"arr": [ 1 , 2 ]`)
	if perr != nil || !strings.Contains(got, "[3,4]") || strings.Contains(got, "[ 1") {
		t.Fatalf("whitespace inside array bypassed when rule: %s %v", got, perr)
	}
}
