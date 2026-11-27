package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/telemetry"
)

// ---- fake upstream ----

type upstreamSeen struct {
	mu      sync.Mutex
	headers []http.Header
	bodies  []string
	served  atomic.Int64
}

func (u *upstreamSeen) record(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.headers = append(u.headers, r.Header.Clone())
	u.bodies = append(u.bodies, string(b))
	u.mu.Unlock()
	u.served.Add(1)
	return string(b)
}

func (u *upstreamSeen) last() (http.Header, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers[len(u.headers)-1], u.bodies[len(u.bodies)-1]
}

const (
	evRole    = `{"choices":[{"delta":{"role":"assistant","content":""}}],"usage":null}`
	evStop    = `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null}`
	evUsage   = `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`
	nonStream = `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`
)

func evContent(s string) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}],"usage":null}`, s)
}

// sse writes events with an optional delay between them.
func sse(w http.ResponseWriter, gap time.Duration, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		f.Flush()
		if gap > 0 {
			time.Sleep(gap)
		}
	}
}

// ---- gateway side: the proxy stage behind a minimal handler ----

type harness struct {
	t              *testing.T
	stage          *Sender
	upstream       *Upstream
	upstreamServer *httptest.Server
	mu             sync.Mutex
	failure        Failure // of the last request
	reg            *telemetry.Registry
	url            string
	up             *upstreamSeen
	done           chan *reqctx.RequestContext
}

func testTimeouts() Timeouts {
	return Timeouts{
		UpstreamHeader: 300 * time.Millisecond, FirstContent: 300 * time.Millisecond,
		IdleGap: 300 * time.Millisecond, ClientWrite: 300 * time.Millisecond,
		StreamTotal: 10 * time.Second, NonStreamTotal: 10 * time.Second,
		KeepAliveAfter: time.Hour, KeepAliveEvery: time.Hour,
	}
}

func newHarness(t *testing.T, upstream http.HandlerFunc, tweak func(*Sender)) *harness {
	t.Helper()
	h := &harness{t: t, up: &upstreamSeen{}, reg: telemetry.NewRegistry(), done: make(chan *reqctx.RequestContext, 100)}
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := h.up.record(r)
		r.Body = io.NopCloser(strings.NewReader(body)) // the fake upstream may read it again
		upstream(w, r)
	}))
	t.Cleanup(upSrv.Close)
	up, err := NewUpstream("fake", upSrv.URL, "upstream-secret-key", UpstreamOptions{MaxIdleConns: 64, IdleConnTimeout: time.Minute, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(up.CloseIdle)
	h.upstream = up
	h.upstreamServer = upSrv
	h.stage = &Sender{Clock: clock.Real{}, T: testTimeouts(), MaxResponseBytes: 1 << 20, SettleBytesPerToken: 4, M: NewMetrics(h.reg)}
	if tweak != nil {
		tweak(h.stage)
	}
	gw := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(gw.Close)
	h.url = gw.URL
	return h
}

// started tracks whether a status line was written, like the server's trackingWriter.
type started struct {
	http.ResponseWriter
	yes bool
}

func (s *started) WriteHeader(c int)           { s.yes = true; s.ResponseWriter.WriteHeader(c) }
func (s *started) Write(b []byte) (int, error) { s.yes = true; return s.ResponseWriter.Write(b) }
func (s *started) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (h *harness) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rc := reqctx.New("0123456789abcdef0123456789abcdef", time.Now())
	rc.Marks.Set(reqctx.Recv, time.Now())
	rc.SetBody(body, func() {})
	chat, perr := protocol.ParseChat(body)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	rc.Req = chat
	sw := &started{ResponseWriter: w}
	e := chat.Edit()
	e.Rewrite(protocol.Rewrite{IncludeUsage: true})
	failure, err := h.stage.Send(r.Context(), sw, rc, h.upstream, e.Build())
	h.mu.Lock()
	h.failure = failure
	h.mu.Unlock()
	var pe *protocol.Error
	if errors.As(err, &pe) {
		rc.Outcome.ErrorCode = pe.Code
		if !sw.yes {
			protocol.WriteError(w, pe)
		}
	} else if err != nil {
		rc.Outcome.ErrorCode = "client_gone"
	}
	h.done <- rc
}

func (h *harness) post(body string) *http.Response {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("Cookie", "session=abc")
	req.Header.Set("CF-Connecting-IP", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func (h *harness) result() *reqctx.RequestContext {
	select {
	case rc := <-h.done:
		return rc
	case <-time.After(5 * time.Second):
		h.t.Fatal("request did not finish")
		return nil
	}
}

const streamReq = `{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":true}`
const streamReqUsage = `{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":true,"stream_options":{"include_usage":true}}`
const plainReq = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`

func readEvents(t *testing.T, resp *http.Response) []string {
	t.Helper()
	defer resp.Body.Close()
	var out []string
	sr := protocol.NewSSEReader(resp.Body, nil)
	for {
		ev, err := sr.Next()
		if err != nil {
			return out
		}
		out = append(out, string(ev.Data))
	}
}

// ---- tests ----

func TestStreamRelayHidesForcedUsage(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		h := r
		_ = h
		sse(w, 0, evRole, evContent("Hel"), evContent("lo"), evStop, evUsage, "[DONE]")
	}, nil)
	resp := h.post(streamReq)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	events := readEvents(t, resp)
	rc := h.result()
	want := []string{evRole, evContent("Hel"), evContent("lo"), evStop, "[DONE]"}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s", strings.Join(events, "\n"))
	}
	if rc.Outcome.UsageSource != UsageUpstream || rc.Outcome.Usage.PromptTokens != 11 || rc.Outcome.FinishReason != "stop" {
		t.Fatalf("outcome %+v", rc.Outcome)
	}
	hdr, body := h.up.last()
	if !strings.Contains(body, `"stream_options":{"include_usage":true}`) {
		t.Fatalf("usage not forced upstream: %s", body)
	}
	if hdr.Get("Authorization") != "Bearer upstream-secret-key" || hdr.Get("Cookie") != "" ||
		hdr.Get("Cf-Connecting-Ip") != "" || hdr.Get("X-Request-Id") != rc.ID || hdr.Get("Accept-Encoding") != "identity" {
		t.Fatalf("upstream headers %v", hdr)
	}
	for _, m := range []reqctx.Mark{reqctx.UpConn, reqctx.UpFirst, reqctx.UpContent, reqctx.ClFirst, reqctx.ClContent, reqctx.UpLast, reqctx.ClLast} {
		if _, ok := rc.Marks.Get(m); !ok {
			t.Errorf("mark %s missing", m)
		}
	}
	first, _ := rc.Marks.Get(reqctx.ClFirst)
	content, _ := rc.Marks.Get(reqctx.ClContent)
	if content < first {
		t.Fatal("first content before first byte")
	}
	if rc.Body != nil {
		t.Fatal("body not released")
	}
}

func TestStreamForwardsUsageWhenAsked(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), evUsage, "[DONE]")
	}, nil)
	events := readEvents(t, h.post(streamReqUsage))
	h.result()
	if len(events) != 3 || events[1] != evUsage {
		t.Fatalf("events %q", events)
	}
	if _, body := h.up.last(); body != streamReqUsage {
		t.Fatalf("body changed although usage was already asked: %s", body)
	}
}

func TestNonStream(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, nonStream)
	}, nil)
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if resp.StatusCode != 200 || string(b) != nonStream || resp.ContentLength != int64(len(nonStream)) {
		t.Fatalf("status %d len %d body %s", resp.StatusCode, resp.ContentLength, b)
	}
	if rc.Outcome.Usage.CompletionTokens != 1 || rc.Outcome.FinishReason != "stop" || rc.Outcome.KeepAlive {
		t.Fatalf("outcome %+v", rc.Outcome)
	}
	if _, body := h.up.last(); body != plainReq {
		t.Fatalf("non-stream body changed: %s", body)
	}
}

func errCode(t *testing.T, resp *http.Response) (int, string, string) {
	t.Helper()
	defer resp.Body.Close()
	var e struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatalf("not an error body: %s", b)
	}
	return resp.StatusCode, e.Error.Code, e.Error.Message
}

func TestUpstreamStatusMapping(t *testing.T) {
	var status atomic.Int64
	var upURL string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		fmt.Fprintf(w, `{"error":{"message":"context too long for model at %s with key upstream-secret-key"}}`, upURL)
	}, nil)
	upURL = h.upstream.BaseURL
	cases := []struct {
		up         int
		wantStatus int
		wantCode   string
	}{
		{400, 400, "invalid_request"}, {404, 404, "model_not_found"}, {429, 429, "rate_limited"},
		{401, 502, "upstream_error"}, {500, 502, "upstream_error"}, {503, 502, "upstream_error"},
	}
	for _, c := range cases {
		status.Store(int64(c.up))
		for _, body := range []string{streamReq, plainReq} {
			st, code, msg := errCode(t, h.post(body))
			h.result()
			if st != c.wantStatus || code != c.wantCode {
				t.Errorf("upstream %d: got %d %s", c.up, st, code)
			}
			if strings.Contains(msg, "secret") || strings.Contains(msg, upURL) || strings.Contains(msg, h.upstream.host) {
				t.Errorf("upstream %d: message leaks: %q", c.up, msg)
			}
		}
	}
}

func TestUpstreamUnreachable(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens here now
	up, _ := NewUpstream("dead", "http://"+addr, "", UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second})
	h.upstream = up
	st, code, msg := errCode(t, h.post(streamReq))
	h.result()
	if st != 502 || code != "upstream_error" || strings.Contains(msg, addr) {
		t.Fatalf("%d %s %q", st, code, msg)
	}
}

func TestHeaderTimeoutOnlyForStreams(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond) // longer than the 300 ms header timeout
		if strings.Contains(h0body(r), `"stream":true`) {
			sse(w, 0, evContent("late"), "[DONE]")
			return
		}
		io.WriteString(w, nonStream)
	}, nil)
	st, code, _ := errCode(t, h.post(streamReq))
	h.result()
	if st != 504 || code != "upstream_timeout" {
		t.Fatalf("stream: %d %s", st, code)
	}
	// The same delay on a non-stream request is fine: its headers come only at the end.
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	h.result()
	if resp.StatusCode != 200 || string(b) != nonStream {
		t.Fatalf("non-stream killed by the header timeout: %d %s", resp.StatusCode, b)
	}
}

func h0body(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func lastEventError(t *testing.T, events []string) string {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("no events")
	}
	c, err := protocol.ClassifyChunk([]byte(events[len(events)-1]))
	if err != nil || c.Err == nil {
		t.Fatalf("last event is not an error: %q", events[len(events)-1])
	}
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	json.Unmarshal([]byte(events[len(events)-1]), &e)
	return e.Error.Code
}

func TestFirstContentTimeout(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evRole) // a role event, then nothing
		<-r.Context().Done()
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if code := lastEventError(t, events); code != "upstream_timeout" || rc.Outcome.ErrorCode != "upstream_timeout" {
		t.Fatalf("code %s outcome %+v", code, rc.Outcome)
	}
}

func TestIdleTimeoutAndEstimatedUsage(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), evContent("b"))
		<-r.Context().Done()
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if code := lastEventError(t, events); code != "upstream_timeout" {
		t.Fatalf("code %s", code)
	}
	if rc.Outcome.UsageSource != UsageEstimated || rc.Outcome.Usage.CompletionTokens != 2 ||
		rc.Outcome.Usage.PromptTokens != int64((len(streamReq)+3)/4) {
		t.Fatalf("usage %+v %s", rc.Outcome.Usage, rc.Outcome.UsageSource)
	}
}

func TestUpstreamCutMidStream(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a")) // handler returns: stream ends without [DONE]
	}, nil)
	events := readEvents(t, h.post(streamReq))
	h.result()
	if code := lastEventError(t, events); code != "upstream_error" {
		t.Fatalf("code %s events %q", code, events)
	}
}

func TestUpstreamErrorEventMidStream(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), `{"error":{"message":"engine overloaded"}}`)
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if code := lastEventError(t, events); code != "upstream_error" || !strings.Contains(events[len(events)-1], "engine overloaded") {
		t.Fatalf("events %q outcome %+v", events, rc.Outcome)
	}
}

func TestClientCancelAlwaysCancelsUpstream(t *testing.T) {
	var cancelled, started atomic.Int64
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for i := 0; ; i++ {
			select {
			case <-r.Context().Done():
				cancelled.Add(1)
				return
			case <-time.After(time.Millisecond):
			}
			fmt.Fprintf(w, "data: %s\n\n", evContent("x"))
			f.Flush()
		}
	}, func(s *Sender) { s.T.IdleGap = time.Minute; s.T.FirstContent = time.Minute })
	const n = 40
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", h.url, strings.NewReader(streamReq))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		// read a random number of events, then disconnect
		sr := protocol.NewSSEReader(resp.Body, nil)
		for k := rand.IntN(20); k > 0; k-- {
			sr.Next()
		}
		cancel()
		resp.Body.Close()
		h.result()
	}
	deadline := time.Now().Add(3 * time.Second)
	for cancelled.Load() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if cancelled.Load() != n || started.Load() != n {
		t.Fatalf("upstream cancelled %d of %d", cancelled.Load(), started.Load())
	}
}

func TestSlowClientIsCutAndUpstreamCancelled(t *testing.T) {
	var cancelled atomic.Bool
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		big := evContent(strings.Repeat("x", 32<<10))
		for {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", big); err != nil {
				break
			}
			w.(http.Flusher).Flush()
			if r.Context().Err() != nil {
				break
			}
		}
		cancelled.Store(true)
	}, func(s *Sender) { s.T.ClientWrite = 200 * time.Millisecond })
	// A raw client that sends the request and never reads the answer.
	addr := strings.TrimPrefix(h.url, "http://")
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(streamReq), streamReq)
	rc := h.result()
	if rc.Outcome.ErrorCode != "client_timeout" {
		t.Fatalf("outcome %+v", rc.Outcome)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !cancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !cancelled.Load() {
		t.Fatal("upstream kept generating for a client that stopped reading")
	}
}

func TestNonStreamKeepAlive(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, nonStream)
	}, func(s *Sender) {
		s.T.KeepAliveAfter = 30 * time.Millisecond
		s.T.KeepAliveEvery = 20 * time.Millisecond
	})
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if resp.StatusCode != 200 || !strings.HasPrefix(string(b), " ") || strings.TrimLeft(string(b), " ") != nonStream {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("clients cannot parse it: %v", err)
	}
	if !rc.Outcome.KeepAlive || h.stage.M.KeepAliveSpaces.Value() == 0 || rc.Outcome.Usage.PromptTokens != 5 {
		t.Fatalf("outcome %+v spaces %d", rc.Outcome, h.stage.M.KeepAliveSpaces.Value())
	}
}

func TestNonStreamKeepAliveThenError(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(500)
	}, func(s *Sender) {
		s.T.KeepAliveAfter = 30 * time.Millisecond
		s.T.KeepAliveEvery = 20 * time.Millisecond
	})
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	h.result()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(b, &e) != nil || e.Error.Code != "upstream_error" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	if h.stage.M.LateErrors.Value() != 1 {
		t.Fatal("late error not counted")
	}
}

func TestNonStreamResponseTooLarge(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"`+strings.Repeat("x", 2000)+`"}}]}`)
	}, func(s *Sender) { s.MaxResponseBytes = 1000 })
	st, code, _ := errCode(t, h.post(plainReq))
	h.result()
	if st != 502 || code != "upstream_error" {
		t.Fatalf("%d %s", st, code)
	}
}

func TestConnectionsAreReused(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), "[DONE]")
	}, nil)
	for i := 0; i < 5; i++ {
		readEvents(t, h.post(streamReq))
		h.result()
	}
	if h.stage.M.ConnNew.Value() != 1 || h.stage.M.ConnReused.Value() != 4 {
		t.Fatalf("new %d reused %d", h.stage.M.ConnNew.Value(), h.stage.M.ConnReused.Value())
	}
}

// TestKeepAliveRaceStress: the answer arrives at about the same moment the keep-alive timer fires,
// over and over with random timing. Every response must be one valid JSON document (spaces, then
// exactly one body), never two writers interleaved, never a race report.
func TestKeepAliveRaceStress(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(rand.IntN(4000)) * time.Microsecond)
		io.WriteString(w, nonStream)
	}, func(s *Sender) { s.T.KeepAliveAfter = 2 * time.Millisecond; s.T.KeepAliveEvery = time.Millisecond })
	for i := 0; i < 300; i++ {
		resp := h.post(plainReq)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		h.result()
		if resp.StatusCode != 200 || strings.TrimLeft(string(b), " ") != nonStream {
			t.Fatalf("round %d: status %d body %q", i, resp.StatusCode, b)
		}
	}
	t.Logf("keep-alive used in %d of 300 rounds", h.stage.M.KeepAlive.Value())
}

// TestPhaseTimerRaceStress: events arrive with gaps right around the idle limit, so the timer
// firing and an event arriving race constantly. Each stream must end either complete or with one
// error event, and the upstream must always be released.
func TestPhaseTimerRaceStress(t *testing.T) {
	var active atomic.Int64
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 4; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(3000+rand.IntN(2500)) * time.Microsecond): // 3–5.5 ms around the 5 ms limit
			}
			fmt.Fprintf(w, "data: %s\n\n", evContent("x"))
			w.(http.Flusher).Flush()
		}
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}, func(s *Sender) { s.T.IdleGap = 5 * time.Millisecond; s.T.FirstContent = 5 * time.Millisecond })
	completed, timedOut := 0, 0
	for i := 0; i < 200; i++ {
		events := readEvents(t, h.post(streamReq))
		rc := h.result()
		switch {
		case len(events) > 0 && events[len(events)-1] == "[DONE]":
			completed++
		case rc.Outcome.ErrorCode == "upstream_timeout":
			timedOut++
			if len(events) > 0 && lastEventError(t, events) != "upstream_timeout" {
				t.Fatalf("round %d: timed out without one error event: %q", i, events)
			}
		default:
			t.Fatalf("round %d: neither complete nor timed out: %+v %q", i, rc.Outcome, events)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if active.Load() != 0 {
		t.Fatalf("%d upstream handlers still running", active.Load())
	}
	if completed == 0 || timedOut == 0 {
		t.Fatalf("both outcomes must occur to exercise the race: completed %d, timed out %d", completed, timedOut)
	}
	t.Logf("completed %d, timed out %d", completed, timedOut)
}

// BUG-42: an aggregator (observed live on Command Code) may embed its upstream provider's JSON error string
// inside error.message; statusError echoed the raw escaped JSON instead of unwrapping the inner message.
func TestBUG42StatusErrorUnwrapsNestedJSONError(t *testing.T) {
	up := &Upstream{Name: "cc"}
	body := []byte(`{"error":{"message":"{\"error\":{\"message\":\"temperature must be a number between 0 and 2.\",\"type\":\"invalid_request_error\",\"code\":\"invalid_temperature\",\"param\":\"temperature\"}}"}}`)
	pe := statusError(http.StatusBadRequest, body, up)
	if pe.Status != http.StatusBadRequest || pe.Code != protocol.CodeInvalidRequest {
		t.Fatalf("unexpected error: %+v", pe)
	}
	if pe.Message != "temperature must be a number between 0 and 2." {
		t.Fatalf("message not unwrapped: %q", pe.Message)
	}
	// Plain non-error JSON in message stays intact.
	plain := statusError(http.StatusBadRequest, []byte(`{"error":{"message":"{\"a\":1}"}}`), up)
	if plain.Message != `{"a":1}` {
		t.Fatalf("non-error JSON altered: %q", plain.Message)
	}
}

// A non-stream answer cut half way: nothing of it reaches the client (it would be broken JSON), the client gets
// our error, and another place may still be judged (nothing was started).
func TestNonStreamAnswerCutHalfWay(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		io.WriteString(w, `{"choices":[{"message":{"content":"hal`)
		w.(http.Flusher).Flush()
		// returning with fewer bytes than announced closes the connection
	}, nil)
	st, code, msg := errCode(t, h.post(plainReq))
	h.result()
	if st != 502 || code != "upstream_error" || !strings.Contains(msg, "early") {
		t.Fatalf("%d %s %s", st, code, msg)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failure.Started {
		t.Fatal("a cut answer was reported as started: no other place could be tried")
	}
}

// Only the named headers are copied, and only values a session id needs: visible ASCII, at most 256 bytes.
func TestForwardHeadersCopiesOnlyNamedSaneValues(t *testing.T) {
	client := http.Header{}
	client.Set("X-Opencode-Session", "conv-1")
	client.Set("X-Long", strings.Repeat("a", 257))
	client.Set("X-Ctl", "a\x01b")
	client.Set("X-Utf", "é")
	client.Set("X-Not-Named", "v")
	h := http.Header{}
	forwardHeaders(h, client, []string{"x-opencode-session", "x-long", "x-ctl", "x-utf", "x-missing"})
	if len(h) != 1 || h.Get("X-Opencode-Session") != "conv-1" {
		t.Fatalf("forwarded %v", h)
	}
	forwardHeaders(h, nil, []string{"x-opencode-session"}) // no client headers (tests, internal calls)
}
