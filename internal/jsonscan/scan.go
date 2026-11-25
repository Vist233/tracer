// Package jsonscan is a single-pass, validating, non-decoding JSON scanner.
//
// Why it exists (first principles, D-42): the gateway forwards the client's bytes unchanged and
// needs only a handful of facts from them. Decoding the body into Go values costs time and a
// second copy of the body; skipping values without checking them would forward garbage and open
// parser-differential holes. This scanner walks the bytes exactly once, checks the full JSON
// grammar as it goes, and lets the caller stop at the members it cares about to read a value or
// record its position. Everything else is validated and skipped without copying.
//
// Hides: JSON grammar, whitespace, escapes (including escaped key names, which are unescaped
// before the caller sees them), nesting limits.
//
// Usage: pull style. The caller drives the walk with Object/Array, Key, and one of the value
// methods (Str, Bool, Int, Null, Skip) per value. Positions are byte offsets into the input.
// A Scanner is not safe for concurrent use; it allocates nothing except when a key contains an
// escape (rare), which reuses an internal buffer.
package jsonscan

import (
	"errors"
	"fmt"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxDepth bounds nesting so hostile input cannot exhaust the stack.
const MaxDepth = 128

// Kind is the type of the next value.
type Kind uint8

const (
	Invalid Kind = iota
	String
	Number
	ObjectKind
	ArrayKind
	True
	False
	Null
)

var kindNames = [...]string{"invalid", "string", "number", "object", "array", "true", "false", "null"}

func (k Kind) String() string { return kindNames[k] }

// SyntaxError reports where the input stopped being JSON.
type SyntaxError struct {
	Offset int
	Msg    string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("invalid JSON at byte %d: %s", e.Offset, e.Msg)
}

// ErrTooDeep is returned when nesting exceeds MaxDepth.
var ErrTooDeep = errors.New("JSON nested too deeply")

// Scanner walks one JSON document.
type Scanner struct {
	data   []byte
	pos    int
	depth  int
	keyBuf []byte
	keyAt  int // see KeyStart
}

// New returns a scanner over data.
func New(data []byte) *Scanner { return &Scanner{data: data} }

// Reset reuses the scanner for new data.
func (s *Scanner) Reset(data []byte) { s.data, s.pos, s.depth = data, 0, 0 }

// Bytes returns data[a:b] (for spans returned by Str, Number and Skip).
func (s *Scanner) Bytes(a, b int) []byte { return s.data[a:b] }

// Pos is the current byte offset.
func (s *Scanner) Pos() int { return s.pos }

func (s *Scanner) fail(msg string) error { return &SyntaxError{Offset: s.pos, Msg: msg} }

// mismatch reports a value of the wrong type, or broken JSON when there is no value at all, so
// callers can tell "valid JSON, wrong type" (a field error) from "not JSON".
func (s *Scanner) mismatch(want string) error {
	if s.Peek() == Invalid {
		return s.fail("expected a value")
	}
	return s.fail(want)
}

func (s *Scanner) ws() {
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return
		}
	}
}

// Peek skips whitespace and returns the kind of the next value without consuming it.
func (s *Scanner) Peek() Kind {
	s.ws()
	if s.pos >= len(s.data) {
		return Invalid
	}
	switch c := s.data[s.pos]; {
	case c == '"':
		return String
	case c == '{':
		return ObjectKind
	case c == '[':
		return ArrayKind
	case c == 't':
		return True
	case c == 'f':
		return False
	case c == 'n':
		return Null
	case c == '-' || (c >= '0' && c <= '9'):
		return Number
	default:
		return Invalid
	}
}

// Object consumes '{'. Then call Key until it returns ok == false.
func (s *Scanner) Object() error {
	if s.Peek() != ObjectKind {
		return s.mismatch("expected an object")
	}
	return s.open()
}

// Array consumes '['. Then call Elem until it returns false.
func (s *Scanner) Array() error {
	if s.Peek() != ArrayKind {
		return s.mismatch("expected an array")
	}
	return s.open()
}

func (s *Scanner) open() error {
	if s.depth++; s.depth > MaxDepth {
		return ErrTooDeep
	}
	s.pos++
	s.ws()
	return nil
}

// Key reads the next member's key and the ':' after it. ok is false at the closing '}', which is
// consumed; then closePos is its offset. The returned key is valid until the next call and is
// already unescaped.
func (s *Scanner) Key() (key []byte, ok bool, closePos int, err error) {
	s.ws()
	if s.pos >= len(s.data) {
		return nil, false, 0, s.fail("unterminated object")
	}
	c := s.data[s.pos]
	if c == '}' {
		closePos = s.pos
		s.pos++
		s.depth--
		return nil, false, closePos, nil
	}
	if c == ',' {
		if s.pos == 0 || !s.afterValue() {
			return nil, false, 0, s.fail("unexpected ','")
		}
		s.pos++
		s.ws()
		if s.pos >= len(s.data) || s.data[s.pos] != '"' {
			return nil, false, 0, s.fail("expected a key after ','")
		}
	} else if c != '"' {
		return nil, false, 0, s.fail("expected a key or '}'")
	} else if s.afterValue() {
		return nil, false, 0, s.fail("missing ',' between members")
	}
	start := s.pos
	s.keyAt = start
	escaped, err := s.str()
	if err != nil {
		return nil, false, 0, err
	}
	key = s.data[start+1 : s.pos-1]
	if escaped {
		if key, err = s.unescapeKey(key); err != nil {
			return nil, false, 0, err
		}
	}
	s.ws()
	if s.pos >= len(s.data) || s.data[s.pos] != ':' {
		return nil, false, 0, s.fail("expected ':' after key")
	}
	s.pos++
	s.ws()
	return key, true, 0, nil
}

// KeyStart is the offset of the opening quote of the key Key returned last.
func (s *Scanner) KeyStart() int { return s.keyAt }

// Elem prepares the next array element. It returns false at the closing ']', which is consumed.
func (s *Scanner) Elem() (bool, error) {
	s.ws()
	if s.pos >= len(s.data) {
		return false, s.fail("unterminated array")
	}
	switch s.data[s.pos] {
	case ']':
		s.pos++
		s.depth--
		return false, nil
	case ',':
		if !s.afterValue() {
			return false, s.fail("unexpected ','")
		}
		s.pos++
		s.ws()
		if s.pos < len(s.data) && s.data[s.pos] == ']' {
			return false, s.fail("trailing ',' before ']'")
		}
		return true, nil
	default:
		if s.afterValue() {
			return false, s.fail("missing ',' between elements")
		}
		return true, nil
	}
}

// afterValue reports whether the previous non-space byte ends a value (so a separator is due).
func (s *Scanner) afterValue() bool {
	i := s.pos - 1
	for i >= 0 && (s.data[i] == ' ' || s.data[i] == '\t' || s.data[i] == '\n' || s.data[i] == '\r') {
		i--
	}
	if i < 0 {
		return false
	}
	switch s.data[i] {
	case '{', '[', ',', ':':
		return false
	}
	return true
}

// Str reads a string value and returns its raw content span (without the quotes, escapes not
// decoded) and whether it contains escapes.
func (s *Scanner) Str() (start, end int, escaped bool, err error) {
	if s.Peek() != String {
		return 0, 0, false, s.mismatch("expected a string")
	}
	start = s.pos
	if escaped, err = s.str(); err != nil {
		return 0, 0, false, err // an empty range: slicing with it can never go out of bounds (BUG-20)
	}
	return start + 1, s.pos - 1, escaped, nil
}

// str consumes a string starting at '"'.
func (s *Scanner) str() (escaped bool, err error) {
	d := s.data
	i := s.pos + 1
	for i < len(d) {
		c := d[i]
		switch {
		case c == '"':
			s.pos = i + 1
			return escaped, nil
		case c == '\\':
			escaped = true
			if i+1 >= len(d) {
				s.pos = i
				return false, s.fail("unterminated escape")
			}
			switch d[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+5 >= len(d) || !isHex(d[i+2]) || !isHex(d[i+3]) || !isHex(d[i+4]) || !isHex(d[i+5]) {
					s.pos = i
					return false, s.fail("bad \\u escape")
				}
				i += 6
			default:
				s.pos = i
				return false, s.fail("bad escape")
			}
		case c < 0x20:
			s.pos = i
			return false, s.fail("control character in string")
		default:
			i++
		}
	}
	s.pos = i
	return false, s.fail("unterminated string")
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// unescapeKey decodes escapes in an already validated key into the reused buffer.
func (s *Scanner) unescapeKey(raw []byte) ([]byte, error) {
	out, err := Unescape(s.keyBuf[:0], raw)
	s.keyBuf = out
	return out, err
}

// Unescape appends the decoded form of a raw string body (between the quotes) to dst. Malformed
// escapes return an error, never a panic.
// Invalid surrogates become U+FFFD, as encoding/json does.
func Unescape(dst, raw []byte) ([]byte, error) {
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' {
			dst = append(dst, c)
			continue
		}
		i++
		if i >= len(raw) {
			return dst, errors.New("unterminated escape")
		}
		switch raw[i] {
		case '"', '\\', '/':
			dst = append(dst, raw[i])
		case 'b':
			dst = append(dst, '\b')
		case 'f':
			dst = append(dst, '\f')
		case 'n':
			dst = append(dst, '\n')
		case 'r':
			dst = append(dst, '\r')
		case 't':
			dst = append(dst, '\t')
		case 'u':
			if i+4 >= len(raw) || !isHex(raw[i+1]) || !isHex(raw[i+2]) || !isHex(raw[i+3]) || !isHex(raw[i+4]) {
				return dst, errors.New("bad \\u escape")
			}
			r := hex4(raw[i+1 : i+5])
			i += 4
			if utf16.IsSurrogate(r) {
				if i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' && isHex(raw[i+3]) && isHex(raw[i+4]) && isHex(raw[i+5]) && isHex(raw[i+6]) {
					if r2 := hex4(raw[i+3 : i+7]); utf16.DecodeRune(r, r2) != utf8.RuneError {
						r = utf16.DecodeRune(r, r2)
						i += 6
					} else {
						r = utf8.RuneError
					}
				} else {
					r = utf8.RuneError
				}
			}
			dst = utf8.AppendRune(dst, r)
		default:
			return dst, errors.New("bad escape")
		}
	}
	return dst, nil
}

func hex4(b []byte) rune {
	var r rune
	for _, c := range b[:4] {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c - 'a' + 10)
		default:
			r |= rune(c - 'A' + 10)
		}
	}
	return r
}

// Bool reads true or false.
func (s *Scanner) Bool() (bool, error) {
	switch s.Peek() {
	case True:
		return true, s.lit("true")
	case False:
		return false, s.lit("false")
	}
	return false, s.mismatch("expected true or false")
}

// Null reads null.
func (s *Scanner) Null() error {
	if s.Peek() != Null {
		return s.mismatch("expected null")
	}
	return s.lit("null")
}

func (s *Scanner) lit(word string) error {
	if len(s.data)-s.pos < len(word) || string(s.data[s.pos:s.pos+len(word)]) != word {
		return s.fail("bad literal")
	}
	s.pos += len(word)
	return nil
}

// Number reads a number and returns its span.
func (s *Scanner) Number() (start, end int, err error) {
	if s.Peek() != Number {
		return 0, 0, s.mismatch("expected a number")
	}
	d := s.data
	start = s.pos
	i := s.pos
	if d[i] == '-' {
		i++
	}
	switch {
	case i < len(d) && d[i] == '0':
		i++
	case i < len(d) && d[i] >= '1' && d[i] <= '9':
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	default:
		s.pos = i
		return 0, 0, s.fail("bad number")
	}
	if i < len(d) && d[i] == '.' {
		i++
		j := i
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
		if i == j {
			s.pos = i
			return 0, 0, s.fail("bad fraction")
		}
	}
	if i < len(d) && (d[i] == 'e' || d[i] == 'E') {
		i++
		if i < len(d) && (d[i] == '+' || d[i] == '-') {
			i++
		}
		j := i
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
		if i == j {
			s.pos = i
			return 0, 0, s.fail("bad exponent")
		}
	}
	s.pos = i
	return start, i, nil
}

// Int reads a number that must be an integer within int64 (no fraction, no exponent).
func (s *Scanner) Int() (int64, error) {
	start, end, err := s.Number()
	if err != nil {
		return 0, err
	}
	b := s.data[start:end]
	neg := b[0] == '-'
	if neg {
		b = b[1:]
	}
	var v int64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, &SyntaxError{Offset: start, Msg: "expected an integer"}
		}
		if v > (1<<63-1-int64(c-'0'))/10 {
			return 0, &SyntaxError{Offset: start, Msg: "integer out of range"}
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		v = -v
	}
	return v, nil
}

// Skip validates and consumes one value of any kind and returns its span.
func (s *Scanner) Skip() (start, end int, err error) {
	k := s.Peek()
	start = s.pos
	switch k {
	case String:
		_, err = s.str()
	case Number:
		_, _, err = s.Number()
	case True:
		err = s.lit("true")
	case False:
		err = s.lit("false")
	case Null:
		err = s.lit("null")
	case ObjectKind:
		if err = s.Object(); err != nil {
			return
		}
		for {
			var ok bool
			if _, ok, _, err = s.Key(); err != nil || !ok {
				break
			}
			if _, _, err = s.Skip(); err != nil {
				break
			}
		}
	case ArrayKind:
		if err = s.Array(); err != nil {
			return
		}
		for {
			var ok bool
			if ok, err = s.Elem(); err != nil || !ok {
				break
			}
			if _, _, err = s.Skip(); err != nil {
				break
			}
		}
	default:
		err = s.fail("expected a value")
	}
	return start, s.pos, err
}

// End checks that only whitespace remains.
func (s *Scanner) End() error {
	s.ws()
	if s.pos != len(s.data) {
		return s.fail("unexpected data after the value")
	}
	return nil
}

// Valid reports whether data is exactly one valid JSON value.
func Valid(data []byte) bool {
	s := New(data)
	if _, _, err := s.Skip(); err != nil {
		return false
	}
	return s.End() == nil
}
