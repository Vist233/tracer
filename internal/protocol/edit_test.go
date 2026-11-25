package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"testing"
	"testing/iotest"
)

func mustParse(t testing.TB, body string) *Chat {
	t.Helper()
	c, perr := ParseChat([]byte(body))
	if perr != nil {
		t.Fatal(perr)
	}
	return c
}

func TestMembers(t *testing.T) {
	// The escaped key is followed by a value with escaped keys of its own, which reuse the scanner's buffer.
	c := mustParse(t, ` { "model" : "m" , "th\u0069nking":{"\u0061\u0062c":1,"\u0064":2}, "messages":[{"role":"user","content":"x"}],"x":null,"x" : 2.50 } `)
	var got []string
	for i := range c.Members() {
		got = append(got, c.Key(i)+"="+string(c.Value(i)))
	}
	want := []string{`model="m"`, `thinking={"\u0061\u0062c":1,"\u0064":2}`, `messages=[{"role":"user","content":"x"}]`, `x=null`, `x=2.50`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
	if _, n := c.Find("x"); n != 2 {
		t.Fatalf("x found %d times", n)
	}
	if i, n := c.Find("thinking"); n != 1 || i != 1 {
		t.Fatal("escaped key not found")
	}
	many := `{"model":"m","messages":[{"role":"user","content":"x"}]`
	for i := range 40 {
		many += fmt.Sprintf(`,"k%d":%d`, i, i)
	}
	if n := len(mustParse(t, many+"}").Members()); n != 42 {
		t.Fatalf("%d members", n)
	}
}

func TestEditOperations(t *testing.T) {
	body := `{"a":1, "model":"m","b":2 ,"messages":[{"role":"user","content":"x"}],"c":3}`
	for _, tc := range []struct {
		name string
		f    func(*Editor)
		want string
	}{
		{"nothing", func(e *Editor) {}, body},
		{"set", func(e *Editor) { e.Set(2, []byte(`"two"`)) }, `{"a":1, "model":"m","b":"two" ,"messages":[{"role":"user","content":"x"}],"c":3}`},
		{"rename", func(e *Editor) { e.Rename(0, "z") }, `{"z":1, "model":"m","b":2 ,"messages":[{"role":"user","content":"x"}],"c":3}`},
		{"add", func(e *Editor) { e.Add("d", []byte("4")) }, `{"a":1, "model":"m","b":2 ,"messages":[{"role":"user","content":"x"}],"c":3,"d":4}`},
		{"drop first", func(e *Editor) { e.Drop(0) }, `{"model":"m","b":2 ,"messages":[{"role":"user","content":"x"}],"c":3}`},
		{"drop last", func(e *Editor) { e.Drop(4) }, `{"a":1, "model":"m","b":2 ,"messages":[{"role":"user","content":"x"}]}`},
		{"drop middle", func(e *Editor) { e.Drop(2) }, `{"a":1, "model":"m","messages":[{"role":"user","content":"x"}],"c":3}`},
		{"drop neighbours and ends, set and add", func(e *Editor) { e.Drop(0); e.Drop(2); e.Drop(4); e.Set(2, []byte("9")); e.Add("d", []byte("4")) },
			`{"model":"m","messages":[{"role":"user","content":"x"}],"d":4}`},
	} {
		e := mustParse(t, body).Edit()
		tc.f(e)
		p := e.Build()
		if got := string(p.Bytes()); got != tc.want || p.Len() != len(tc.want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

func TestPiecesReadAgainAndAnyWay(t *testing.T) {
	e := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":true}`).Edit()
	e.Rewrite(Rewrite{Model: "long/upstream-model", IncludeUsage: true})
	p := e.Build()
	want := p.Bytes()
	for range 2 { // a retry reads it from the start
		for _, r := range []io.Reader{p.Reader(), iotest.OneByteReader(p.Reader()), iotest.HalfReader(p.Reader())} {
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%v %q", err, got)
			}
		}
	}
	if err := iotest.TestReader(p.Reader(), want); err != nil {
		t.Fatal(err)
	}
	if n, err := (Pieces{}).Reader().Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("empty body")
	}
}

// FuzzEdit checks edits against a slow model on encoding/json: the same JSON meaning, valid JSON, exact
// length, and untouched members byte for byte.
func FuzzEdit(f *testing.F) {
	f.Add([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"a":1,"b":[1, 2],"\u0063":null}`), uint16(0x2a), uint8(3))
	f.Add([]byte(`{"messages":[{"role":"user","content":"\u00e9"}],"model":"m"}`), uint16(0xffff), uint8(1))
	f.Fuzz(func(t *testing.T, body []byte, drops uint16, set uint8) {
		c, perr := ParseChat(body)
		if perr != nil {
			return
		}
		seen := map[string]int{}
		for i := range c.Members() {
			seen[c.Key(i)]++
		}
		for _, n := range seen {
			if n > 1 {
				return // the model is ambiguous with duplicates; rules refuse them
			}
		}
		if !json.Valid(body) {
			t.Skip() // invalid UTF-8 rules differ (BUG-5)
		}
		e := c.Edit()
		want := map[string]json.RawMessage{}
		for i := range c.Members() {
			k := c.Key(i)
			v := append([]byte(nil), c.Value(i)...)
			switch {
			case k != "model" && k != "messages" && i < 16 && drops&(1<<i) != 0:
				e.Drop(i)
				continue
			case k != "model" && k != "messages" && int(set) == i:
				e.Set(i, []byte(`{"new":true}`))
				v = []byte(`{"new":true}`)
			}
			want[k] = v
		}
		if _, dup := want["added"]; !dup {
			if _, n := c.Find("added"); n == 0 {
				e.Add("added", []byte("1"))
				want["added"] = []byte("1")
			}
		}
		p := e.Build()
		out := p.Bytes()
		if len(out) != p.Len() || !json.Valid(out) {
			t.Fatalf("length %d/%d valid %v: %q from %q", len(out), p.Len(), json.Valid(out), out, body)
		}
		c2, perr := ParseChat(out)
		if perr != nil {
			t.Fatalf("%v: %q", perr, out)
		}
		if len(c2.Members()) != len(want) {
			t.Fatalf("%d members, want %d: %q", len(c2.Members()), len(want), out)
		}
		for i := range c2.Members() {
			if !bytes.Equal(c2.Value(i), want[c2.Key(i)]) {
				t.Fatalf("%s = %q, want %q", c2.Key(i), c2.Value(i), want[c2.Key(i)])
			}
		}
	})
}

func BenchmarkTranslate(b *testing.B) {
	for _, kb := range []int{2, 31, 800} {
		body := fmt.Sprintf(`{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"%s"}],"max_tokens":100}`, bytes.Repeat([]byte("x"), kb<<10))
		c := mustParse(b, body)
		b.Run(fmt.Sprintf("%dKB", kb), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				e := c.Edit()
				e.Rewrite(Rewrite{Model: "deepseek/deepseek-v4.1-flash", IncludeUsage: true})
				_ = e.Build()
			}
		})
	}
}
