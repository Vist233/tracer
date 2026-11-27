package load

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"loadgen/trace"
)

func uniform(t *testing.T, rate, dur float64, in, out int) *trace.Trace {
	t.Helper()
	tr, err := trace.Generate(trace.Spec{Arrivals: trace.Uniform, Rate: rate, DurationS: dur, Seed: 1, Keys: 4, IPs: 4}, trace.Fixed{In: in, Out: out})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

type reqBody struct {
	Model     string
	MaxTokens int `json:"max_tokens"`
	Messages  []struct{ Content string }
}

// serve answers like an OpenAI-compatible stream; before runs before the first byte.
func serve(t *testing.T, before func(r *http.Request, q reqBody)) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q reqBody
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		if before != nil {
			before(r, q)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
		for range q.MaxTokens {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		}
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", len(q.Messages[0].Content)/4+6, q.MaxTokens)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestRunCompletesEveryRequest(t *testing.T) {
	var keys, ips sync.Map
	s := serve(t, func(r *http.Request, _ reqBody) {
		keys.Store(r.Header.Get("Authorization"), 1)
		ips.Store(r.Header.Get("CF-Connecting-IP"), 1)
	})
	tr := uniform(t, 200, 1, 50, 5)
	rs := Run(context.Background(), tr, Options{URL: s.URL, Model: "m", CheckLength: true})
	for i, r := range rs {
		if r.Class != OK || r.Index != i || r.GotOut != 5 || r.GotIn != 50 || r.TTFTUS <= 0 || r.TotalUS < r.TTFTUS || r.LagUS < 0 {
			t.Fatalf("%+v", r)
		}
	}
	n := 0
	keys.Range(func(any, any) bool { n++; return true })
	m := 0
	ips.Range(func(any, any) bool { m++; return true })
	if n < 2 || m < 2 {
		t.Fatalf("%d keys, %d ips", n, m)
	}
}

// The coordinated-omission check: the server freezes for one second in the middle. Open loop, every
// request that should have arrived during the freeze shows the wait; a closed loop with one client
// would show a single slow request.
func TestStallIsVisible(t *testing.T) {
	begin := time.Now()
	s := serve(t, func(*http.Request, reqBody) {
		since := time.Since(begin)
		if since > time.Second && since < 2*time.Second {
			time.Sleep(2*time.Second - since)
		}
	})
	begin = time.Now()
	rs := Run(context.Background(), uniform(t, 100, 3, 20, 1), Options{URL: s.URL, Model: "m"})
	slow, worst := 0, int64(0)
	for _, r := range rs {
		if r.Class != OK {
			t.Fatalf("%+v", r)
		}
		if r.TTFTUS > 100_000 {
			slow++
		}
		worst = max(worst, r.TTFTUS)
	}
	// 100 requests arrive during the freeze; about 90 of them wait longer than 100 ms.
	if slow < 80 || slow > 100 || worst < 900_000 {
		t.Fatalf("%d slow requests, worst %d µs", slow, worst)
	}
}

// A slow server must not slow the sends: all requests are in flight at once.
func TestOpenLoop(t *testing.T) {
	var now, peak atomic.Int64
	s := serve(t, func(*http.Request, reqBody) {
		n := now.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(700 * time.Millisecond)
		now.Add(-1)
	})
	rs := Run(context.Background(), uniform(t, 100, 0.5, 20, 1), Options{URL: s.URL, Model: "m"})
	if peak.Load() != 50 {
		t.Fatalf("peak in flight %d of 50", peak.Load())
	}
	for _, r := range rs {
		if r.LagUS > 200_000 {
			t.Fatalf("send lag %d µs", r.LagUS)
		}
	}
}

func TestClasses(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		Refused:  {429, `{"error":{}}`},
		HTTPErr:  {400, `bad`},
		Upstream: {200, "data: {\"error\":{\"code\":\"upstream_timeout\",\"message\":\"m\"}}\n\n"},
		Cut:      {200, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"},
		Wrong:    {200, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n"},
		NetErr:   {200, "data: not json\n\n"},
	}
	for want, c := range cases {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		rs := Run(context.Background(), uniform(t, 10, 0.1, 20, 3), Options{URL: s.URL, CheckLength: true})
		if rs[0].Class != want {
			t.Errorf("want %s, got %+v", want, rs[0])
		}
		s.Close()
	}
	hang := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hang }))
	rs := Run(context.Background(), uniform(t, 10, 0.1, 20, 3), Options{URL: s.URL, Timeout: 200 * time.Millisecond})
	close(hang)
	s.Close()
	if rs[0].Class != Timeout {
		t.Errorf("want timeout, got %+v", rs[0])
	}
	rs = Run(context.Background(), uniform(t, 10, 0.1, 20, 3), Options{URL: s.URL})
	if rs[0].Class != NetErr {
		t.Errorf("want net_error, got %+v", rs[0])
	}
}

func TestCancelStopsEverything(t *testing.T) {
	s := serve(t, func(r *http.Request, _ reqBody) { time.Sleep(50 * time.Millisecond) })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	begin := time.Now()
	tr := uniform(t, 50, 60, 20, 1)
	rs := Run(ctx, tr, Options{URL: s.URL})
	if time.Since(begin) > 5*time.Second || len(rs) != len(tr.Requests) || rs[len(rs)-1].Class != NetErr {
		t.Fatalf("took %v, last %+v", time.Since(begin), rs[len(rs)-1])
	}
}

func TestBodyIsJSONOfTheRightSize(t *testing.T) {
	b := Body(trace.Request{In: 1000, Out: 7, Blocks: []int64{3}}, "m", 512, 9)
	var q reqBody
	if err := json.Unmarshal(b, &q); err != nil || q.MaxTokens != 7 || len(q.Messages[0].Content) != 4*994 {
		t.Fatalf("%v %d", err, len(q.Messages[0].Content))
	}
}

// Any split of the bytes gives the same events.
func TestSSESplits(t *testing.T) {
	in := ": comment\n\ndata: a\r\n\r\nevent: x\ndata:b\ndata: c\n\n\n\ndata: [DONE]\n\ndata: late\n\n"
	for _, r := range []io.Reader{strings.NewReader(in), iotest.OneByteReader(strings.NewReader(in)), iotest.HalfReader(strings.NewReader(in))} {
		var got []string
		err := readSSE(bufio.NewReaderSize(r, 16), func(d []byte) error { got = append(got, string(d)); return nil })
		if err != nil || strings.Join(got, "|") != "a|b\nc" {
			t.Fatalf("%v %q", err, got)
		}
	}
}

func BenchmarkDecode(b *testing.B) {
	d := []byte(`{"id":"chatcmpl-mock-0-1","object":"chat.completion.chunk","created":1764000000,"model":"qwen3.6","choices":[{"index":0,"delta":{"content":" ant"},"finish_reason":null}]}`)
	b.ReportAllocs()
	for b.Loop() {
		c, err := decode(d)
		if err != nil || !c.hasContent() {
			b.Fatal(err)
		}
	}
}

func TestKeysMapTraceKeysOntoRealKeys(t *testing.T) {
	o := Options{}
	if got := o.bearer(3); got != "load-key-3" {
		t.Fatalf("without keys: %q", got)
	}
	o.Keys = []string{"sk-a", "sk-b"}
	for i, want := range []string{"sk-a", "sk-b", "sk-a"} {
		if got := o.bearer(i); got != want {
			t.Fatalf("trace key %d: %q, want %q", i, got, want)
		}
	}
}

// A non-stream server: one JSON object. The runner sends "stream": false and reads the usage.
func TestNonStream(t *testing.T) {
	var streamed atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Stream    bool
			MaxTokens int `json:"max_tokens"`
		}
		json.NewDecoder(r.Body).Decode(&q)
		if q.Stream {
			streamed.Add(1)
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, q.MaxTokens)
	}))
	t.Cleanup(s.Close)
	rs := Run(context.Background(), uniform(t, 50, 1, 16, 5), Options{URL: s.URL, Model: "m", CheckLength: true, NonStream: true})
	for _, r := range rs {
		if r.Class != OK || r.GotOut != 5 || r.TTFTUS == 0 || r.TTFTUS != r.TotalUS {
			t.Fatalf("%+v", r)
		}
	}
	if streamed.Load() != 0 {
		t.Fatalf("%d requests asked for a stream", streamed.Load())
	}
}

// The closed loop keeps exactly vus requests in flight and stops after the duration.
func TestClosedLoop(t *testing.T) {
	var open, most atomic.Int64
	s := serve(t, func(*http.Request, reqBody) {
		n := open.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		open.Add(-1)
	})
	start := time.Now()
	rs := RunClosed(context.Background(), uniform(t, 10, 1, 16, 3), Options{URL: s.URL, Model: "m", CheckLength: true}, 4, 300*time.Millisecond)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("ran %v for 300 ms", d)
	}
	if most.Load() != 4 || len(rs) < 40 {
		t.Fatalf("at most %d at once, %d requests", most.Load(), len(rs))
	}
	seen := map[int]bool{}
	for _, r := range rs {
		if r.Class != OK || seen[r.Index] {
			t.Fatalf("%+v (index seen before: %v)", r, seen[r.Index])
		}
		seen[r.Index] = true
	}
}
