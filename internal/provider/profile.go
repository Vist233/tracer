package provider

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"llmgateway/internal/jsonscan"
	"llmgateway/internal/protocol"
)

// Profile is how one kind of channel differs from the OpenAI chat format, as data: request rules and the
// meaning of its errors. The empty profile is plain OpenAI chat.
//
// What is not in a profile passes unchanged: a parameter the gateway does not know is the provider's to
// accept or refuse. Only spellings measured to be silently ignored are refused here (D-52).
type Profile struct {
	ID      string      `json:"id"`
	Extends string      `json:"extends,omitempty"` // a built-in profile whose rules come first
	Request []Rule      `json:"request,omitempty"`
	Errors  []ErrorRule `json:"errors,omitempty"`
	// Salt is where an account's cache salt goes, so accounts cannot probe each other's prompt cache (P4-9):
	// "message" puts a first system message with it (providers that ignore user ids, such as Command Code),
	// "member:<name>" adds that member (cache_salt on vLLM, user elsewhere); empty: no salt.
	Salt string `json:"salt,omitempty"`
}

// Rule is one change of one top-level member. Exactly one action.
type Rule struct {
	Member  string          `json:"member"`
	When    json.RawMessage `json:"when,omitempty"`    // only if the value equals this
	Set     json.RawMessage `json:"set,omitempty"`     // replace the value
	Rename  string          `json:"rename,omitempty"`  // replace the key
	Clamp   *[2]int64       `json:"clamp,omitempty"`   // bound an integer
	Drop    bool            `json:"drop,omitempty"`    // remove it
	Default json.RawMessage `json:"default,omitempty"` // add it when absent or null
	Refuse  string          `json:"refuse,omitempty"`  // 400 with this message
}

// ErrorRule gives a failure a meaning; the first match wins.
type ErrorRule struct {
	Status   int    `json:"status"`
	Field    string `json:"field,omitempty"` // code, type or message of the error object
	Equals   string `json:"equals,omitempty"`
	Contains string `json:"contains,omitempty"` // plain substring, never a pattern
	Kind     string `json:"kind"`
	Scope    string `json:"scope,omitempty"`

	kind  Kind
	scope Scope
}

// reserved members are the gateway's own business.
var reserved = map[string]bool{"model": true, "messages": true, "stream": true, "stream_options": true, "n": true}

//go:embed profiles/*.json
var files embed.FS

// Builtin returns a profile shipped with the gateway.
func Builtin(name string) (*Profile, error) {
	b, err := files.ReadFile("profiles/" + name + ".json")
	if err != nil || strings.ContainsAny(name, "/.") {
		return nil, fmt.Errorf("no built-in profile %q", name)
	}
	return parse(b, 0)
}

// Parse reads a profile from the configuration: the name of a built-in one, or a profile object.
func Parse(raw json.RawMessage) (*Profile, error) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return Builtin(name)
	}
	return parse(raw, 0)
}

func parse(b []byte, depth int) (*Profile, error) {
	var p Profile
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, fmt.Errorf("profile: %w", err)
	}
	if p.ID == "" {
		return nil, fmt.Errorf("profile: id is required")
	}
	for i := range p.Request {
		if err := p.Request[i].check(); err != nil {
			return nil, fmt.Errorf("profile %s: request[%d]: %w", p.ID, i, err)
		}
	}
	for i := range p.Errors {
		if err := p.Errors[i].check(); err != nil {
			return nil, fmt.Errorf("profile %s: errors[%d]: %w", p.ID, i, err)
		}
	}
	if p.Salt != "" && p.Salt != "message" && !(strings.HasPrefix(p.Salt, "member:") && len(p.Salt) > len("member:")) {
		return nil, fmt.Errorf("profile %s: salt must be \"message\" or \"member:<name>\", got %q", p.ID, p.Salt)
	}
	if p.Extends != "" {
		if depth > 0 {
			return nil, fmt.Errorf("profile %s: extends one level only", p.ID)
		}
		base, err := files.ReadFile("profiles/" + p.Extends + ".json")
		if err != nil || strings.ContainsAny(p.Extends, "/.") {
			return nil, fmt.Errorf("profile %s: no built-in profile %q", p.ID, p.Extends)
		}
		bp, err := parse(base, depth+1)
		if err != nil {
			return nil, err
		}
		p.Request = append(bp.Request, p.Request...)
		p.Errors = append(bp.Errors, p.Errors...)
		if p.Salt == "" {
			p.Salt = bp.Salt
		}
	}
	// A bad rule must fail here, not on a client's request: run one request through it.
	c, perr := protocol.ParseChat([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`))
	if perr != nil {
		return nil, perr
	}
	body, perr := p.Translate(c, "m2")
	if perr != nil {
		return nil, fmt.Errorf("profile %s refuses a plain request: %s", p.ID, perr.Message)
	}
	if !json.Valid(body.Bytes()) {
		return nil, fmt.Errorf("profile %s produces invalid JSON", p.ID)
	}
	return &p, nil
}

func (r *Rule) check() error {
	if r.Member == "" || strings.ContainsAny(r.Member, "\"\\") || reserved[r.Member] {
		return fmt.Errorf("member %q is missing or belongs to the gateway", r.Member)
	}
	n := 0
	for _, set := range []bool{r.Set != nil, r.Rename != "", r.Clamp != nil, r.Drop, r.Default != nil, r.Refuse != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("%s: want exactly one of set, rename, clamp, drop, default, refuse", r.Member)
	}
	if reserved[r.Rename] || strings.ContainsAny(r.Rename, "\"\\") {
		return fmt.Errorf("%s: cannot rename to %q", r.Member, r.Rename)
	}
	if r.Default != nil && r.When != nil {
		return fmt.Errorf("%s: default has no when", r.Member)
	}
	if r.Clamp != nil && r.Clamp[0] > r.Clamp[1] {
		return fmt.Errorf("%s: clamp %v", r.Member, *r.Clamp)
	}
	for _, raw := range []*json.RawMessage{&r.When, &r.Set, &r.Default} {
		if *raw != nil {
			var b bytes.Buffer
			if err := json.Compact(&b, *raw); err != nil {
				return err
			}
			*raw = b.Bytes()
		}
	}
	return nil
}

func (r *ErrorRule) check() error {
	var ok bool
	if r.kind, ok = parseKind(r.Kind); !ok || r.kind == OK || r.kind == Cut {
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	switch r.Scope {
	case "":
	case "model":
		r.scope = ScopeModel
	case "channel":
		r.scope = ScopeChannel
	default:
		return fmt.Errorf("unknown scope %q", r.Scope)
	}
	if r.kind.Retryable() && r.scope == ScopeNone {
		return fmt.Errorf("kind %s needs a scope", r.Kind)
	}
	switch r.Field {
	case "", "code", "type", "message":
	default:
		return fmt.Errorf("unknown field %q", r.Field)
	}
	if r.Status == 0 {
		return fmt.Errorf("status is required")
	}
	return nil
}

func (r *ErrorRule) matches(status int, e apiError, body []byte) bool {
	if status != r.Status {
		return false
	}
	v := string(body)
	switch r.Field {
	case "code":
		v = e.code
	case "type":
		v = e.typ
	case "message":
		v = e.message
	}
	return (r.Equals == "" || v == r.Equals) && (r.Contains == "" || strings.Contains(v, r.Contains))
}

// Translate builds the body for this channel: the model renamed, usage forced for streams, and the
// profile's rules. The received body is not copied.
func (p *Profile) Translate(c *protocol.Chat, model string) (protocol.Pieces, *protocol.Error) {
	e := c.Edit()
	e.Rewrite(protocol.Rewrite{Model: model, IncludeUsage: true})
	if c.Salt != "" && p.Salt != "" { // first in the prompt, where no client can put anything before it (D-62)
		if name, ok := strings.CutPrefix(p.Salt, "member:"); ok {
			if i, n := c.Find(name); n == 1 {
				e.Set(i, strconv.AppendQuote(nil, c.Salt))
			} else {
				e.Add(name, strconv.AppendQuote(nil, c.Salt))
			}
		} else {
			e.PrependMessage([]byte(`{"role":"system","content":` + strconv.Quote("["+c.Salt+"]") + `}`))
		}
	}
	if c.CapTokens > 0 && (c.MaxTokens == 0 || c.MaxTokens > c.CapTokens) { // the budget's worst case holds (BUG-54)
		v := strconv.AppendInt(nil, c.CapTokens, 10)
		if i, n := c.Find(c.MaxTokensKey); c.MaxTokens > 0 && n == 1 {
			e.Set(i, v)
		} else {
			e.Add("max_tokens", v)
		}
	}
	for i := range p.Request {
		if perr := p.Request[i].apply(c, e); perr != nil {
			return protocol.Pieces{}, perr
		}
	}
	return e.Build(), nil
}

func (r *Rule) apply(c *protocol.Chat, e *protocol.Editor) *protocol.Error {
	i, n := c.Find(r.Member)
	switch {
	case n > 1:
		// The provider may read the other occurrence than the one a rule changes.
		return protocol.InvalidRequest("field "+r.Member+" appears more than once", r.Member)
	case n == 0 || string(c.Value(i)) == "null":
		if r.Drop && n == 1 && r.When == nil {
			e.Drop(i)
		}
		if r.Default != nil {
			if n == 0 {
				e.Add(r.Member, r.Default)
			} else {
				e.Set(i, r.Default)
			}
		}
		return nil
	}
	v := c.Value(i)
	if r.When != nil && !sameValue(v, r.When) {
		return nil
	}
	switch {
	case r.Refuse != "":
		return protocol.InvalidRequest(r.Member+" is not supported: "+r.Refuse, r.Member)
	case r.Set != nil:
		e.Set(i, r.Set)
	case r.Rename != "":
		if _, dup := c.Find(r.Rename); dup > 0 {
			return protocol.InvalidRequest(r.Member+" and "+r.Rename+" mean the same; send one", r.Member)
		}
		e.Rename(i, r.Rename)
	case r.Clamp != nil:
		if x, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			if y := min(max(x, r.Clamp[0]), r.Clamp[1]); y != x {
				e.Set(i, strconv.AppendInt(nil, y, 10))
			}
		}
	case r.Drop:
		e.Drop(i)
	}
	return nil
}

// sameValue compares a value as written with a compact one. Strings are compared decoded, so an escaped
// spelling cannot walk around a rule.
func sameValue(v, want []byte) bool {
	if len(v) > 1 && v[0] == '"' && len(want) > 1 && want[0] == '"' && bytes.IndexByte(v, '\\') >= 0 {
		d, err := jsonscan.Unescape(nil, v[1:len(v)-1])
		w, err2 := jsonscan.Unescape(nil, want[1:len(want)-1])
		return err == nil && err2 == nil && bytes.Equal(d, w)
	}
	return bytes.Equal(v, want)
}
