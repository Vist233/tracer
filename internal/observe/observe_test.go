package observe

import (
	"bytes"
	"encoding/json"
	"net/netip"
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
