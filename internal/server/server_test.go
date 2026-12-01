package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// handlerFunc adapts a function to Handler.
type handlerFunc func(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext)

func (f handlerFunc) Serve(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
	f(ctx, w, rc)
}

// echo answers with the body length, like a finished pipeline would answer with a response.
var echo = handlerFunc(func(_ context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
	n := len(rc.Body)
	rc.Finish()
	fmt.Fprintf(w, "%d", n)
})

func testConfig() config.Config {
	cfg := config.Default()
	cfg.Listen = config.Listen{Public: "127.0.0.1:0", Admin: "127.0.0.1:0", Ops: "127.0.0.1:0"}
	cfg.Timeouts.ClientHeader = config.D(300 * time.Millisecond)
	cfg.Timeouts.ClientBody = config.D(300 * time.Millisecond)
	cfg.Timeouts.Drain = config.D(500 * time.Millisecond)
	cfg.Limits.MaxBodyBytes = 1 << 20
	cfg.TrustedProxies = []string{"10.0.0.0/8"}
	return cfg
}

type harness struct {
	s       *Server
	public  string
	ops     string
	mu      sync.Mutex
	done    []*reqctx.RequestContext
	stopped bool
}

func start(t *testing.T, cfg config.Config, h Handler) *harness {
	t.Helper()
	hs := &harness{}
	s, err := New(Options{Config: cfg, Chat: h, OnDone: func(rc *reqctx.RequestContext) {
		hs.mu.Lock()
		hs.done = append(hs.done, rc)
		hs.mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	hs.s = s
	hs.public, _, hs.ops = s.Addrs()
	t.Cleanup(func() {
		if !hs.stopped {
			_ = s.Shutdown()
		}
	})
	return hs
}

func (h *harness) post(t *testing.T, body string) *http.Response {
	t.Helper()
	resp, err := http.Post("http://"+h.public+pathChat, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("status %d, body not an error JSON: %v", resp.StatusCode, err)
	}
	return e.Error.Code
}

func TestHappyPathIdsAndBody(t *testing.T) {
	h := start(t, testConfig(), echo)
	req, _ := http.NewRequest("POST", "http://"+h.public+pathChat, strings.NewReader(`{"model":"m"}`))
	req.Header.Set("x-request-id", "client-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "13" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	id := resp.Header.Get("x-request-id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Fatalf("request id %q", id)
	}
	if resp.Header.Get("x-client-request-id") != "client-123" {
		t.Fatal("client id not echoed")
	}
	if resp.ProtoMajor != 1 {
		t.Fatalf("protocol %s", resp.Proto)
	}
	if h.s.BodyBytes() != 0 || h.s.OpenRequests() != 0 {
		t.Fatalf("leaked: body bytes %d open %d", h.s.BodyBytes(), h.s.OpenRequests())
	}
}

func TestIDsAreTimeOrderedAndUnique(t *testing.T) {
	c := clock.NewFake(time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC))
	prev := ""
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		if i%10 == 0 {
			c.Advance(time.Millisecond)
		}
		id := newID(c.Now())
		if seen[id] {
			t.Fatal("duplicate id")
		}
		seen[id] = true
		if i%10 == 0 && id <= prev {
			t.Fatalf("not time-ordered: %s after %s", id, prev)
		}
		prev = id
	}
}

func TestSanitizeClientID(t *testing.T) {
	for in, want := range map[string]string{
		"abc-123":                "abc-123",
		"has space":              "",
		"new\nline":              "",
		strings.Repeat("x", 129): "",
		"é":                      "",
		"":                       "",
		"req_01J9Z8-ok.v2:3/4":   "req_01J9Z8-ok.v2:3/4",
	} {
		if got := sanitizeClientID(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRoutes(t *testing.T) {
	h := start(t, testConfig(), echo)
	resp, _ := http.Get("http://" + h.public + "/v1/unknown")
	if resp.StatusCode != 404 || errorCode(t, resp) != "not_found" {
		t.Fatal("unknown path")
	}
	resp, _ = http.Get("http://" + h.public + pathChat)
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != "POST" || errorCode(t, resp) != "method_not_allowed" {
		t.Fatal("wrong method")
	}
}

func TestBodyTooLarge(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxBodyBytes = 1000
	h := start(t, cfg, echo)

	// Announced too large: refused before reading.
	if resp := h.post(t, strings.Repeat("x", 1001)); resp.StatusCode != 413 || errorCode(t, resp) != "request_too_large" {
		t.Fatal("content-length over the limit")
	}
	// Chunked (no Content-Length), discovered while reading.
	pr, pw := io.Pipe()
	go func() { pw.Write([]byte(strings.Repeat("y", 5000))); pw.Close() }()
	resp, err := http.Post("http://"+h.public+pathChat, "application/json", pr)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 413 || errorCode(t, resp) != "request_too_large" {
		t.Fatalf("chunked over the limit: %d", resp.StatusCode)
	}
	// Exactly at the limit is fine.
	if resp := h.post(t, strings.Repeat("z", 1000)); resp.StatusCode != 200 {
		t.Fatalf("at the limit: %d", resp.StatusCode)
	}
	if h.s.BodyBytes() != 0 {
		t.Fatalf("budget leaked %d bytes", h.s.BodyBytes())
	}
}

func TestChunkedBodyGrows(t *testing.T) {
	h := start(t, testConfig(), echo)
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < 10; i++ {
			pw.Write([]byte(strings.Repeat("a", 10_000)))
		}
		pw.Close()
	}()
	resp, err := http.Post("http://"+h.public+pathChat, "application/json", pr)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "100000" || h.s.BodyBytes() != 0 {
		t.Fatalf("body %q, budget %d", b, h.s.BodyBytes())
	}
}

// rawConn opens a TCP connection and writes s.
func rawConn(t *testing.T, addr, s string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := c.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSlowHeadersAreCut(t *testing.T) {
	h := start(t, testConfig(), echo)
	c := rawConn(t, h.public, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n") // never finishes
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	t0 := time.Now()
	_, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("connection not closed by the server: %v", err)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("cut after %v", d)
	}
}

func TestSlowBodyGets408(t *testing.T) {
	h := start(t, testConfig(), echo)
	c := rawConn(t, h.public, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{\"a\":")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 408 || errorCode(t, resp) != "request_timeout" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// blocker holds every request until release is closed, so tests can fill the caps.
type blocker struct {
	entered chan struct{}
	release chan struct{}
}

func newBlocker() *blocker {
	return &blocker{entered: make(chan struct{}, 100), release: make(chan struct{})}
}

func (b *blocker) Serve(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
	b.entered <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	rc.Finish()
	w.Write([]byte("done"))
}

func TestOpenRequestCap(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxOpenRequests = 2
	b := newBlocker()
	h := start(t, cfg, b)
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { resp := h.post(t, "{}"); resp.Body.Close(); results <- resp.StatusCode }()
		<-b.entered
	}
	resp := h.post(t, "{}")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || errorCode(t, resp) != "overloaded" {
		t.Fatalf("third request: %d", resp.StatusCode)
	}
	close(b.release)
	for i := 0; i < 2; i++ {
		if c := <-results; c != 200 {
			t.Fatalf("held request: %d", c)
		}
	}
	if resp := h.post(t, "{}"); resp.StatusCode != 200 {
		t.Fatal("cap not released")
	}
}

func TestBodyBudget(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxBodyBytes = 1000
	cfg.Limits.BodyBudgetBytes = 1500
	b := newBlocker()
	h := start(t, cfg, b)
	first := make(chan int, 1)
	go func() { resp := h.post(t, strings.Repeat("a", 800)); resp.Body.Close(); first <- resp.StatusCode }()
	<-b.entered
	if got := h.s.BodyBytes(); got != 800 {
		t.Fatalf("budget used %d, want 800", got)
	}
	resp := h.post(t, strings.Repeat("b", 800))
	if resp.StatusCode != 503 || errorCode(t, resp) != "overloaded" {
		t.Fatalf("second request: %d", resp.StatusCode)
	}
	// 600 fits next to 800: it is admitted (and held by the blocker until release).
	third := make(chan int, 1)
	go func() { resp := h.post(t, strings.Repeat("c", 600)); resp.Body.Close(); third <- resp.StatusCode }()
	<-b.entered
	if got := h.s.BodyBytes(); got != 1400 {
		t.Fatalf("budget used %d, want 1400", got)
	}
	close(b.release)
	if a, c := <-first, <-third; a != 200 || c != 200 {
		t.Fatalf("held requests: %d %d", a, c)
	}
	waitFor(t, func() bool { return h.s.BodyBytes() == 0 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPanicIs500ForThatRequestOnly(t *testing.T) {
	var calls int
	var mu sync.Mutex
	h := start(t, testConfig(), handlerFunc(func(_ context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			panic("bug")
		}
		rc.Finish()
		w.Write([]byte("ok"))
	}))
	resp := h.post(t, "{}")
	if resp.StatusCode != 500 || errorCode(t, resp) != "internal_error" {
		t.Fatalf("panicking request: %d", resp.StatusCode)
	}
	if resp := h.post(t, "{}"); resp.StatusCode != 200 {
		t.Fatalf("next request: %d", resp.StatusCode)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done[0].Outcome.ErrorCode != "internal_error" || h.s.BodyBytes() != 0 {
		t.Fatalf("outcome %+v budget %d", h.done[0].Outcome, h.s.BodyBytes())
	}
}

func TestClientIPTrust(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2400:cb00::/32")}
	cases := []struct{ peer, header, want string }{
		{"10.1.2.3:5000", "203.0.113.7", "203.0.113.7"},      // trusted proxy: header believed
		{"198.51.100.9:5000", "203.0.113.7", "198.51.100.9"}, // untrusted peer: header ignored
		{"10.1.2.3:5000", "not-an-ip", "10.1.2.3"},           // garbage header: peer
		{"10.1.2.3:5000", "", "10.1.2.3"},                    // no header: peer
		{"[2400:cb00::1]:443", "2001:db8::5", "2001:db8::5"}, // IPv6 proxy
		{"[::ffff:10.1.2.3]:80", "203.0.113.8", "203.0.113.8"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("POST", pathChat, nil)
		r.RemoteAddr = tc.peer
		if tc.header != "" {
			r.Header.Set("CF-Connecting-IP", tc.header)
		}
		if got := clientIP(r, trusted).String(); got != tc.want {
			t.Errorf("peer %s header %q: got %s, want %s", tc.peer, tc.header, got, tc.want)
		}
	}
}

func TestDrainLetsOpenStreamsFinish(t *testing.T) {
	b := newBlocker()
	h := start(t, testConfig(), b)
	result := make(chan string, 1)
	go func() {
		resp := h.post(t, "{}")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		result <- string(body)
	}()
	<-b.entered

	shut := make(chan error, 1)
	go func() { shut <- h.s.Shutdown() }()
	h.stopped = true
	waitFor(t, func() bool {
		resp, err := http.Get("http://" + h.ops + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 503
	})
	if _, err := net.DialTimeout("tcp", h.public, 200*time.Millisecond); err == nil {
		// The listener closes right after readyz flips; allow a moment.
		waitFor(t, func() bool {
			c, err := net.DialTimeout("tcp", h.public, 100*time.Millisecond)
			if err == nil {
				c.Close()
			}
			return err != nil
		})
	}
	close(b.release) // the stream finishes inside the drain window
	if got := <-result; got != "done" {
		t.Fatalf("stream body %q", got)
	}
	if err := <-shut; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestDrainDeadlineCancelsStragglers(t *testing.T) {
	b := newBlocker() // never released: only cancellation ends it
	h := start(t, testConfig(), b)
	go func() {
		resp, err := http.Post("http://"+h.public+pathChat, "application/json", strings.NewReader("{}"))
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-b.entered
	t0 := time.Now()
	h.stopped = true
	if err := h.s.Shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	d := time.Since(t0)
	if d < 500*time.Millisecond || d > 2*time.Second {
		t.Fatalf("shutdown took %v, want about the 500ms drain", d)
	}
	waitFor(t, func() bool { return h.s.OpenRequests() == 0 })
}

// TestBudgetUnderChaos: many clients at once, random body sizes, chunked and sized uploads, some
// disconnecting halfway through the body. The shared counters must never exceed their limits,
// never go negative, and return to zero.
func TestBudgetUnderChaos(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxBodyBytes = 64 << 10
	cfg.Limits.BodyBudgetBytes = 256 << 10 // a handful of large bodies at once
	cfg.Limits.MaxOpenRequests = 50
	// The CPU guard is tested on its own (overload_test.go). Here it would shed every request with 503 before its
	// body is read when the test machine is busy (two of four -cpu 1 runs on Colab, 2026-12-01: no 413, peak 0).
	cfg.Limits.MaxSchedDelay = 0
	h := start(t, cfg, handlerFunc(func(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
		select { // hold the body a little so requests overlap
		case <-time.After(time.Duration(len(rc.Body)%7) * time.Millisecond):
		case <-ctx.Done():
		}
		rc.Finish()
		w.Write([]byte("ok"))
	}))

	var maxSeen, minSeen atomic.Int64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			b := h.s.BodyBytes()
			if b > maxSeen.Load() {
				maxSeen.Store(b)
			}
			if b < minSeen.Load() {
				minSeen.Store(b)
			}
		}
	}()

	var wg sync.WaitGroup
	var codes sync.Map
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			size := 1 + (i*7919)%(70<<10) // some over the 64 KB limit
			body := strings.Repeat("x", size)
			switch i % 4 {
			case 0: // abandon halfway through the upload
				c, err := net.Dial("tcp", h.public)
				if err != nil {
					return
				}
				fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", size, body[:size/2])
				time.Sleep(time.Millisecond)
				c.Close()
				return
			case 1: // chunked, length unknown in advance
				pr, pw := io.Pipe()
				go func() { pw.Write([]byte(body)); pw.Close() }()
				resp, err := http.Post("http://"+h.public+pathChat, "application/json", pr)
				if err == nil {
					codes.Store(resp.StatusCode, true)
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			default:
				resp, err := http.Post("http://"+h.public+pathChat, "application/json", strings.NewReader(body))
				if err == nil {
					codes.Store(resp.StatusCode, true)
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		}()
	}
	wg.Wait()
	waitFor(t, func() bool { return h.s.BodyBytes() == 0 && h.s.OpenRequests() == 0 })
	close(stop)

	if maxSeen.Load() > cfg.Limits.BodyBudgetBytes || minSeen.Load() < 0 {
		t.Fatalf("budget left its bounds: max %d (limit %d), min %d", maxSeen.Load(), cfg.Limits.BodyBudgetBytes, minSeen.Load())
	}
	var seen []int
	codes.Range(func(k, _ any) bool { seen = append(seen, k.(int)); return true })
	sort.Ints(seen)
	for _, c := range []int{200, 413, 503} {
		if _, ok := codes.Load(c); !ok {
			t.Errorf("never saw status %d: the test did not exercise that path (saw %v)", c, seen)
		}
	}
	t.Logf("peak body bytes %d of %d", maxSeen.Load(), cfg.Limits.BodyBudgetBytes)
}

// TestCasAddNeverOvershoots hammers the shared counter directly: it must never read above the
// limit, and every successful add must be matched by exactly the bytes accounted.
func TestCasAddNeverOvershoots(t *testing.T) {
	var v atomic.Int64
	const limit = 1000
	var granted atomic.Int64
	stop := make(chan struct{})
	var bad atomic.Bool
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				if v.Load() > limit {
					bad.Store(true)
				}
			}
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20000; i++ {
				n := int64(1 + (i*g)%300)
				if casAdd(&v, n, limit) {
					granted.Add(1)
					v.Add(-n)
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	if bad.Load() || v.Load() != 0 || granted.Load() == 0 {
		t.Fatalf("overshoot %v, final %d, granted %d", bad.Load(), v.Load(), granted.Load())
	}
}

// P4-3: a request with a wrong key is refused from its headers; its body is never read. The headers announce
// 8 MB and no body follows: a server that read the body would wait for the body timeout and answer 408.
func TestAWrongKeyReadsNoBody(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxBodyBytes = 16 << 20
	hs := &harness{}
	s, err := New(Options{Config: cfg, Chat: handlerFunc(func(context.Context, http.ResponseWriter, *reqctx.RequestContext) {
		t.Error("a refused request reached the handler")
	}), Auth: func(h http.Header, _ time.Time) (*reqctx.Principal, *protocol.Error) {
		if h.Get("Authorization") == "Bearer good" {
			return &reqctx.Principal{KeyID: 1}, nil
		}
		return nil, &protocol.Error{Status: 401, Code: protocol.CodeInvalidAPIKey, Message: "no"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	hs.public, _, _ = s.Addrs()
	for i := range 200 {
		t0 := time.Now()
		c := rawConn(t, hs.public, "POST "+pathChat+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer wrong\r\nContent-Type: application/json\r\nContent-Length: 8388608\r\n\r\n")
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || !strings.Contains(line, " 401 ") {
			t.Fatalf("%d: %q %v", i, line, err)
		}
		if d := time.Since(t0); d > 200*time.Millisecond { // the body timeout is 300 ms
			t.Fatalf("%d: answered after %v: the server waited for the body", i, d)
		}
		c.Close()
	}
	if s.BodyBytes() != 0 {
		t.Fatalf("body budget holds %d bytes", s.BodyBytes())
	}
}

// A start that fails on a later listener closes the ones it already bound: a retry (or the next process) can
// bind them, and nothing is served by a gateway that reported failure.
func TestAFailedStartReleasesTheListenersItBound(t *testing.T) {
	free := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return ln.Addr().String()
	}
	for _, which := range []string{"admin", "ops"} {
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg := testConfig()
		cfg.Listen = config.Listen{Public: free(), Admin: free(), Ops: free()}
		if which == "admin" {
			cfg.Listen.Admin = busy.Addr().String()
		} else {
			cfg.Listen.Ops = busy.Addr().String()
		}
		s, err := New(Options{Config: cfg, Chat: echo})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err == nil || !strings.Contains(err.Error(), which) {
			t.Fatalf("%s busy: %v", which, err)
		}
		busy.Close()
		bound := []string{cfg.Listen.Public}
		if which == "ops" {
			bound = append(bound, cfg.Listen.Admin)
		}
		for _, addr := range bound {
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatalf("%s busy: %s is still held after the failed start: %v", which, addr, err)
			}
			ln.Close()
		}
	}
}
