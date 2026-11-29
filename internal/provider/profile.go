package provider

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/Vist233/tracer/internal/jsonscan"
	"github.com/Vist233/tracer/internal/protocol"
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
	// Forward names client request headers this channel needs and that are passed on as received (for example
	// OpenCode Go's per-conversation x-opencode-session). Everything else stays a whitelist (D-43): a name must
	// start with "x-" and must not look like a credential or a proxy's header (see ForwardableHeader).
	Forward []string `json:"forward_headers,omitempty"`
	// SessionHeader names a header the gateway sets itself on this channel's requests: one stable value per account
	// and conversation (D-73), for providers that route and cache by a conversation id (OpenCode Go's
	// x-opencode-session). The client's own value is never sent. "" = none, and no work.
	SessionHeader string `json:"session_header,omitempty"`
}

// ForwardableHeader reports whether a client header may be named in forward_headers: "x-" names only, never
// one that could carry a credential or that the gateway or a proxy sets itself.
func ForwardableHeader(name string) bool {
	n := strings.ToLower(name)
	if !strings.HasPrefix(n, "x-") || len(n) > 64 || n == "x-request-id" || n == "x-real-ip" || strings.HasPrefix(n, "x-forwarded-") {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	for _, bad := range []string{"key", "token", "auth", "secret", "cookie", "password", "credential", "signature"} {
		if strings.Contains(n, bad) {
			return false
		}
	}
	return true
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
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("profile: unexpected data after profile object")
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
	for _, h := range p.Forward {
		if !ForwardableHeader(h) {
			return nil, fmt.Errorf("profile %s: forward_headers: %q may not be forwarded (an x- name that cannot carry a credential)", p.ID, h)
		}
	}
	if p.SessionHeader != "" && !ForwardableHeader(p.SessionHeader) {
		return nil, fmt.Errorf("profile %s: session_header: %q is not allowed (an x- name that cannot carry a credential)", p.ID, p.SessionHeader)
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
		p.Request = mergeRules(bp.Request, p.Request)
		p.Errors = append(p.Errors, bp.Errors...)
		p.Forward = mergeHeaders(bp.Forward, p.Forward)
		if p.SessionHeader == "" {
			p.SessionHeader = bp.SessionHeader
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

// mergeRules inherits base request rules while dropping any base rule overridden by a child rule on the same
// member (OP-2 / BUG-98): child defaults replace base defaults, child rules supersede an unconditional base
// refuse or unconditional transform, and child conditional rules supersede matching base "when" rules.
func mergeRules(base, child []Rule) []Rule {
	out := make([]Rule, 0, len(base)+len(child))
	for _, b := range base {
		if !ruleOverridden(b, child) {
			out = append(out, b)
		}
	}
	return append(out, child...)
}

func ruleOverridden(b Rule, child []Rule) bool {
	for _, c := range child {
		if c.Member != b.Member {
			continue
		}
		unconditional := c.When == nil && c.Default == nil
		switch {
		case b.Refuse != "" && b.When == nil:
			return true
		case b.Default != nil:
			if c.Default != nil || (c.When == nil && (c.Drop || c.Refuse != "" || c.Rename != "")) {
				return true
			}
		case b.When != nil:
			if unconditional || (c.When != nil && bytes.Equal(c.When, b.When)) {
				return true
			}
		default:
			if unconditional {
				return true
			}
		}
	}
	return false
}

func mergeHeaders(base, child []string) []string {
	out := make([]string, 0, len(base)+len(child))
	add := func(h string) {
		for _, prev := range out {
			if strings.EqualFold(prev, h) {
				return
			}
		}
		out = append(out, h)
	}
	for _, h := range base {
		add(h)
	}
	for _, h := range child {
		add(h)
	}
	return out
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
	caps := tokenCaps(c)
	for i := range p.Request {
		r := &p.Request[i]
		if k := capOf(caps, r.Member); k != nil { // the cap passes through the member's rules (BUG-57)
			if perr := r.applyToCap(c, k); perr != nil {
				return protocol.Pieces{}, perr
			}
			continue
		}
		if perr := r.apply(c, e); perr != nil {
			return protocol.Pieces{}, perr
		}
	}
	for _, k := range caps {
		v := strconv.AppendInt(nil, k.value, 10)
		switch {
		case k.drop && k.index >= 0:
			e.Drop(k.index)
		case k.drop:
		case k.index >= 0:
			e.Set(k.index, v)
			if k.name != k.key {
				e.Rename(k.index, k.name)
			}
		default:
			e.Add(k.name, v)
		}
	}
	return e.Build(), nil
}

// tokenCap is the budget's output cap on one member: the bound its worst case assumed (BUG-54). Every token
// field the client sent gets it (BUG-58); with none, max_tokens is added.
type tokenCap struct {
	key, name string // the member, and its name after a rename rule
	index     int    // -1: added
	value     int64
	drop      bool
}

func tokenCaps(c *protocol.Chat) []*tokenCap {
	if c.CapTokens <= 0 || (c.MaxTokens > 0 && c.MaxTokens <= c.CapTokens) {
		return nil
	}
	var caps []*tokenCap
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		if i, n := c.Find(key); n == 1 {
			caps = append(caps, &tokenCap{key: key, name: key, index: i, value: c.CapTokens})
		}
	}
	if len(caps) == 0 {
		caps = append(caps, &tokenCap{key: "max_tokens", name: "max_tokens", index: -1, value: c.CapTokens})
	}
	return caps
}

func capOf(caps []*tokenCap, member string) *tokenCap {
	for _, k := range caps {
		if k.key == member {
			return k
		}
	}
	return nil
}

// applyToCap applies a rule to a capped member: a clamp or a numeric set can only lower it further, a rename
// renames it, a drop drops it (the provider does not take the field), a default changes nothing (it is set), a
// refusal refuses what the client sent.
func (r *Rule) applyToCap(c *protocol.Chat, k *tokenCap) *protocol.Error {
	if r.When != nil && (k.index < 0 || !sameValue(c.Value(k.index), r.When)) {
		return nil
	}
	switch {
	case r.Refuse != "":
		if k.index >= 0 {
			return protocol.InvalidRequest(r.Member+" is not supported: "+r.Refuse, r.Member)
		}
	case r.Set != nil:
		if x, err := strconv.ParseInt(string(r.Set), 10, 64); err == nil {
			k.value = min(k.value, x)
		}
	case r.Rename != "":
		if _, dup := c.Find(r.Rename); dup > 0 {
			return protocol.InvalidRequest(r.Member+" and "+r.Rename+" mean the same; send one", r.Member)
		}
		k.name = r.Rename
	case r.Clamp != nil:
		k.value = min(k.value, r.Clamp[1]) // never above the cap: the worst case assumed it (BUG-81)
	case r.Drop:
		k.drop = true
	}
	return nil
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
// spelling cannot walk around a rule; objects and arrays are compacted so whitespace cannot either (BUG-93).
func sameValue(v, want []byte) bool {
	if len(v) > 1 && v[0] == '"' && len(want) > 1 && want[0] == '"' && (bytes.IndexByte(v, '\\') >= 0 || bytes.IndexByte(want, '\\') >= 0) {
		d, err := jsonscan.Unescape(nil, v[1:len(v)-1])
		w, err2 := jsonscan.Unescape(nil, want[1:len(want)-1])
		return err == nil && err2 == nil && bytes.Equal(d, w)
	}
	if bytes.Equal(v, want) {
		return true
	}
	if len(v) > 0 && (v[0] == '{' || v[0] == '[') {
		var b bytes.Buffer
		if json.Compact(&b, v) == nil {
			return bytes.Equal(b.Bytes(), want)
		}
	}
	return false
}
