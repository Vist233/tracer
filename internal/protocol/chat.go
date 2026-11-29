package protocol

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Vist233/tracer/internal/jsonscan"
)

// Span is a byte range [Start, End) in the body. The zero Span means "absent".
type Span struct{ Start, End int }

// Present reports whether the span was found.
func (s Span) Present() bool { return s.End > 0 }

// Chat is what the gateway knows about a chat completion request after one scan of the body.
// Values are read; positions are recorded so the body can be edited by splicing (rewrite.go).
// The body itself is never decoded or copied.
type Chat struct {
	Body []byte

	Model     string
	ModelSpan Span // the string value including its quotes

	Stream bool

	StreamOptions     Span // the object value, braces included
	StreamOptionsNull Span // the value when the client sent "stream_options": null
	StreamOptionsOpen int  // offset just after its '{'
	StreamOptionsKeys int  // number of members in stream_options
	IncludeUsage      bool // stream_options.include_usage
	IncludeUsageSpan  Span // its value

	MaxTokens    int64 // 0 when the client set no limit
	MaxTokensKey string
	CapTokens    int64 // set by budget: the output its worst case assumed; the translation sends at most this

	Logprobs bool // logprobs requested (non-stream with logprobs is refused, D-44)

	Messages int  // number of messages
	Opening  Span // the messages up to and including the first user message: what every later turn repeats
	Close    int  // offset of the body's closing '}'

	members []Member // every top-level member, in order
	inline  [12]Member
}

// Member is one top-level member of the body: the key with its quotes, and the value.
type Member struct {
	KeyStart, KeyEnd, ValStart, ValEnd int32
	decoded                            string // the key, when it was written with escapes
}

// Members returns the top-level members in order.
func (c *Chat) Members() []Member { return c.members }

// Key returns member i's key.
func (c *Chat) Key(i int) string {
	m := &c.members[i]
	if m.decoded != "" {
		return m.decoded
	}
	return string(c.Body[m.KeyStart+1 : m.KeyEnd-1])
}

// Value returns member i's value as written.
func (c *Chat) Value(i int) []byte { return c.Body[c.members[i].ValStart:c.members[i].ValEnd] }

// Find returns the index of the only member with this key; n is how many there are.
func (c *Chat) Find(key string) (index, n int) {
	for i := range c.members {
		m := &c.members[i]
		if m.decoded == key || m.decoded == "" && string(c.Body[m.KeyStart+1:m.KeyEnd-1]) == key {
			index = i
			n++
		}
	}
	return index, n
}

// openMember records a key before its value is scanned: an escaped key lives in a buffer that scanning
// the value reuses.
func (c *Chat) openMember(key []byte, keyStart, valStart int) Member {
	m := Member{KeyStart: int32(keyStart), ValStart: int32(valStart)}
	end := keyStart + 1 + len(key)
	if end < len(c.Body) && c.Body[end] == '"' && string(c.Body[keyStart+1:end]) == string(key) {
		m.KeyEnd = int32(end + 1)
		return m
	}
	m.decoded = string(key)
	_, e, _ := jsonscan.New(c.Body[keyStart:]).Skip()
	m.KeyEnd = int32(keyStart + e)
	return m
}

func (c *Chat) closeMember(m Member, valEnd int) {
	m.ValEnd = int32(valEnd)
	c.members = append(c.members, m)
}

// field bits for duplicate detection.
const (
	fModel = 1 << iota
	fStream
	fStreamOptions
	fMaxTokens
	fMaxCompletionTokens
	fN
	fMessages
)

var validRoles = map[string]bool{"system": true, "developer": true, "user": true, "assistant": true, "tool": true, "function": true}

// ParseChat validates the whole body in one pass and extracts the fields the gateway needs.
// Rules (D-42): JSON object; model a non-empty string; messages a non-empty array of objects with
// a known role and a string, array or null content (content may be absent only for assistant);
// stream a bool; stream_options an object; max_tokens / max_completion_tokens positive integers
// (equal if both are given); n absent or 1; no field the gateway reads may appear twice.
func ParseChat(body []byte) (*Chat, *Error) {
	c := &Chat{Body: body}
	c.members = c.inline[:0]
	s := jsonscan.New(body)
	if err := s.Object(); err != nil {
		return nil, invalidJSON(err)
	}
	var seen int
	var maxTokens, maxCompletion int64
	dup := func(bit int, name string) *Error {
		if seen&bit != 0 {
			return InvalidRequest("field "+name+" appears more than once", name)
		}
		seen |= bit
		return nil
	}
	for {
		key, ok, closePos, err := s.Key()
		if err != nil {
			return nil, invalidJSON(err)
		}
		if !ok {
			c.Close = closePos
			break
		}
		member := c.openMember(key, s.KeyStart(), s.Pos())
		if alias := caseAlias(string(key), "model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "n", "logprobs"); alias != "" {
			return nil, InvalidRequest("field must be spelled "+alias, alias)
		}
		var perr *Error
		// An optional field sent as null means "not set" (some SDKs send nulls for unset fields).
		// model and messages are required, so null stays an error for them; stream_options handles
		// null itself (it records the position so the usage rewrite replaces it in place).
		if k := string(key); k != "model" && k != "messages" && k != "stream_options" && s.Peek() == jsonscan.Null {
			if perr = dupNull(k, &seen); perr != nil {
				return nil, perr
			}
			_ = s.Null()
			c.closeMember(member, s.Pos())
			continue
		}
		switch string(key) {
		case "model":
			if perr = dup(fModel, "model"); perr == nil {
				perr = c.parseModel(s)
			}
		case "stream":
			if perr = dup(fStream, "stream"); perr == nil {
				if c.Stream, err = s.Bool(); err != nil {
					perr = typeErr(err, "stream", "a boolean")
				}
			}
		case "stream_options":
			if perr = dup(fStreamOptions, "stream_options"); perr == nil {
				perr = c.parseStreamOptions(s)
			}
		case "max_tokens":
			if perr = dup(fMaxTokens, "max_tokens"); perr == nil {
				maxTokens, perr = positiveInt(s, "max_tokens")
			}
		case "max_completion_tokens":
			if perr = dup(fMaxCompletionTokens, "max_completion_tokens"); perr == nil {
				maxCompletion, perr = positiveInt(s, "max_completion_tokens")
			}
		case "n":
			if perr = dup(fN, "n"); perr == nil {
				n, err := s.Int()
				if err != nil {
					perr = typeErr(err, "n", "an integer")
				} else if n != 1 {
					perr = InvalidRequest("only n = 1 is supported; send one request per answer", "n")
				}
			}
		case "logprobs":
			// Anything but false (null was handled above) counts as requested: Python upstreams
			// coerce "true", 1 and similar to true, so a narrower reading would be a parser
			// differential that bypasses the non-stream refusal (BUG-15).
			if s.Peek() == jsonscan.False {
				_, _ = s.Bool()
			} else {
				if _, _, err := s.Skip(); err != nil {
					return nil, invalidJSON(err)
				}
				c.Logprobs = true
			}
		case "messages":
			if perr = dup(fMessages, "messages"); perr == nil {
				perr = c.parseMessages(s)
			}
		default:
			if _, _, err := s.Skip(); err != nil {
				return nil, invalidJSON(err)
			}
		}
		if perr != nil {
			return nil, perr
		}
		c.closeMember(member, s.Pos())
	}
	if err := s.End(); err != nil {
		return nil, invalidJSON(err)
	}
	switch {
	case seen&fModel == 0:
		return nil, InvalidRequest("model is required", "model")
	case seen&fMessages == 0:
		return nil, InvalidRequest("messages is required", "messages")
	case maxTokens != 0 && maxCompletion != 0 && maxTokens != maxCompletion:
		return nil, InvalidRequest("max_tokens and max_completion_tokens differ; send one", "max_tokens")
	case maxCompletion != 0:
		c.MaxTokens, c.MaxTokensKey = maxCompletion, "max_completion_tokens"
	case maxTokens != 0:
		c.MaxTokens, c.MaxTokensKey = maxTokens, "max_tokens"
	}
	return c, nil
}

// dupNull applies the duplicate rule to a null-valued field the gateway reads.
func dupNull(key string, seen *int) *Error {
	bit := map[string]int{"stream": fStream, "max_tokens": fMaxTokens,
		"max_completion_tokens": fMaxCompletionTokens, "n": fN}[key]
	if bit == 0 {
		return nil
	}
	if *seen&bit != 0 {
		return InvalidRequest("field "+key+" appears more than once", key)
	}
	*seen |= bit
	return nil
}

// Reject spellings a case-insensitive upstream would treat as a field we read.
// Keep canonical names unchanged for case-sensitive upstreams and byte splicing.
func caseAlias(key string, names ...string) string {
	for _, name := range names {
		if key == name {
			return ""
		}
	}
	for _, name := range names {
		if strings.EqualFold(key, name) {
			return name
		}
	}
	return ""
}

func (c *Chat) parseModel(s *jsonscan.Scanner) *Error {
	a, b, escaped, err := s.Str()
	if err != nil {
		return typeErr(err, "model", "a string")
	}
	raw := c.Body[a:b]
	if escaped {
		dec, _ := jsonscan.Unescape(nil, raw)
		c.Model = string(dec)
	} else {
		c.Model = string(raw)
	}
	if c.Model == "" {
		return InvalidRequest("model must not be empty", "model")
	}
	c.ModelSpan = Span{a - 1, b + 1} // quotes included
	return nil
}

func (c *Chat) parseStreamOptions(s *jsonscan.Scanner) *Error {
	if s.Peek() == jsonscan.Null {
		at := s.Pos()
		_ = s.Null()
		c.StreamOptionsNull = Span{at, s.Pos()}
		return nil
	}
	start := s.Pos()
	if err := s.Object(); err != nil {
		return typeErr(err, "stream_options", "an object")
	}
	c.StreamOptionsOpen = start + 1
	seenUsage := false
	for {
		key, ok, closePos, err := s.Key()
		if err != nil {
			return invalidJSON(err)
		}
		if !ok {
			c.StreamOptions = Span{start, closePos + 1}
			return nil
		}
		c.StreamOptionsKeys++
		if alias := caseAlias(string(key), "include_usage"); alias != "" {
			return InvalidRequest("field must be spelled "+alias, "stream_options."+alias)
		}
		if string(key) == "include_usage" {
			if seenUsage {
				return InvalidRequest("field stream_options.include_usage appears more than once", "stream_options.include_usage")
			}
			seenUsage = true
			vs := s.Pos()
			if c.IncludeUsage, err = s.Bool(); err != nil {
				return typeErr(err, "stream_options.include_usage", "a boolean")
			}
			c.IncludeUsageSpan = Span{vs, s.Pos()}
			continue
		}
		if _, _, err := s.Skip(); err != nil {
			return invalidJSON(err)
		}
	}
}

// parseMessages checks the structure of every message without decoding any content text.
func (c *Chat) parseMessages(s *jsonscan.Scanner) *Error {
	if err := s.Array(); err != nil {
		return typeErr(err, "messages", "an array")
	}
	open := s.Pos()
	for {
		more, err := s.Elem()
		if err != nil {
			return invalidJSON(err)
		}
		if !more {
			break
		}
		param := msgParam(c.Messages) // built only when an error needs it
		if err := s.Object(); err != nil {
			return typeErr(err, param.String(), "an object")
		}
		var role string
		hasRole, hasContent := false, false
		for {
			key, ok, _, err := s.Key()
			if err != nil {
				return invalidJSON(err)
			}
			if !ok {
				break
			}
			if alias := caseAlias(string(key), "role", "content"); alias != "" {
				return InvalidRequest("field must be spelled "+alias, param.String()+"."+alias)
			}
			switch string(key) {
			case "role":
				if hasRole {
					return InvalidRequest("field role appears more than once", param.String()+".role")
				}
				hasRole = true
				a, b, _, err := s.Str()
				if err != nil {
					return typeErr(err, param.String()+".role", "a string")
				}
				role = string(c.Body[a:b])
			case "content":
				if hasContent {
					return InvalidRequest("field content appears more than once", param.String()+".content")
				}
				hasContent = true
				switch s.Peek() {
				case jsonscan.String, jsonscan.ArrayKind, jsonscan.Null:
				default:
					return InvalidRequest("content must be a string, an array or null", param.String()+".content")
				}
				if _, _, err := s.Skip(); err != nil {
					return invalidJSON(err)
				}
			default:
				if _, _, err := s.Skip(); err != nil {
					return invalidJSON(err)
				}
			}
		}
		if !hasRole || !validRoles[role] {
			return InvalidRequest("role must be one of system, developer, user, assistant, tool", param.String()+".role")
		}
		if !hasContent && role != "assistant" {
			return InvalidRequest("content is required", param.String()+".content")
		}
		if role == "user" && !c.Opening.Present() {
			c.Opening = Span{open, s.Pos()}
		}
		c.Messages++
	}
	if c.Messages == 0 {
		return InvalidRequest("messages must not be empty", "messages")
	}
	return nil
}

// lazyParam formats "messages[i]" only when used, so the success path allocates nothing per message.
type lazyParam int

func msgParam(i int) lazyParam { return lazyParam(i) }

func (p lazyParam) String() string { return fmt.Sprintf("messages[%d]", int(p)) }

func positiveInt(s *jsonscan.Scanner, name string) (int64, *Error) {
	v, err := s.Int()
	if err != nil {
		return 0, typeErr(err, name, "an integer")
	}
	if v <= 0 {
		return 0, InvalidRequest(name+" must be positive", name)
	}
	return v, nil
}

// typeErr distinguishes "valid JSON, wrong type" (names the field) from broken JSON.
func typeErr(err error, param, want string) *Error {
	var se *jsonscan.SyntaxError
	if errors.As(err, &se) && (se.Msg == "expected "+want || isTypeMsg(se.Msg)) {
		return InvalidRequest(param+" must be "+want, param)
	}
	return invalidJSON(err)
}

func isTypeMsg(m string) bool {
	switch m {
	case "expected a string", "expected true or false", "expected an object", "expected an array",
		"expected a number", "expected an integer", "integer out of range":
		return true
	}
	return false
}

func invalidJSON(err error) *Error {
	if errors.Is(err, jsonscan.ErrTooDeep) {
		return InvalidRequest("request body is nested too deeply", "")
	}
	return InvalidRequest("request body is not valid JSON: "+err.Error(), "")
}
