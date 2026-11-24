package protocol

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// readAll returns the data of every event and checks Raw reassembles the stream.
func readAll(t *testing.T, r io.Reader) (datas []string, raw string) {
	t.Helper()
	sr := NewSSEReader(r, make([]byte, 512))
	var rb strings.Builder
	for {
		ev, err := sr.Next()
		if err == io.EOF {
			return datas, rb.String()
		}
		if err != nil {
			t.Fatal(err)
		}
		d := string(ev.Data)
		if ev.Done {
			d = "<DONE>"
		}
		datas = append(datas, d)
		rb.Write(ev.Raw)
	}
}

const vllmStream = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}],\"usage\":null}\n\n" +
	"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}],\"usage\":null}\n\n" +
	": keep-alive comment\n\n" +
	"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":null}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2,\"total_tokens\":22}}\n\n" +
	"data: [DONE]\n\n"

func TestSSESplitAtEveryByte(t *testing.T) {
	want, _ := readAll(t, strings.NewReader(vllmStream))
	if len(want) != 5 || want[4] != "<DONE>" {
		t.Fatalf("events %q", want)
	}
	// Every possible split into two reads, then one byte per read.
	for i := 0; i <= len(vllmStream); i++ {
		r := io.MultiReader(strings.NewReader(vllmStream[:i]), strings.NewReader(vllmStream[i:]))
		got, _ := readAll(t, r)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("split at %d: %q", i, got)
		}
	}
	got, _ := readAll(t, iotest.OneByteReader(strings.NewReader(vllmStream)))
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("one byte reads: %q", got)
	}
}

func TestSSERawIsForwardedUnchanged(t *testing.T) {
	stream := strings.ReplaceAll(vllmStream, ": keep-alive comment\n\n", "")
	_, raw := readAll(t, iotest.HalfReader(strings.NewReader(stream)))
	if raw != stream {
		t.Fatalf("raw bytes changed:\n%q\n%q", raw, stream)
	}
}

func TestSSELineEndingsAndFields(t *testing.T) {
	cases := map[string][]string{
		"crlf":            {"data: a\r\n\r\ndata: b\r\n\r\n", "a|b"},
		"cr":              {"data: a\r\rdata: b\r\r", "a|b"},
		"no space":        {"data:a\n\n", "a"},
		"multi line":      {"data: a\ndata: b\n\n", "a\nb"},
		"event and id":    {"event: message\nid: 7\ndata: x\n\n", "x"},
		"done no blank":   {"data: x\n\ndata: [DONE]\n", "x|<DONE>"},
		"done no newline": {"data: x\n\ndata: [DONE]", "x|<DONE>"},
		"leading blanks":  {"\n\ndata: x\n\n", "x"},
		"only comments":   {": hi\n\n: there\n\n", ""},
	}
	for name, c := range cases {
		for _, split := range []bool{false, true} {
			var r io.Reader = strings.NewReader(c[0])
			if split {
				r = iotest.OneByteReader(r)
			}
			got, _ := readAll(t, r)
			if strings.Join(got, "|") != c[1] {
				t.Errorf("%s (one byte %v): got %q, want %q", name, split, strings.Join(got, "|"), c[1])
			}
		}
	}
}

func TestSSEEventTooLarge(t *testing.T) {
	big := "data: " + strings.Repeat("x", MaxEventBytes) + "\n\n"
	sr := NewSSEReader(strings.NewReader(big), nil)
	if _, err := sr.Next(); !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("err = %v", err)
	}
	// Just under the limit is fine.
	ok := "data: " + strings.Repeat("y", MaxEventBytes-16) + "\n\n"
	sr = NewSSEReader(strings.NewReader(ok), nil)
	if ev, err := sr.Next(); err != nil || len(ev.Data) != MaxEventBytes-16 {
		t.Fatalf("err %v len %d", err, len(ev.Data))
	}
}

func TestSSEReadErrorPropagates(t *testing.T) {
	boom := errors.New("connection reset")
	sr := NewSSEReader(io.MultiReader(strings.NewReader("data: a\n\ndata: b"), iotest.ErrReader(boom)), nil)
	if ev, err := sr.Next(); err != nil || string(ev.Data) != "a" {
		t.Fatalf("first event: %v", err)
	}
	if _, err := sr.Next(); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamError(t *testing.T) {
	var b bytes.Buffer
	_ = StreamError(&b, &Error{Status: 502, Code: CodeUpstream, Message: "upstream reset"})
	want := `data: {"error":{"message":"upstream reset","type":"server_error","param":null,"code":"upstream_error"}}` + "\n\n"
	if b.String() != want {
		t.Fatalf("got %q", b.String())
	}
	// It must itself be one parseable event.
	got, _ := readAll(t, &b)
	if len(got) != 1 {
		t.Fatalf("events %q", got)
	}
}

func FuzzSSE(f *testing.F) {
	f.Add([]byte(vllmStream))
	f.Add([]byte("data: a\r\n\r\ndata:b\r\r: c\n\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		whole := collect(bytes.NewReader(b))
		split := collect(iotest.OneByteReader(bytes.NewReader(b)))
		if strings.Join(whole, "\x00") != strings.Join(split, "\x00") {
			t.Fatalf("read size changes events: %q vs %q", whole, split)
		}
	})
}

func collect(r io.Reader) []string {
	sr := NewSSEReader(r, make([]byte, 512))
	var out []string
	for {
		ev, err := sr.Next()
		if err != nil {
			return out
		}
		out = append(out, string(ev.Data))
	}
}

// BenchmarkSSENext: per-event cost of splitting a stream. Budget: 1 µs, 0 allocations.
func BenchmarkSSENext(b *testing.B) {
	ev := "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" token\"},\"finish_reason\":null}],\"usage\":null}\n\n"
	stream := []byte(strings.Repeat(ev, 1000))
	r := bytes.NewReader(stream)
	buf := make([]byte, 32<<10)
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		r.Reset(stream)
		sr := NewSSEReader(r, buf)
		for {
			if _, err := sr.Next(); err != nil {
				break
			}
			n++
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(n), "ns/event")
}
