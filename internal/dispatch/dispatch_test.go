package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/provider"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/telemetry"
)

var t0 = time.Unix(1_800_000_000, 0)

const body = `{"model":"pub","messages":[{"role":"user","content":"x"}],"a":1}`

func profile(t testing.TB, raw string) *provider.Profile {
	t.Helper()
	p, err := provider.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func specs(t testing.TB, ids ...string) (out []Spec) {
	for _, id := range ids {
		out = append(out, Spec{ID: id, BaseURL: "http://" + id + ".test", Profile: profile(t, `"openai"`), Models: map[string]string{"pub": id + "/m"}})
	}
	return out
}

func stage(t testing.TB, send Send, clk clock.Clock, ids ...string) *Stage {
	t.Helper()
	s := New(send, route.Ordered, clk, func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
	if err := s.Load(specs(t, ids...), map[string][]string{"pub": ids}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	return s
}

func request(t testing.TB, b string) *reqctx.RequestContext {
	t.Helper()
	c, perr := protocol.ParseChat([]byte(b))
	if perr != nil {
		t.Fatal(perr)
	}
	rc := reqctx.New("id", t0)
	rc.SetBody([]byte(b), func() {})
	rc.Req = c
	return rc
}

func idle(t testing.TB, s *Stage) {
	t.Helper()
	for _, ch := range s.tab.Load().channels {
		for _, st := range ch.cap.Stats() {
			if st.Inflight != 0 {
				t.Fatalf("a lease was not given back: %+v", st)
			}
		}
	}
}

// Every sequence of outcomes of length 3 on 4 channels: 8^3 sequences. The client sees one result, there
// are at most 3 sends, none after the answer started, and every lease comes back.
func TestEveryFailureSequence(t *testing.T) {
	type outcome struct {
		name  string
		f     proxy.Failure
		err   error
		again bool
	}
	up := func(st int) error {
		return &protocol.Error{Status: st, Code: protocol.CodeUpstream, Message: "m"}
	}
	outcomes := []outcome{
		{"ok", proxy.Failure{}, nil, false},
		{"client", proxy.Failure{Status: 400}, &protocol.Error{Status: 400, Code: protocol.CodeInvalidRequest}, false},
		{"rate", proxy.Failure{Status: 429}, up(429), true},
		{"money", proxy.Failure{Status: 402}, up(502), true},
		{"overload", proxy.Failure{Status: 503}, up(502), true},
		{"connect", proxy.Failure{}, up(502), true},
		{"cut", proxy.Failure{Status: 200, Started: true}, up(502), false},
		{"gone", proxy.Failure{}, protocol.ErrClientGone, false},
	}
	n := len(outcomes)
	for seq := range n * n * n {
		plan := []outcome{outcomes[seq%n], outcomes[seq/n%n], outcomes[seq/n/n]}
		var sent []string
		s := stage(t, func(_ context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext, u *proxy.Upstream, b protocol.Pieces) (proxy.Failure, error) {
			if want := `{"model":"` + u.Name + `/m","messages":[{"role":"user","content":"x"}],"a":1}`; string(b.Bytes()) != want {
				t.Fatalf("body %s", b.Bytes())
			}
			o := plan[len(sent)]
			sent = append(sent, u.Name)
			rc.Outcome.Events = 99 // must not survive into the next attempt
			return o.f, o.err
		}, clock.NewFake(t0), "a", "b", "c", "d")
		rc := request(t, body)
		err := s.Run(context.Background(), httptest.NewRecorder(), rc)
		want := 0
		for _, o := range plan {
			want++
			if !o.again {
				break
			}
		}
		if len(sent) != want || len(rc.Decision.Attempts) != want || strings.Join(sent, "") != "abc"[:want] {
			t.Fatalf("%v: sent %v, want %d", plan, sent, want)
		}
		last := plan[want-1]
		var pe *protocol.Error
		switch {
		case last.name == "ok" && err != nil, last.name == "gone" && !errors.Is(err, protocol.ErrClientGone):
			t.Fatalf("%v: %v", plan, err)
		case last.name == "client" && (!errors.As(err, &pe) || pe.Status != 400):
			t.Fatalf("%v: %v", plan, err)
		case last.name == "rate" && (!errors.As(err, &pe) || pe.Status != 503 || pe.RetryAfter < 1):
			t.Fatalf("%v: %v", plan, err)
		case last.name == "money" && (!errors.As(err, &pe) || pe.Status != 502 || pe.Message == "m"):
			t.Fatalf("%v: %v", plan, err)
		}
		if last.again && rc.Outcome.Events != 0 {
			t.Fatal("a failed attempt's events were kept")
		}
		rc.Finish()
		idle(t, s)
	}
}

func TestRestingPlacesAreSkippedAndComeBack(t *testing.T) {
	clk := clock.NewFake(t0)
	fail := true
	var sent []string
	s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		sent = append(sent, u.Name)
		if u.Name == "a" && fail {
			return proxy.Failure{Status: 429, Header: http.Header{"Retry-After": {"7200"}}}, &protocol.Error{Status: 429}
		}
		return proxy.Failure{}, nil
	}, clk, "a", "b")
	run := func() (*reqctx.RequestContext, error) {
		rc := request(t, body)
		defer rc.Finish()
		return rc, s.Run(context.Background(), httptest.NewRecorder(), rc)
	}
	rc, _ := run()
	if strings.Join(sent, "") != "ab" || rc.Decision.Attempts[0].Verdict != "plan" || rc.Decision.Attempts[0].RestS != 7200 {
		t.Fatalf("%v %+v", sent, rc.Decision)
	}
	sent, fail = nil, false
	clk.Advance(2*time.Hour - time.Second)
	if rc, _ = run(); strings.Join(sent, "") != "b" || rc.Decision.Rows[0].Why != "resting" {
		t.Fatalf("%v %+v", sent, rc.Decision.Rows)
	}
	sent = nil
	clk.Advance(2 * time.Second)
	run()
	run()
	if strings.Join(sent, "") != "aa" {
		t.Fatalf("at the reset time: %v", sent)
	}
}

func TestNoPlaceSaysWhen(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{Status: 429, Header: http.Header{"Retry-After": {"90"}}}, &protocol.Error{Status: 429}
	}, clk, "a")
	for i := range 2 {
		rc := request(t, body)
		err := s.Run(context.Background(), httptest.NewRecorder(), rc)
		rc.Finish()
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Status != 503 || pe.Code != protocol.CodeOverloaded || pe.RetryAfter != 90 {
			t.Fatalf("%d: %+v", i, pe)
		}
	}
	rc := request(t, strings.Replace(body, "pub", "nope", 1))
	var pe *protocol.Error
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); !errors.As(err, &pe) || pe.Status != 404 || pe.Code != protocol.CodeModelNotFound {
		t.Fatalf("%v", err)
	}
}

// A request one channel cannot express goes to another; if none can, the client hears why.
func TestAParameterOneChannelRefuses(t *testing.T) {
	var sent []string
	s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		sent = append(sent, u.Name)
		return proxy.Failure{}, nil
	}, clock.NewFake(t0), "a", "b")
	sp := specs(t, "a", "b")
	sp[0].Profile = profile(t, `"commandcode"`)
	load := func(order ...string) {
		if err := s.Load(sp, map[string][]string{"pub": order}, proxy.UpstreamOptions{MaxIdleConns: 1}); err != nil {
			t.Fatal(err)
		}
	}
	load("a", "b")
	b := strings.Replace(body, `"a":1`, `"thinking":{"type":"disabled"}`, 1)
	if err := s.Run(context.Background(), httptest.NewRecorder(), request(t, b)); err != nil || strings.Join(sent, "") != "b" {
		t.Fatalf("%v %v", err, sent)
	}
	load("a")
	var pe *protocol.Error
	if err := s.Run(context.Background(), httptest.NewRecorder(), request(t, b)); !errors.As(err, &pe) || pe.Status != 400 || pe.Param != "thinking" {
		t.Fatalf("%v", err)
	}
	idle(t, s)
}

func TestPanicGivesTheLeaseBack(t *testing.T) {
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		panic("sender")
	}, clock.NewFake(t0), "a")
	rc := request(t, body)
	func() {
		defer func() { _ = recover() }()
		defer rc.Finish()
		_ = s.Run(context.Background(), httptest.NewRecorder(), rc)
	}()
	idle(t, s)
}

func TestABadPolicyFallsBack(t *testing.T) {
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{}, nil
	}, clock.NewFake(t0), "a", "b")
	s.policy = func(uint64, []route.Row) []int { panic("bad") }
	rc := request(t, body)
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil || !rc.Decision.Fallback {
		t.Fatalf("%v %+v", err, rc.Decision)
	}
}

func TestBadLoadChangesNothing(t *testing.T) {
	s := stage(t, nil, clock.NewFake(t0), "a")
	sp := specs(t, "a", "b")
	sp[1].BaseURL = "::bad"
	for _, f := range []func() error{
		func() error { return s.Load(sp, nil, proxy.UpstreamOptions{}) },
		func() error {
			return s.Load(specs(t, "a"), map[string][]string{"pub": {"zz"}}, proxy.UpstreamOptions{})
		},
	} {
		if f() == nil {
			t.Fatal("accepted")
		}
		if len(s.Models()) != 1 || s.tab.Load().channels["a"] == nil {
			t.Fatal("a bad load changed the table")
		}
	}
}

// Reload keeps counts and connections of unchanged channels and gives a changed one a fresh try.
func TestReloadKeepsWhatDidNotChange(t *testing.T) {
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{Status: 401}, &protocol.Error{Status: 502}
	}, clock.NewFake(t0), "a", "b")
	rc := request(t, body)
	_ = s.Run(context.Background(), httptest.NewRecorder(), rc) // both rest now
	rc.Finish()
	before := s.tab.Load().channels["b"].up
	sp := specs(t, "a", "b")
	sp[0].APIKey = "new key"
	if err := s.Load(sp, map[string][]string{"pub": {"a", "b"}}, proxy.UpstreamOptions{MaxIdleConns: 1}); err != nil {
		t.Fatal(err)
	}
	okA, _ := ready(s, "a", "pub", t0)
	okB, _ := ready(s, "b", "pub", t0)
	if !okA || okB || s.tab.Load().channels["b"].up != before {
		t.Fatalf("a ready %v, b ready %v", okA, okB)
	}
}

// ---- user-level races, with real servers ----

type realGW struct {
	s   *Stage
	url string
}

func realGateway(t *testing.T, clk clock.Clock, ups ...*httptest.Server) *realGW {
	t.Helper()
	snd := &proxy.Sender{Clock: clock.Real{}, M: proxy.NewMetrics(telemetry.NewRegistry()), MaxResponseBytes: 1 << 20, SettleBytesPerToken: 4,
		T: proxy.Timeouts{UpstreamHeader: 5 * time.Second, FirstContent: 5 * time.Second, IdleGap: 5 * time.Second, ClientWrite: 5 * time.Second,
			StreamTotal: 30 * time.Second, NonStreamTotal: 30 * time.Second, KeepAliveAfter: time.Hour, KeepAliveEvery: time.Hour}}
	g := &realGW{s: New(snd.Send, route.Ordered, clk, rand.Float64, NewMetrics(telemetry.NewRegistry()))}
	g.load(t, ups...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c, perr := protocol.ParseChat(b)
		if perr != nil {
			protocol.WriteError(w, perr)
			return
		}
		rc := reqctx.New("id", time.Now())
		rc.SetBody(b, func() {})
		rc.Req = c
		defer rc.Finish()
		var pe *protocol.Error
		tw := &tracked{ResponseWriter: w}
		switch err := g.s.Run(r.Context(), tw, rc); {
		case errors.As(err, &pe):
			if !tw.sent { // as the pipeline does
				protocol.WriteError(w, pe)
			}
		case err != nil && r.Context().Err() == nil && !errors.Is(err, protocol.ErrClientGone):
			t.Errorf("an error that is not for the client: %v (%T)", err, err)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(g.s.Close)
	g.url = srv.URL
	return g
}

type tracked struct {
	http.ResponseWriter
	sent bool
}

func (t *tracked) WriteHeader(c int)           { t.sent = true; t.ResponseWriter.WriteHeader(c) }
func (t *tracked) Write(b []byte) (int, error) { t.sent = true; return t.ResponseWriter.Write(b) }
func (t *tracked) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (g *realGW) load(t testing.TB, ups ...*httptest.Server) {
	var sp []Spec
	var ids []string
	for i, u := range ups {
		id := string(rune('a' + i))
		sp = append(sp, Spec{ID: id, BaseURL: u.URL, Profile: profile(t, `"commandcode"`), Models: map[string]string{"pub": "up/" + id}})
		ids = append(ids, id)
	}
	if err := g.s.Load(sp, map[string][]string{"pub": ids}, proxy.UpstreamOptions{MaxIdleConns: 256, IdleConnTimeout: time.Minute, ConnectTimeout: 2 * time.Second}); err != nil {
		t.Error(err)
	}
}

const answer = `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

var client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1024}, Timeout: 20 * time.Second}

func (g *realGW) do(stream bool) (int, string, error) {
	b := body
	if stream {
		b = strings.Replace(body, `"a":1`, `"stream":true`, 1)
	}
	resp, err := client.Post(g.url, "application/json", strings.NewReader(b))
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out), err
}

// The stampede: 100 users wait while the only channel rests; at the reset time they all come at once. The
// provider must see exactly one request until it has answered.
func TestUsersAtTheResetInstant(t *testing.T) {
	clk := clock.NewFake(time.Now())
	var hits, inside, worst atomic.Int64
	var limited atomic.Bool
	limited.Store(true)
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if limited.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			return
		}
		hits.Add(1)
		if n := inside.Add(1); n > worst.Load() {
			worst.Store(n)
		}
		<-release
		inside.Add(-1)
		io.WriteString(w, answer)
	}))
	defer up.Close()
	g := realGateway(t, clk, up)
	if st, _, _ := g.do(false); st != 503 {
		t.Fatalf("limited answer %d", st)
	}
	limited.Store(false)
	clk.Advance(62 * time.Second)
	const users = 100 // below the macOS accept queue of 128
	var ok, refused, failed atomic.Int64
	var wg sync.WaitGroup
	for range users {
		wg.Go(func() {
			switch st, _, err := g.do(false); {
			case err != nil:
				failed.Add(1)
				t.Error(err)
			case st == 200:
				ok.Add(1)
			case st == 503:
				refused.Add(1)
			default:
				failed.Add(1)
				t.Errorf("status %d", st)
			}
		})
	}
	for end := time.Now().Add(10 * time.Second); refused.Load()+failed.Load() < users-1 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	if hits.Load() != 1 || ok.Load() != 1 || worst.Load() != 1 {
		t.Fatalf("provider saw %d, ok %d, refused %d", hits.Load(), ok.Load(), refused.Load())
	}
	for range 20 { // open again for everyone
		if st, _, _ := g.do(false); st != 200 {
			t.Fatalf("after the probe: %d", st)
		}
	}
	idle(t, g.s)
}

// Users, reloads and failing providers at once: every client gets a complete answer or a clean refusal,
// and nothing is left over. Run by the race detector too.
func TestUsersDuringReloadsAndFailures(t *testing.T) {
	dur := 3 * time.Second
	if testing.Short() {
		dur = 500 * time.Millisecond
	}
	mk := func(seed uint64) *httptest.Server {
		var mu sync.Mutex
		r := rand.New(rand.NewPCG(seed, 1))
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			b, _ := io.ReadAll(q.Body)
			mu.Lock()
			x := r.IntN(100)
			mu.Unlock()
			switch {
			case x < 10:
				w.Header().Set("Retry-After-Ms", "20")
				w.WriteHeader(429)
			case x < 15:
				w.WriteHeader(503)
			case x < 18:
				panic(http.ErrAbortHandler)
			case strings.Contains(string(b), `"stream":true`):
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				w.(http.Flusher).Flush()
				if x < 25 {
					return // cut
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
			default:
				io.WriteString(w, answer)
			}
		}))
	}
	a, b, c := mk(1), mk(2), mk(3)
	defer a.Close()
	defer b.Close()
	defer c.Close()
	g := realGateway(t, clock.Real{}, a, b)
	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			switch i % 4 {
			case 0:
				g.load(t, a, b, c)
			case 1:
				g.load(t, c)
			case 2:
				_ = g.s.Load(nil, map[string][]string{"pub": {"zz"}}, proxy.UpstreamOptions{}) // refused
			default:
				g.load(t, b, a)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	var good, refused, cut atomic.Int64
	for w := range 48 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(9, uint64(w)))
			for ctx.Err() == nil {
				time.Sleep(8 * time.Millisecond) // failing providers close connections; a machine has few ports
				stream := r.IntN(2) == 0
				if r.IntN(8) == 0 { // a user that leaves
					cctx, stop := context.WithTimeout(ctx, time.Duration(r.IntN(3))*time.Millisecond)
					req, _ := http.NewRequestWithContext(cctx, "POST", g.url, strings.NewReader(body))
					if resp, err := client.Do(req); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
					stop()
					time.Sleep(10 * time.Millisecond) // a machine has few ports for abandoned connections
					continue
				}
				st, out, err := g.do(stream)
				switch {
				case errors.Is(err, syscall.EADDRNOTAVAIL):
					time.Sleep(50 * time.Millisecond) // this machine ran out of ports, not the gateway
				case err != nil:
					t.Errorf("client saw a broken answer: %v", err)
				case st == 200 && stream && strings.Contains(out, "[DONE]"), st == 200 && !stream && out == answer:
					good.Add(1)
				case st == 200 && stream && strings.Contains(out, `"error"`):
					cut.Add(1)
				case st == 503 || st == 502:
					refused.Add(1)
				default:
					t.Errorf("stream %v status %d body %q", stream, st, out)
				}
			}
		})
	}
	wg.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		left := int64(0)
		for _, ch := range g.s.tab.Load().channels {
			left += ch.cap.Inflight()
		}
		if left == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	idle(t, g.s)
	t.Logf("complete %d, refused %d, reported cuts %d", good.Load(), refused.Load(), cut.Load())
	if good.Load() == 0 {
		t.Fatal("nothing worked")
	}
}

func BenchmarkRun8K(b *testing.B) {
	s := stage(b, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{}, nil
	}, clock.Real{}, "a", "b")
	c, _ := protocol.ParseChat([]byte(`{"model":"pub","messages":[{"role":"user","content":"` + strings.Repeat("x", 31<<10) + `"}],"stream":true}`))
	w := httptest.NewRecorder()
	b.ReportAllocs()
	for b.Loop() {
		rc := reqctx.New("id", t0)
		rc.Req = c
		if err := s.Run(context.Background(), w, rc); err != nil {
			b.Fatal(err)
		}
		rc.Finish()
	}
}

// BUG-24: a request that began with the old table reaches a channel only after the reload. Its 401 is about the
// old key and must not rest the channel that has the new one.
func TestBUG24AnOldTableSaysNothingAboutTheNewKey(t *testing.T) {
	var s *Stage
	reloaded := false
	s = stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		if reloaded {
			return proxy.Failure{Status: 401}, &protocol.Error{Status: 502, Code: protocol.CodeUpstream} // channel b, old key
		}
		reloaded = true // the reload happens while the first attempt is out
		sp := specs(t, "a", "b")
		sp[1].APIKey = "new"
		if err := s.Load(sp, map[string][]string{"pub": {"a", "b"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
			t.Fatal(err)
		}
		return proxy.Failure{Status: 503}, &protocol.Error{Status: 502, Code: protocol.CodeUpstream}
	}, clock.NewFake(t0), "a", "b")
	rc := request(t, body)
	_ = s.Run(context.Background(), httptest.NewRecorder(), rc)
	rc.Finish()
	if len(rc.Decision.Attempts) != 2 {
		t.Fatalf("%+v", rc.Decision.Attempts)
	}
	if ok, until := ready(s, "b", "pub", t0); !ok {
		t.Fatalf("the new key rests until %v", until)
	}
	idle(t, s)
}
