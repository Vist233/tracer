package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"llmgateway/internal/clock"
	"llmgateway/internal/protocol"
	"llmgateway/internal/proxy"
	"llmgateway/internal/reqctx"
)

// When a place rests, seen from the outside: requests one after another against a fake provider and a fake
// clock. Each test failed before its fix (bugs.md).

var errUp = &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream error"}

func runOne(t *testing.T, s *Stage) {
	t.Helper()
	rc := request(t, body)
	_ = s.Run(context.Background(), httptest.NewRecorder(), rc)
	rc.Finish()
}

func resting(s *Stage, id string, now time.Time) (bool, time.Time) {
	ok, until := s.tab.Load().channels[id].cap.Ready("pub", now)
	return !ok, until
}

// BUG-28: a provider that breaks every answer after it began was never rested; one that breaks some is not.
func TestBUG28AnswersThatBreakRestThePlace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		every int // every n-th answer breaks
		rest  bool
	}{{"every answer breaks", 1, true}, {"one in five breaks", 5, false}} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewFake(t0)
			n := 0
			s := stage(t, func(_ context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext, _ *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
				n++
				rc.Content() // it began to answer
				if n%tc.every == 0 {
					return proxy.Failure{Status: http.StatusOK, Started: true}, errUp
				}
				return proxy.Failure{}, nil
			}, clk, "a")
			for range 100 {
				runOne(t, s)
				clk.Advance(time.Second)
				if r, _ := resting(s, "a", clk.Now()); r {
					break
				}
			}
			if r, _ := resting(s, "a", clk.Now()); r != tc.rest {
				t.Fatalf("resting %v after %d answers, want %v", r, n, tc.rest)
			}
			if tc.rest && n > 7 {
				t.Fatalf("rested only after %d broken answers in %d s", n, n)
			}
			idle(t, s)
		})
	}
}

// BUG-29: a provider that answers nothing was rested only after three timeouts one after another (45 s).
// One timeout is fifteen seconds in which nothing came back: that is enough, unless the place answered
// somebody else in the meantime (capacity's TestBUG29).
func TestBUG29OneTimeoutWithoutASignOfLifeRests(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		clk.Advance(15 * time.Second) // the header timeout
		return proxy.Failure{}, &protocol.Error{Status: http.StatusGatewayTimeout, Code: protocol.CodeUpstream, Message: "timeout"}
	}, clk, "a", "b")
	runOne(t, s)
	for _, id := range []string{"a", "b"} {
		if r, _ := resting(s, id, clk.Now()); !r {
			t.Fatalf("%s: fifteen seconds of silence and still open", id)
		}
	}
	idle(t, s)
}

// BUG-30: with no other place, a guessed rest of 30 s refuses everybody for up to 36 s after the provider is
// well again. Alone, a place is tried again after a few seconds; with another place it rests as before.
func TestBUG30AloneAPlaceIsTriedSooner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ids      []string
		min, max time.Duration
	}{{"alone", []string{"a"}, 4 * time.Second, 7 * time.Second}, {"with another place", []string{"a", "b"}, 30 * time.Second, 37 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewFake(t0)
			s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
				if u.Name == "a" {
					return proxy.Failure{Status: http.StatusServiceUnavailable}, errUp
				}
				return proxy.Failure{}, nil
			}, clk, tc.ids...)
			for range 20 {
				runOne(t, s)
				if r, _ := resting(s, "a", clk.Now()); r {
					break
				}
				clk.Advance(2 * time.Second)
			}
			r, until := resting(s, "a", clk.Now())
			if d := until.Sub(clk.Now()); !r || d < tc.min || d > tc.max {
				t.Fatalf("resting %v for %v, want %v to %v", r, d, tc.min, tc.max)
			}
			idle(t, s)
		})
	}
}
