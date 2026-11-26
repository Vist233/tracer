package pipeline

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// fake is a configurable stage that takes a "resource" and registers its give-back.
type fake struct {
	name    string
	err     error
	panics  bool
	took    time.Duration
	clk     *clock.Fake
	log     *[]string
	release bool
}

func (f fake) Name() string { return f.name }

func (f fake) Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error {
	*f.log = append(*f.log, "run "+f.name)
	if f.release {
		rc.OnFinish(func(*reqctx.RequestContext) { *f.log = append(*f.log, "release "+f.name) })
	}
	if f.clk != nil {
		f.clk.Advance(f.took)
	}
	if f.panics {
		panic("stage " + f.name)
	}
	return f.err
}

func build(t *testing.T, c clock.Clock, stages ...Stage) *Pipeline {
	t.Helper()
	p, err := New(c, stages...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestErrorStopsAndFinalizersRunInReverse(t *testing.T) {
	var log []string
	p := build(t, clock.Real{},
		fake{name: "a", log: &log, release: true},
		fake{name: "b", log: &log, release: true, err: protocol.InvalidRequest("bad", "model")},
		fake{name: "c", log: &log, release: true},
	)
	rec := httptest.NewRecorder()
	rc := reqctx.New("id", time.Now())
	p.Serve(context.Background(), rec, rc)

	want := "run a,run b,release b,release a"
	if got := strings.Join(log, ","); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if rec.Code != 400 || rc.Outcome.Status != 400 || rc.Outcome.ErrorCode != "invalid_request" || rc.Outcome.Stage != "b" {
		t.Fatalf("code %d outcome %+v", rec.Code, rc.Outcome)
	}
}

func TestPanicStillRunsFinalizersAndPropagates(t *testing.T) {
	var log []string
	p := build(t, clock.Real{},
		fake{name: "a", log: &log, release: true},
		fake{name: "b", log: &log, panics: true},
	)
	defer func() {
		if recover() == nil {
			t.Fatal("panic swallowed: the server must see it")
		}
		if got := strings.Join(log, ","); got != "run a,run b,release a" {
			t.Fatalf("log = %s", got)
		}
	}()
	p.Serve(context.Background(), httptest.NewRecorder(), reqctx.New("id", time.Now()))
}

func TestClientGoneWritesNothing(t *testing.T) {
	var log []string
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := build(t, clock.Real{}, fake{name: "a", log: &log, release: true, err: context.Canceled})
	rec := httptest.NewRecorder()
	rc := reqctx.New("id", time.Now())
	p.Serve(ctx, rec, rc)
	if rec.Body.Len() != 0 || rc.Outcome.ErrorClass != "client_gone" || len(log) != 2 {
		t.Fatalf("body %q outcome %+v log %v", rec.Body.String(), rc.Outcome, log)
	}
}

func TestPlainErrorBecomes500(t *testing.T) {
	var log []string
	p := build(t, clock.Real{}, fake{name: "a", log: &log, err: errors.New("db down: secret detail")})
	rec := httptest.NewRecorder()
	p.Serve(context.Background(), rec, reqctx.New("id", time.Now()))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret detail") {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
}

func TestErrorAfterResponseStartedDoesNotWriteAgain(t *testing.T) {
	var log []string
	p := build(t, clock.Real{}, fake{name: "a", log: &log, err: protocol.Overloaded("x", 0)})
	rec := httptest.NewRecorder()
	rc := reqctx.New("id", time.Now())
	rc.Response.Status = 200
	p.Serve(context.Background(), rec, rc)
	if rec.Body.Len() != 0 || rc.Outcome.Status != 200 || rc.Outcome.ErrorCode != "overloaded" {
		t.Fatalf("body %q outcome %+v", rec.Body.String(), rc.Outcome)
	}
}

func TestStageTimesAreRecordedPerStage(t *testing.T) {
	var log []string
	c := clock.NewFake(time.Unix(0, 0))
	p := build(t, c,
		fake{name: "a", log: &log, clk: c, took: 3 * time.Millisecond},
		fake{name: "b", log: &log, clk: c, took: 5 * time.Millisecond},
	)
	rc := reqctx.New("id", c.Now())
	p.Serve(context.Background(), httptest.NewRecorder(), rc)
	if rc.StageTime[0] != 3*time.Millisecond || rc.StageTime[1] != 5*time.Millisecond {
		t.Fatalf("times %v", rc.StageTime[:2])
	}
	if sum := rc.StageTime[0] + rc.StageTime[1]; sum != c.Since(rc.Marks.Start) {
		t.Fatalf("stage times %v do not sum to total %v", sum, c.Since(rc.Marks.Start))
	}
}

func TestNewRejectsDuplicatesAndTooMany(t *testing.T) {
	var log []string
	if _, err := New(clock.Real{}, fake{name: "a", log: &log}, fake{name: "a", log: &log}); err == nil {
		t.Fatal("duplicate accepted")
	}
	many := make([]Stage, reqctx.MaxStages+1)
	for i := range many {
		many[i] = fake{name: string(rune('a' + i)), log: &log}
	}
	if _, err := New(clock.Real{}, many...); err == nil {
		t.Fatal("too many accepted")
	}
}

type nop struct{ name string }

func (n nop) Name() string                                                         { return n.name }
func (nop) Run(context.Context, http.ResponseWriter, *reqctx.RequestContext) error { return nil }

// BenchmarkPipelinePerStage measures the skeleton's own cost (budget: ≤ 0.2 µs per stage).
func BenchmarkPipelinePerStage(b *testing.B) {
	const n = 8
	stages := make([]Stage, n)
	for i := range stages {
		stages[i] = nop{string(rune('a' + i))}
	}
	p, _ := New(clock.Real{}, stages...)
	w := httptest.NewRecorder()
	ctx := context.Background()
	start := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		rc := reqctx.New("id", start)
		p.Serve(ctx, w, rc)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/n, "ns/stage")
}
