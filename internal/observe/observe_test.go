package observe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/telemetry"
)

func newRec(t *testing.T) (*Recorder, *telemetry.Registry) {
	reg := telemetry.NewRegistry()
	return New(reg, nil, clock.Real{}, []string{"parse", "proxy"}), reg
}

func expo(reg *telemetry.Registry) string {
	var b bytes.Buffer
	reg.WriteText(&b)
	return b.String()
}

// A request refused at the front door has no parsed request and almost no marks: recording it must
// not panic and must count it.
func TestRejectedRequestIsRecorded(t *testing.T) {
	r, reg := newRec(t)
	rc := reqctx.New("id", time.Now())
	rc.Outcome = reqctx.Outcome{Status: 413, ErrorCode: "request_too_large", Stage: "server"}
	r.Done(rc)
	line := string(r.line(rc))
	if !strings.Contains(expo(reg), `tracer_requests_total{class="4xx",code="request_too_large"} 1`) {
		t.Fatal("not counted")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil || m["status"] != 413.0 {
		t.Fatalf("line %s", line)
	}
}

func TestClientGoneHasNoStatusClass(t *testing.T) {
	r, reg := newRec(t)
	rc := reqctx.New("id", time.Now())
	rc.Outcome = reqctx.Outcome{ErrorCode: "client_gone"}
	r.Done(rc)
	if !strings.Contains(expo(reg), `tracer_requests_total{class="none",code="client_gone"} 1`) {
		t.Fatal(expo(reg))
	}
}

func TestFullRequestLineAndMetrics(t *testing.T) {
	r, reg := newRec(t)
	t0 := time.Now()
	rc := reqctx.New("abc", t0)
	rc.ClientIP = netip.MustParseAddr("2001:db8::7")
	rc.Req = &protocol.Chat{Model: "qwen", Stream: true, Body: []byte(`{"messages":"secret words"}`)}
	at := func(m reqctx.Mark, ms int) { rc.Marks.Set(m, t0.Add(time.Duration(ms)*time.Millisecond)) }
	at(reqctx.Recv, 0)
	at(reqctx.BodyRead, 1)
	at(reqctx.UpSend, 2)
	at(reqctx.UpGetConn, 2)
	at(reqctx.UpEvent, 100)
	at(reqctx.ClFirst, 101)
	at(reqctx.ClContent, 150)
	at(reqctx.ClLast, 1150)
	rc.Outcome = reqctx.Outcome{Status: 200, Usage: protocol.Usage{PromptTokens: 9, CompletionTokens: 101}, UsageSource: "upstream"}
	rc.StageTime[0] = 20 * time.Microsecond
	r.Done(rc)
	line := string(r.line(rc))
	if strings.Contains(line, "secret") {
		t.Fatal("message text in the log line")
	}
	var m struct {
		ClientIP string             `json:"client_ip"`
		MS       map[string]float64 `json:"ms"`
	}
	json.Unmarshal([]byte(line), &m)
	ms := func(k string) int { return int(m.MS[k] + 0.5) } // a mark at the start instant is stored as 1 ns
	if m.ClientIP != "2001:db8::7" || ms("ttft") != 150 || ms("ttfb") != 101 || ms("tpot") != 10 || ms("overhead") != 2 {
		t.Fatalf("line %s", line)
	}
	e := expo(reg)
	for _, want := range []string{`tracer_tokens_total{kind="completion",source="upstream"} 101`, "tracer_ttft_seconds_count 1", `tracer_stage_seconds_count{stage="parse"} 1`} {
		if !strings.Contains(e, want) {
			t.Errorf("missing %s", want)
		}
	}
}

// The plaintext request log never carries what the user wrote or what came back (D-43): only the encrypted
// journal has the body and the answer. A new field that could hold text from the request or the answer fails here.
func TestTheLogLineHasNoBodyOrAnswer(t *testing.T) {
	allowedText := map[string]bool{"time": true, "id": true, "client_id": true, "client_ip": true, "model": true,
		"error_code": true, "ended_in": true, "upstream": true, "usage_source": true, "finish_reason": true,
		// a 16-digit hash (TestTheSessionIsAHash), a fixed word, a channel id from the owner's config
		"session": true, "session_from": true, "home": true}
	typ := reflect.TypeOf(logLine{})
	for i := range typ.NumField() {
		f := typ.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		for _, bad := range []string{"body", "answer", "message", "content", "prompt_text", "text"} {
			if strings.Contains(name, bad) {
				t.Errorf("log field %q looks like it carries user text", name)
			}
		}
		if (f.Type.Kind() == reflect.String || f.Type == reflect.TypeOf([]byte(nil))) && !allowedText[name] {
			t.Errorf("new text field %q in the log line: check it cannot carry the body or the answer, then list it here", name)
		}
	}
}

// The gateway's own time leaves out the providers' and the queue's: a request that waited 2 s in the queue, had
// a first attempt refused after 300 ms and was answered by the second, spent 0.3 ms of its own.
func TestOverheadLeavesOutFailedAttemptsAndTheQueue(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	m := reqctx.Marks{Start: t0}
	at := func(k reqctx.Mark, d time.Duration) { m.Set(k, t0.Add(d)) }
	at(reqctx.BodyRead, time.Millisecond)
	m.SetOnce(reqctx.UpSend, t0.Add(time.Millisecond+100*time.Microsecond+2*time.Second)) // after the queue
	at(reqctx.UpGetConn, time.Millisecond+100*time.Microsecond+2*time.Second)
	m.SetOnce(reqctx.UpSend, t0.Add(2400*time.Millisecond)) // the second attempt does not move it
	at(reqctx.UpGetConn, 2400*time.Millisecond)
	at(reqctx.UpEvent, 3*time.Second)
	at(reqctx.ClFirst, 3*time.Second+200*time.Microsecond)
	d, ok := overhead(&m, 2*time.Second)
	if !ok || d != 300*time.Microsecond {
		t.Fatalf("overhead %v %v, want 300µs", d, ok)
	}
	// Queued larger than in clamps to 0 rather than going negative.
	if d, ok := overhead(&m, 10*time.Second); !ok || d != 200*time.Microsecond {
		t.Fatalf("overhead clamped %v %v, want 200µs", d, ok)
	}
}

type memJournal struct{ recs [][]byte }

func (m *memJournal) Write(rec []byte) bool {
	cp := append([]byte(nil), rec...)
	m.recs = append(m.recs, cp)
	return true
}

func TestJournalBodyAndAnswerCapture(t *testing.T) {
	r, _ := newRec(t)
	t0 := time.Now()
	rc := reqctx.New("req-1", t0)
	// No-op when journal is nil.
	r.Body(rc, []byte(`{"hi":1}`))

	mj := &memJournal{}
	r.UseJournal(mj)
	rc.ClientIP = netip.MustParseAddr("198.51.100.4")
	rc.UserAgent = "test-agent"
	rc.Who = &reqctx.Principal{KeyID: 11, AccountID: 22}
	rc.Capture = 4
	rc.OnBody = r.Body
	rc.SetBody([]byte(`{"messages":[]}`), func() {})
	rc.Keep([]byte("hello world"))
	rc.Queued = 250 * time.Millisecond
	rc.Outcome = reqctx.Outcome{Status: 200}
	r.Done(rc)

	if len(mj.recs) != 2 {
		t.Fatalf("journal records = %d, want 2", len(mj.recs))
	}
	var reqRec map[string]any
	if err := json.Unmarshal(mj.recs[0], &reqRec); err != nil {
		t.Fatal(err)
	}
	if reqRec["type"] != "request" || reqRec["client_ip"] != "198.51.100.4" || reqRec["key_id"] != 11.0 || reqRec["account_id"] != 22.0 {
		t.Fatalf("request record: %s", mj.recs[0])
	}
	var ansRec map[string]any
	if err := json.Unmarshal(mj.recs[1], &ansRec); err != nil {
		t.Fatal(err)
	}
	if ansRec["type"] != "answer" || ansRec["answer"] != "hell" || ansRec["answer_cut"] != true {
		t.Fatalf("answer record: %s", mj.recs[1])
	}
	line := string(r.line(rc))
	if !strings.Contains(line, `"queue":250`) {
		t.Fatalf("missing queue ms in log line: %s", line)
	}
}

// BUG-99 (OP-3): early client_gone (before upstream headers arrive) and pre-send rejections left ms.overhead
// missing from the JSON log line, causing KeyError in log analyzers, while Prometheus tracer_overhead_seconds
// should still observe only complete round-trips (failed first).
func TestBUG99EarlyClientGoneAlwaysEmitsOverhead(t *testing.T) {
	r, reg := newRec(t)
	t0 := time.Unix(1_800_000_000, 0)

	// 1. Client disconnects while waiting for first upstream header (BodyRead and UpSend set, no UpEvent/ClFirst).
	rcEarly := reqctx.New("early-gone", t0)
	rcEarly.Marks.Set(reqctx.BodyRead, t0.Add(time.Millisecond))
	rcEarly.Marks.SetOnce(reqctx.UpSend, t0.Add(1500*time.Microsecond+10*time.Millisecond))
	rcEarly.Queued = 10 * time.Millisecond
	rcEarly.Outcome = reqctx.Outcome{Status: 0, ErrorCode: "client_gone", Stage: "proxy"}
	r.Done(rcEarly)

	var early struct {
		MS map[string]float64 `json:"ms"`
	}
	earlyLine := r.line(rcEarly)
	if err := json.Unmarshal(earlyLine, &early); err != nil {
		t.Fatal(err)
	}
	v, ok := early.MS["overhead"]
	if !ok {
		t.Fatalf("early client_gone missing ms.overhead: %s", earlyLine)
	}
	if v < 0.49 || v > 0.51 {
		t.Fatalf("early client_gone overhead = %v ms, want ~0.5 ms (%s)", v, earlyLine)
	}

	// 2. Client disconnects or request is refused before UpSend (no UpSend mark).
	rcPreSend := reqctx.New("pre-send", t0)
	rcPreSend.StageTime[0] = 250 * time.Microsecond
	rcPreSend.Outcome = reqctx.Outcome{Status: 0, ErrorCode: "client_gone", Stage: "parse"}
	r.Done(rcPreSend)

	var pre struct {
		MS map[string]float64 `json:"ms"`
	}
	preLine := r.line(rcPreSend)
	if err := json.Unmarshal(preLine, &pre); err != nil {
		t.Fatal(err)
	}
	if v, ok := pre.MS["overhead"]; !ok || v < 0.24 || v > 0.26 {
		t.Fatalf("pre-send overhead = %v (present=%v), want 0.25 (%s)", v, ok, preLine)
	}

	// 3. Direct zero-mark client_gone emits explicit 0 overhead.
	rcZero := reqctx.New("zero-mark", t0)
	rcZero.Outcome = reqctx.Outcome{ErrorCode: "client_gone"}
	r.Done(rcZero)

	var zero struct {
		MS map[string]float64 `json:"ms"`
	}
	zeroLine := r.line(rcZero)
	if err := json.Unmarshal(zeroLine, &zero); err != nil {
		t.Fatal(err)
	}
	if v, ok := zero.MS["overhead"]; !ok || v != 0 {
		t.Fatalf("zero-mark overhead = %v (present=%v), want 0 (%s)", v, ok, zeroLine)
	}

	// None of these partial requests may pollute the tracer_overhead_seconds histogram.
	if e := expo(reg); strings.Contains(e, "tracer_overhead_seconds_count") && !strings.Contains(e, "tracer_overhead_seconds_count 0") {
		t.Fatalf("incomplete requests should not be observed in histogram: %s", e)
	}
}

func TestBUG99ConcurrentRecorderOverheadRace(t *testing.T) {
	r, reg := newRec(t)
	const workers = 8
	const perWorker = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			t0 := time.Unix(1_800_000_000, int64(id)*1000)
			for j := 0; j < perWorker; j++ {
				rc := reqctx.New("req", t0)
				if j%2 == 0 {
					rc.Marks.Set(reqctx.BodyRead, t0.Add(time.Millisecond))
					rc.Marks.SetOnce(reqctx.UpSend, t0.Add(2*time.Millisecond))
					rc.Marks.Set(reqctx.UpEvent, t0.Add(10*time.Millisecond))
					rc.Marks.Set(reqctx.ClFirst, t0.Add(11*time.Millisecond))
					rc.Outcome = reqctx.Outcome{Status: 200}
				} else {
					rc.Marks.Set(reqctx.BodyRead, t0.Add(time.Millisecond))
					rc.Marks.SetOnce(reqctx.UpSend, t0.Add(2*time.Millisecond))
					rc.Outcome = reqctx.Outcome{Status: 0, ErrorCode: "client_gone", Stage: "proxy"}
				}
				r.Done(rc)
				var doc struct {
					MS map[string]float64 `json:"ms"`
				}
				if err := json.Unmarshal(r.line(rc), &doc); err != nil {
					errs <- err
					return
				}
				if _, ok := doc.MS["overhead"]; !ok {
					errs <- &json.SyntaxError{}
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	wantFull := workers * (perWorker / 2)
	if e := expo(reg); !strings.Contains(e, fmt.Sprintf("tracer_overhead_seconds_count %d\n", wantFull)) {
		t.Fatalf("unexpected histogram count (want %d): %s", wantFull, e)
	}
}

// The conversation key is logged as 16 hex digits of a hash, never text, with where it came from and its home;
// where the answer was served is counted as home, moved or none.
func TestTheSessionIsAHash(t *testing.T) {
	r, reg := newRec(t)
	served := func(session uint64, home, upstream string) string {
		rc := reqctx.New("id", time.Now())
		rc.Req = &protocol.Chat{Model: "m", Body: []byte(`{"messages":[{"role":"user","content":"secret words"}]}`)}
		rc.Decision.Session, rc.Decision.SessionFrom, rc.Decision.Home = session, "opening", home
		rc.Upstream = upstream
		rc.Outcome = reqctx.Outcome{Status: 200}
		r.Done(rc)
		return string(r.line(rc))
	}
	line := served(0xab, "a", "a")
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	if m["session"] != "00000000000000ab" || m["session_from"] != "opening" || m["home"] != "a" || strings.Contains(line, "secret") {
		t.Fatalf("line %s", line)
	}
	served(0xab, "a", "b")
	if l := served(0, "", "b"); strings.Contains(l, `"session"`) {
		t.Fatalf("no key, no session field: %s", l)
	}
	e := expo(reg)
	for _, want := range []string{`tracer_session_requests_total{placed="home"} 1`, `tracer_session_requests_total{placed="moved"} 1`, `tracer_session_requests_total{placed="none"} 1`} {
		if !strings.Contains(e, want) {
			t.Errorf("missing %s in\n%s", want, e)
		}
	}
}
