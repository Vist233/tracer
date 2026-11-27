package observe

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"reflect"
	"strings"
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
		"error_code": true, "ended_in": true, "upstream": true, "usage_source": true, "finish_reason": true}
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
}
