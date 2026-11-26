package parse

import (
	"context"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

func run(body string) (*reqctx.RequestContext, error) {
	rc := reqctx.New("id", time.Now())
	rc.Body = []byte(body)
	return rc, Stage{Clock: clock.Real{}}.Run(context.Background(), nil, rc)
}

func TestParseStage(t *testing.T) {
	rc, err := run(`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`)
	if err != nil || rc.Req == nil || rc.Req.Model != "m" {
		t.Fatalf("err %v req %+v", err, rc.Req)
	}
	if _, ok := rc.Marks.Get(reqctx.Parsed); !ok {
		t.Fatal("Parsed mark missing")
	}
	if _, err := run(`{"model":`); err == nil {
		t.Fatal("broken body accepted")
	}
}

func TestLogprobsOnlyWithStream(t *testing.T) {
	_, err := run(`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":true}`)
	pe, ok := err.(*protocol.Error)
	if !ok || pe.Param != "logprobs" {
		t.Fatalf("err = %v", err)
	}
	if _, err := run(`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":true,"stream":true}`); err != nil {
		t.Fatalf("stream with logprobs refused: %v", err)
	}
}

// BUG-15: values a Python upstream reads as true must trigger the non-stream logprobs refusal.
func TestBUG15LogprobsCoercedValuesRefused(t *testing.T) {
	for _, v := range []string{`true`, `"true"`, `1`, `"yes"`} {
		if _, err := run(`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":` + v + `}`); err == nil {
			t.Errorf("logprobs %s accepted on a non-stream request", v)
		}
	}
	for _, v := range []string{`false`, `null`} {
		if _, err := run(`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":` + v + `}`); err != nil {
			t.Errorf("logprobs %s refused: %v", v, err)
		}
	}
}
