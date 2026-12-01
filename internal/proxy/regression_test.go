package proxy

// Regression and corner-case tests. Each BUG-n test reproduces a defect found earlier and fails
// on the code before its fix.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// BUG-1: the keep-alive timer could fire before its own field was assigned. A zero delay makes
// the timer fire immediately, the worst case; under -race this reported a data race before the fix.
func TestBUG1KeepAliveFiresImmediately(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Millisecond)
		io.WriteString(w, nonStream)
	}, func(s *Sender) { s.T.KeepAliveAfter = 0; s.T.KeepAliveEvery = time.Millisecond })
	for i := 0; i < 100; i++ {
		resp := h.post(plainReq)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		h.result()
		if strings.TrimLeft(string(b), " ") != nonStream {
			t.Fatalf("round %d: %q", i, b)
		}
	}
}

func keepAliveStage(s *Sender) {
	s.T.KeepAliveAfter = 20 * time.Millisecond
	s.T.KeepAliveEvery = 10 * time.Millisecond
}

// BUG-11: a stream whose first event takes longer than the keep-alive delay gets status 200 and SSE
// comments first (so Cloudflare does not cut it), then the events; clients see only the events.
func TestBUG11StreamKeepAliveBeforeFirstEvent(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond) // a long prefill
		sse(w, 0, evContent("a"), evStop, "[DONE]")
	}, keepAliveStage)
	resp := h.post(streamReq)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if resp.StatusCode != 200 || !strings.HasPrefix(string(raw), ": keep-alive\n\n") {
		t.Fatalf("status %d body %q", resp.StatusCode, raw)
	}
	events := collectData(string(raw))
	if strings.Join(events, "|") != evContent("a")+"|"+evStop+"|[DONE]" {
		t.Fatalf("events %q", events)
	}
	if !rc.Outcome.KeepAlive || rc.Outcome.ErrorCode != "" {
		t.Fatalf("outcome %+v", rc.Outcome)
	}
}

// BUG-11, error side: once keep-alive has sent status 200, an upstream failure must arrive as an SSE
// error event, not as a JSON body glued after the comments.
func TestBUG11StreamKeepAliveThenUpstreamError(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(60 * time.Millisecond)
		w.WriteHeader(500)
	}, func(s *Sender) { keepAliveStage(s); s.T.UpstreamHeader = time.Second })
	resp := h.post(streamReq)
	events := readEvents(t, resp)
	h.result()
	if resp.StatusCode != 200 || len(events) != 1 || lastEventError(t, events) != "upstream_error" {
		t.Fatalf("status %d events %q", resp.StatusCode, events)
	}
	if h.stage.M.LateErrors.Value() != 1 {
		t.Fatal("late error not counted")
	}
}

// BUG-11: first-content timeout after keep-alive started → one SSE error event.
func TestBUG11StreamKeepAliveThenFirstContentTimeout(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}, func(s *Sender) { keepAliveStage(s); s.T.FirstContent = 80 * time.Millisecond })
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if len(events) != 1 || lastEventError(t, events) != "upstream_timeout" || rc.Outcome.ErrorCode != "upstream_timeout" {
		t.Fatalf("events %q outcome %+v", events, rc.Outcome)
	}
}

// collectData returns the data of each event in a raw SSE body (comments ignored, as clients do).
func collectData(raw string) []string {
	sr := protocol.NewSSEReader(strings.NewReader(raw), nil)
	var out []string
	for {
		ev, err := sr.Next()
		if err != nil {
			return out
		}
		out = append(out, string(ev.Data))
	}
}

// BUG-12: usage attached to the final content event must not swallow the event.
func TestBUG12UsageOnFinalContentEvent(t *testing.T) {
	last := `{"choices":[{"delta":{"content":"!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("Hi"), last, "[DONE]")
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if len(events) != 3 || events[1] != last {
		t.Fatalf("final chunk swallowed: %q", events)
	}
	if rc.Outcome.FinishReason != "stop" || rc.Outcome.UsageSource != UsageUpstream || rc.Outcome.Usage.TotalTokens != 7 {
		t.Fatalf("outcome %+v", rc.Outcome)
	}
}

// BUG-13: a 200 reply that is not an event stream is reported with the upstream's message.
func TestBUG13NonStreamReplyToStreamRequest(t *testing.T) {
	var body string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}, nil)
	body = `{"error":{"message":"model is loading"}}`
	if st, code, msg := errCode(t, h.post(streamReq)); st != 502 || code != "upstream_error" || msg != "model is loading" {
		t.Fatalf("%d %s %q", st, code, msg)
	}
	h.result()
	body = `{"something":"else"}`
	if st, _, msg := errCode(t, h.post(streamReq)); st != 502 || !strings.Contains(msg, "did not answer with a stream") {
		t.Fatalf("%d %q", st, msg)
	}
	h.result()
}

// BUG-14: upstream error text never reaches the client unsanitized, on any path.
func TestBUG14UpstreamErrorTextIsSanitizedEverywhere(t *testing.T) {
	var mode string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		leak := fmt.Sprintf(`{"error":{"message":"cannot reach http://%s (%s) with key upstream-secret-key"}}`, r.Host, strings.Split(r.Host, ":")[0])
		switch mode {
		case "mid-stream":
			sse(w, 0, evContent("a"), leak)
		case "first-event":
			sse(w, 0, leak)
		case "non-stream-200":
			io.WriteString(w, leak)
		}
	}, nil)
	check := func(text string) {
		t.Helper()
		for _, secret := range []string{"upstream-secret-key", h.upstream.host, h.upstream.hostname} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaks %q: %s", mode, secret, text)
			}
		}
		if !strings.Contains(text, "[upstream]") {
			t.Fatalf("%s: message not passed through sanitized: %s", mode, text)
		}
	}
	mode = "mid-stream"
	events := readEvents(t, h.post(streamReq))
	h.result()
	check(events[len(events)-1])

	mode = "first-event"
	_, _, msg := errCode(t, h.post(streamReq))
	h.result()
	check(msg)

	mode = "non-stream-200"
	st, code, msg := errCode(t, h.post(plainReq))
	h.result()
	if st != 502 || code != "upstream_error" {
		t.Fatalf("non-stream 200 error: %d %s", st, code)
	}
	check(msg)
}

func TestOversizedUpstreamEventIsNamed(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), evContent(strings.Repeat("x", protocol.MaxEventBytes)))
	}, nil)
	resp := h.post(streamReq)
	status := resp.StatusCode
	events := readEvents(t, resp)
	h.result()
	if len(events) == 0 {
		t.Fatalf("status %d and no events at all (failed twice on a busy Colab machine, 2026-12-01)", status)
	}
	if !strings.Contains(events[len(events)-1], "larger than 1 MB") {
		t.Fatalf("last event %q", events[len(events)-1])
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://198.51.100.1/elsewhere", http.StatusFound)
	}, nil)
	st, code, msg := errCode(t, h.post(streamReq))
	h.result()
	if st != 502 || code != "upstream_error" || strings.Contains(msg, "198.51.100.1") {
		t.Fatalf("%d %s %q", st, code, msg)
	}
}

func TestNonStreamInvalidJSONIsForwardedWithEstimatedUsage(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "not json at all") }, nil)
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if resp.StatusCode != 200 || string(b) != "not json at all" || rc.Outcome.UsageSource != UsageEstimated {
		t.Fatalf("status %d body %q outcome %+v", resp.StatusCode, b, rc.Outcome)
	}
}

func TestStreamWithoutDoneAfterFinishIsComplete(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, evContent("a"), evStop) // ends with a finish reason but no [DONE]
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if rc.Outcome.ErrorCode != "" || len(events) != 2 {
		t.Fatalf("events %q outcome %+v", events, rc.Outcome)
	}
}

func TestEmptyAndInvalidEventsAreForwarded(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data:\n\ndata: {broken\n\n")
		sse(w, 0, evContent("a"), "[DONE]")
	}, nil)
	events := readEvents(t, h.post(streamReq))
	h.result()
	if len(events) != 4 || events[0] != "" || events[1] != "{broken" {
		t.Fatalf("events %q", events)
	}
	if h.stage.M.InvalidEvents.Value() != 2 {
		t.Fatalf("invalid events counted %d", h.stage.M.InvalidEvents.Value())
	}
}

func TestMultipleChoicesAndToolCalls(t *testing.T) {
	tool := `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{\"usage\":{}}"}}]}}]}`
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, tool, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, evUsage, "[DONE]")
	}, nil)
	events := readEvents(t, h.post(streamReq))
	rc := h.result()
	if len(events) != 3 || events[0] != tool || rc.Outcome.FinishReason != "tool_calls" || rc.Outcome.Usage.PromptTokens != 11 {
		t.Fatalf("events %q outcome %+v", events, rc.Outcome)
	}
	var v map[string]any
	if json.Unmarshal([]byte(events[0]), &v) != nil {
		t.Fatal("tool event changed")
	}
}

// failingWriter fails every write the way a connection would.
type failingWriter struct {
	http.ResponseWriter
	err error
}

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }
func (f failingWriter) FlushError() error         { return f.err }

// BUG-16 (stress run): a client disconnect first seen as a failed write was recorded as
// client_timeout. Only an expired deadline is a timeout.
func TestBUG16DisconnectIsNotAClientTimeout(t *testing.T) {
	for _, c := range []struct {
		err  error
		gone bool
	}{
		{&net.OpError{Op: "write", Err: syscall.EPIPE}, true},
		{&net.OpError{Op: "write", Err: syscall.ECONNRESET}, true},
		{&net.OpError{Op: "write", Err: os.ErrDeadlineExceeded}, false},
	} {
		w := failingWriter{httptest.NewRecorder(), c.err}
		cancelled := false
		r := &relay{s: &call{Sender: &Sender{T: Timeouts{ClientWrite: time.Second}}}, w: w, rcw: http.NewResponseController(w),
			cancel: func(error) { cancelled = true }}
		err := r.write(func() error { _, err := w.Write(nil); return err })
		var pe *protocol.Error
		if errors.Is(err, protocol.ErrClientGone) != c.gone || errors.As(err, &pe) == c.gone || !cancelled {
			t.Errorf("%v → %v (cancelled %v)", c.err, err, cancelled)
		}
	}
}

// BUG-17: the upstream sends a role-only event at once, then a long prefill. The client must see
// keep-alive comments between them, the events must stay intact, and it counts as one request.
func TestBUG17KeepAliveAfterARoleOnlyEvent(t *testing.T) {
	role := `{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, 0, role)
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		sse(w, 0, evContent("a"), evStop, "[DONE]")
	}, keepAliveStage)
	resp := h.post(streamReq)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if i, j := strings.Index(string(raw), ": keep-alive"), strings.Index(string(raw), evContent("a")); i < 0 || j < i {
		t.Fatalf("body %q", raw)
	}
	if got := strings.Join(collectData(string(raw)), "|"); got != role+"|"+evContent("a")+"|"+evStop+"|[DONE]" {
		t.Fatalf("events %q", got)
	}
	if h.stage.M.KeepAlive.Value() != 1 || !rc.Outcome.KeepAlive || rc.Outcome.ErrorCode != "" {
		t.Fatalf("keep-alive requests %d outcome %+v", h.stage.M.KeepAlive.Value(), rc.Outcome)
	}
}

// BUG-17, race side: keep-alive restarts on every event before content while it is firing.
func TestBUG17KeepAliveRestartStress(t *testing.T) {
	role := `{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		for range 60 {
			sse(w, 0, role)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
		sse(w, 0, evContent("a"), evStop, "[DONE]")
	}, func(s *Sender) { s.T.KeepAliveAfter = 2 * time.Millisecond; s.T.KeepAliveEvery = time.Millisecond })
	resp := h.post(streamReq)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	h.result()
	if n := len(collectData(string(raw))); n != 63 {
		t.Fatalf("%d events of 63", n)
	}
}

// BUG-18: headers at once, blank lines, the answer later (DeepSeek under load). Spaces must reach the
// client while the body is pending, and the answer must still be valid JSON.
func TestBUG18NonStreamKeepAliveUntilTheBodyIsComplete(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(120 * time.Millisecond)
		io.WriteString(w, nonStream)
	}, func(s *Sender) {
		s.T.KeepAliveAfter = 30 * time.Millisecond
		s.T.KeepAliveEvery = 20 * time.Millisecond
	})
	resp := h.post(plainReq)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	rc := h.result()
	if !strings.HasPrefix(string(b), " ") || strings.TrimSpace(string(b)) != nonStream || !rc.Outcome.KeepAlive {
		t.Fatalf("body %q outcome %+v", b, rc.Outcome)
	}
}

// BUG-19: waiting for a slow answer is not the gateway's own time, stream or not.
func TestBUG19OverheadMarksExcludeTheUpstream(t *testing.T) {
	for _, body := range []string{streamReq, plainReq} {
		h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", map[bool]string{true: "text/event-stream", false: "application/json"}[body == streamReq])
			w.(http.Flusher).Flush()
			time.Sleep(150 * time.Millisecond)
			if body == streamReq {
				sse(w, 0, evContent("a"), evStop, "[DONE]")
			} else {
				io.WriteString(w, nonStream)
			}
		}, nil)
		resp := h.post(body)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		rc := h.result()
		d, ok := rc.Marks.Between(reqctx.UpEvent, reqctx.ClFirst)
		if !ok || d > 100*time.Millisecond {
			t.Errorf("%s: out %v %v", body, d, ok)
		}
		if _, ok := rc.Marks.Between(reqctx.UpGetConn, reqctx.UpConn); !ok {
			t.Error("connection marks missing")
		}
	}
}

// Command Code sends a running usage on every event: the last one wins, and a stream that is cut
// keeps it as a partial count instead of claiming it is exact.
func TestRunningUsageOnEveryEvent(t *testing.T) {
	ev := func(n int, finish string) string {
		return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":%s}],"usage":{"prompt_tokens":7,"completion_tokens":%d,"total_tokens":9,"prompt_tokens_details":null}}`, finish, n)
	}
	for _, cut := range []bool{false, true} {
		h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
			sse(w, 0, ev(1, "null"), ev(6, "null"))
			if !cut {
				sse(w, 0, ev(9, `"stop"`), "[DONE]")
			}
		}, nil)
		readEvents(t, h.post(streamReq))
		o := h.result().Outcome
		want, src := int64(9), UsageUpstream
		if cut {
			want, src = 6, UsagePartial
		}
		if o.Usage.CompletionTokens != want || o.UsageSource != src {
			t.Errorf("cut %v: %+v", cut, o)
		}
	}
}

// The body is made of pieces, so the transport must be able to read it again: a pooled connection that the
// upstream closed meanwhile is replaced by a new one without the client noticing.
func TestPooledConnectionClosedByTheUpstream(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !json.Valid(b) || int64(len(b)) != r.ContentLength {
			t.Errorf("body %q length %d", b, r.ContentLength)
		}
		io.WriteString(w, nonStream)
	}, nil)
	good := 0
	for range 40 {
		resp := h.post(plainReq)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		h.result()
		if resp.StatusCode == 200 { // 502 only when the close is seen after the request was already written
			good++
		}
		h.upstreamServer.CloseClientConnections()
	}
	if good < 20 {
		t.Fatalf("%d of 40 answered", good)
	}
}

// Scrub keeps a failure body for the failure log without the upstream's key or address, and bounded.
func TestScrubRemovesKeyAndAddressAndBounds(t *testing.T) {
	up, err := NewUpstream("a", "https://api.example.test:8443", "sk-secret-key-0123456789", UpstreamOptions{}) // secret-scan: fake
	if err != nil {
		t.Fatal(err)
	}
	got := up.Scrub([]byte("key sk-secret-key-0123456789 at https://api.example.test:8443/v1 on api.example.test:8443 and api.example.test")) // secret-scan: fake
	if strings.Contains(got, "secret") || strings.Contains(got, "example") {
		t.Fatalf("scrubbed: %q", got)
	}
	if long := up.Scrub([]byte(strings.Repeat("x", 3*SaidLimit))); len(long) != SaidLimit {
		t.Fatalf("length %d, want %d", len(long), SaidLimit)
	}
}
