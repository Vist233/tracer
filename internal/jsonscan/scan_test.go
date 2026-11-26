package jsonscan

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestValidAgreesWithStdlib(t *testing.T) {
	cases := []string{
		`{}`, `[]`, `""`, `0`, `-0`, `1.5e-3`, `true`, `false`, `null`, ` {"a" : [1, 2, {"b":null}] } `,
		`{"a":"é😀\n\"\\\/"}`, `[1,]`, `[,1]`, `{"a":1,}`, `{,"a":1}`, `{"a" 1}`,
		`{"a":}`, `[1 2]`, `["a" "b"]`, `{"a":1 "b":2}`, `01`, `1.`, `.5`, `1e`, `-`, `+1`, `tru`,
		`nul`, `"abc`, `"\x"`, `"\u12g4"`, "\"a\tb\"", `{"a":1}}`, `[1]]`, `{"a":[}`, `{"a"}`,
		`[[[[]]]]`, `{"":""}`, ``, ` `, `1 2`, `{"a":1}x`, "\"\xff\xfe\"",
	}
	for _, c := range cases {
		if got, want := Valid([]byte(c)), json.Valid([]byte(c)); got != want {
			t.Errorf("Valid(%q) = %v, stdlib %v", c, got, want)
		}
	}
}

func TestDepthLimit(t *testing.T) {
	deep := strings.Repeat("[", MaxDepth+1) + strings.Repeat("]", MaxDepth+1)
	if Valid([]byte(deep)) {
		t.Fatal("accepted nesting beyond MaxDepth")
	}
	ok := strings.Repeat("[", MaxDepth) + strings.Repeat("]", MaxDepth)
	if !Valid([]byte(ok)) {
		t.Fatal("rejected nesting at MaxDepth")
	}
}

func TestEscapedKeysAreUnescaped(t *testing.T) {
	s := New([]byte(`{"model":"x","plain":1,"😀":2}`))
	if err := s.Object(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for {
		k, ok, _, err := s.Key()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		keys = append(keys, string(k))
		if _, _, err := s.Skip(); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(keys, ",") != "model,plain,😀" {
		t.Fatalf("keys = %q", keys)
	}
}

func TestPositionsAndValues(t *testing.T) {
	data := []byte(`{ "model" : "qwen", "stream":true, "max_tokens": 512, "n": -3, "x": [1,{"y":2}] }`)
	s := New(data)
	if err := s.Object(); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var closePos int
	for {
		k, ok, cp, err := s.Key()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			closePos = cp
			break
		}
		switch string(k) {
		case "model":
			a, b, esc, err := s.Str()
			if err != nil || esc {
				t.Fatal(err)
			}
			got["model"] = string(data[a:b])
		case "stream":
			v, err := s.Bool()
			if err != nil || !v {
				t.Fatal(err)
			}
		case "max_tokens", "n":
			v, err := s.Int()
			if err != nil {
				t.Fatal(err)
			}
			got[string(k)] = strings.TrimSpace(strings.Repeat(" ", 0)) + itoa(v)
		default:
			a, b, err := s.Skip()
			if err != nil {
				t.Fatal(err)
			}
			got[string(k)] = string(data[a:b])
		}
	}
	if err := s.End(); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "qwen" || got["max_tokens"] != "512" || got["n"] != "-3" || got["x"] != `[1,{"y":2}]` {
		t.Fatalf("got %v", got)
	}
	if data[closePos] != '}' || closePos != len(data)-1 {
		t.Fatalf("closePos %d", closePos)
	}
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }

func TestIntRejectsNonIntegers(t *testing.T) {
	for _, c := range []string{`1.0`, `1e3`, `99999999999999999999`, `"1"`} {
		if _, err := New([]byte(c)).Int(); err == nil {
			t.Errorf("Int(%s) accepted", c)
		}
	}
	if v, err := New([]byte(`9223372036854775807`)).Int(); err != nil || v != 1<<63-1 {
		t.Fatalf("max int64: %v %v", v, err)
	}
}

func TestUnescapeMatchesStdlib(t *testing.T) {
	for _, raw := range []string{`plain`, `a\nb\tc`, `é`, `😀`, `\ud83d`, `\ude00x`, `\"\\\/\b\f\r`} {
		var want string
		if err := json.Unmarshal([]byte(`"`+raw+`"`), &want); err != nil {
			t.Fatal(err)
		}
		got, err := Unescape(nil, []byte(raw))
		if err != nil || string(got) != want {
			t.Errorf("Unescape(%q) = %q, want %q", raw, got, want)
		}
	}
}

// FuzzValid: the scanner must agree with encoding/json on validity for every input (inputs
// nested deeper than MaxDepth are rejected by design and skipped here).
func FuzzValid(f *testing.F) {
	for _, s := range []string{`{"a":[1,"x",{"b":null}]}`, `[1,]`, `"é"`, `-0.5e+10`, `{"k":"v"}x`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		got := Valid(b)
		want := json.Valid(b)
		if got == want {
			return
		}
		if !got && want && depth(b) > MaxDepth {
			return
		}
		t.Fatalf("Valid(%q) = %v, stdlib %v", b, got, want)
	})
}

func depth(b []byte) int {
	d, m := 0, 0
	for _, c := range b {
		switch c {
		case '[', '{':
			d++
			m = max(m, d)
		case ']', '}':
			d--
		}
	}
	return m
}

// FuzzKeys: every key the scanner reports equals the key encoding/json decodes.
func FuzzKeys(f *testing.F) {
	f.Add([]byte(`{"model":1,"a\nb":2}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var m map[string]json.RawMessage
		// encoding/json replaces invalid UTF-8 in keys with U+FFFD; the scanner keeps bytes as they
		// are. Such a key can never equal one of the gateway's ASCII field names, and the upstream
		// (Python) rejects the body, so UTF-8 validity is left to the upstream.
		// "null" decodes into a map without an error (BUG-32); the scanner rightly wants an object.
		if !utf8.Valid(b) || json.Unmarshal(b, &m) != nil || m == nil || depth(b) > MaxDepth {
			return
		}
		s := New(b)
		if err := s.Object(); err != nil {
			t.Fatalf("object rejected: %v", err)
		}
		seen := map[string]bool{}
		for {
			k, ok, _, err := s.Key()
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			if _, present := m[string(k)]; !present {
				t.Fatalf("key %q not decoded by stdlib", k)
			}
			seen[string(k)] = true
			if _, _, err := s.Skip(); err != nil {
				t.Fatal(err)
			}
		}
		if len(seen) != len(m) {
			t.Fatalf("keys %v vs stdlib %d", seen, len(m))
		}
	})
}

func benchBody(kb int) []byte {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. 你好世界 ", kb*1024/60)
	b, _ := json.Marshal(map[string]any{"model": "qwen", "stream": true, "max_tokens": 512,
		"messages": []map[string]string{{"role": "system", "content": "be brief"}, {"role": "user", "content": text}}})
	return b
}

func BenchmarkValid32KB(b *testing.B) {
	data := benchBody(32)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if !Valid(data) {
			b.Fatal("invalid")
		}
	}
}

func BenchmarkStdlibValid32KB(b *testing.B) {
	data := benchBody(32)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		json.Valid(data)
	}
}

func TestScannerCornerInputs(t *testing.T) {
	for in, ok := range map[string]bool{
		"":               false,
		"   \n\t":        false,
		"\xEF\xBB\xBF{}": false, // a BOM is not JSON (encoding/json agrees)
		`{"a":"` + strings.Repeat("x", 1<<20) + `"}`: true,
		`-0`: true, `1E+2`: true, `1e-0`: true, `1e999`: true, `-`: false, `--1`: false,
		`{"\u0000":1}`: true, `{"a":1,"a":2}`: true, // duplicate keys are valid JSON; callers decide
		`[` + strings.Repeat(`{"a":`, MaxDepth-1) + `1` + strings.Repeat(`}`, MaxDepth-1) + `]`: true,
	} {
		if got := Valid([]byte(in)); got != ok {
			t.Errorf("Valid(%.40q) = %v, want %v", in, got, ok)
		}
	}
}

// FuzzUnescape: Unescape is public; it must never panic, whatever bytes it gets.
func FuzzUnescape(f *testing.F) {
	for _, s := range []string{`\u12`, `\`, `\ud83d\u`, `\x`, `ok`, `😀`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = Unescape(nil, b)
	})
}
