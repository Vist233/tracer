package dispatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/telemetry"
)

// When a place rests, seen from the outside: requests one after another against a fake provider and a fake
// clock. Each test failed before its fix.

var errUp = &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream error"}

func runOne(t *testing.T, s *Stage) {
	t.Helper()
	rc := request(t, body)
	_ = s.Run(context.Background(), httptest.NewRecorder(), rc)
	rc.Finish()
}

// ready asks a channel about a public model, through its current mapping.
func ready(s *Stage, id, model string, now time.Time) (bool, time.Time) {
	ch := s.tab.Load().channels[id]
	return ch.cap.Ready(ch.Models[model], now)
}

func resting(s *Stage, id string, now time.Time) (bool, time.Time) {
	ok, until := ready(s, id, "pub", now)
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

// BUG-39: a key's models and granted channels were stored but never enforced: a key for one model could use
// every model, and a key without a grant could use a plan channel.
func TestBUG39AKeyIsLimitedToItsModelsAndChannels(t *testing.T) {
	sent := map[string]int{}
	send := func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		sent[u.Name]++
		return proxy.Failure{}, nil
	}
	s := New(send, route.Ordered, clock.NewFake(t0), func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
	sp := specs(t, "plan", "open")
	sp[0].GrantedOnly = true // the owner's plan: only keys that were granted it
	if err := s.Load(sp, map[string][]string{"pub": {"plan", "open"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	run := func(who *reqctx.Principal) error {
		rc := request(t, body)
		rc.Who = who
		defer rc.Finish()
		return s.Run(context.Background(), httptest.NewRecorder(), rc)
	}
	var pe *protocol.Error
	if err := run(&reqctx.Principal{Models: []string{"other"}}); !errors.As(err, &pe) || pe.Status != 404 {
		t.Fatalf("a key for another model: %v", err)
	}
	if err := run(&reqctx.Principal{}); err != nil || sent["plan"] != 0 || sent["open"] != 1 {
		t.Fatalf("a key without the grant: %v %v", err, sent)
	}
	if err := run(&reqctx.Principal{Models: []string{"pub"}, Channels: []string{"plan"}}); err != nil || sent["plan"] != 1 {
		t.Fatalf("a key with the grant: %v %v", err, sent)
	}
	if err := run(nil); err != nil || sent["plan"] != 2 { // no keys at all (loopback only): the owner
		t.Fatalf("no keys: %v %v", err, sent)
	}
}

// A model served only by plan channels is, for a key without the grant, a model that does not exist (BUG-39):
// 404 with the same words, and nothing is sent.
func TestAModelOnlyOnPlanChannelsIsNotFoundWithoutTheGrant(t *testing.T) {
	sent := 0
	send := func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		sent++
		return proxy.Failure{}, nil
	}
	s := New(send, route.Ordered, clock.NewFake(t0), func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
	sp := specs(t, "plan")
	sp[0].GrantedOnly = true
	if err := s.Load(sp, map[string][]string{"pub": {"plan"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	rc := request(t, body)
	rc.Who = &reqctx.Principal{Channels: []string{"other"}}
	defer rc.Finish()
	var pe *protocol.Error
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); !errors.As(err, &pe) || pe.Status != 404 || pe.Code != protocol.CodeModelNotFound || sent != 0 {
		t.Fatalf("%v, sent %d", err, sent)
	}
	if m := s.ModelsFor(rc.Who); len(m) != 0 {
		t.Fatalf("listed %v", m)
	}
}

// BUG-41: a reload that changed only a channel's model mapping kept its state: a rest learned about the old
// upstream model held back the new one (like BUG-24).
func TestBUG41ANewMappingStartsClean(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}, errUp
	}, clk, "a")
	runOne(t, s)
	if r, _ := resting(s, "a", clk.Now()); !r {
		t.Fatal("not resting after a limit")
	}
	sp := specs(t, "a")
	sp[0].Models = map[string]string{"pub": "a/other-model"}
	if err := s.Load(sp, map[string][]string{"pub": {"a"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	if r, _ := resting(s, "a", clk.Now()); r {
		t.Fatal("the new upstream model rests for what the old one did")
	}
}

// R5: "alone" was read from the table as it was before any attempt. When both places fail, the first rests
// long because the second could take its traffic; but the second then also counted the first as open and rested
// 30 s too, so nobody was tried for half a minute (BUG-30 defeated with two failing places). The last place
// standing is alone: it rests a few seconds.
func TestR5TheLastPlaceStandingIsAlone(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{Status: http.StatusServiceUnavailable}, errUp
	}, clk, "a", "b")
	for range 20 {
		runOne(t, s)
		ra, _ := resting(s, "a", clk.Now())
		rb, _ := resting(s, "b", clk.Now())
		if ra && rb {
			break
		}
		clk.Advance(2 * time.Second)
	}
	_, ua := resting(s, "a", clk.Now())
	rb, ub := resting(s, "b", clk.Now())
	if d := ub.Sub(clk.Now()); !rb || d > 7*time.Second {
		t.Fatalf("b, the last place standing, rests %v (a rests %v): both closed for that long", d, ua.Sub(clk.Now()))
	}
	idle(t, s)
}

// R6: changing a channel's model mapping reset the whole channel, dropping channel-wide auth/money rests and
// other models' rests. Only the models whose mapping changed should be reset.
func TestR6MappingChangeKeepsChannelAndOtherModels(t *testing.T) {
	opts := proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}

	t.Run("channel auth rest survives mapping change", func(t *testing.T) {
		clk := clock.NewFake(t0)
		s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
			return proxy.Failure{Status: http.StatusUnauthorized}, errUp
		}, clk, "a")
		runOne(t, s)
		if r, _ := resting(s, "a", clk.Now()); !r {
			t.Fatal("not resting after 401")
		}
		sp := specs(t, "a")
		sp[0].Models = map[string]string{"pub": "a/other-model"}
		if err := s.Load(sp, map[string][]string{"pub": {"a"}}, opts); err != nil {
			t.Fatal(err)
		}
		if r, _ := resting(s, "a", clk.Now()); !r {
			t.Fatal("mapping change wiped channel-wide auth rest")
		}
	})

	t.Run("unchanged model rest survives another models mapping change", func(t *testing.T) {
		clk := clock.NewFake(t0)
		s := New(func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
			return proxy.Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}, errUp
		}, route.Ordered, clk, func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
		sp := specs(t, "a")
		sp[0].Models = map[string]string{"pub": "a/pub", "other": "a/other"}
		routing := map[string][]string{"pub": {"a"}, "other": {"a"}}
		if err := s.Load(sp, routing, opts); err != nil {
			t.Fatal(err)
		}
		runOne(t, s)
		rcOther := request(t, `{"model":"other","messages":[{"role":"user","content":"hi"}]}`)
		_ = s.Run(context.Background(), httptest.NewRecorder(), rcOther)
		rcOther.Finish()

		// Change only pub's mapping.
		sp[0].Models = map[string]string{"pub": "a/pub-v2", "other": "a/other"}
		if err := s.Load(sp, routing, opts); err != nil {
			t.Fatal(err)
		}
		if ok, _ := ready(s, "a", "pub", clk.Now()); !ok {
			t.Fatal("changed model pub still resting")
		}
		if ok, _ := ready(s, "a", "other", clk.Now()); ok {
			t.Fatal("unchanged model other lost its rest")
		}
	})
}

// R11: a channel the key was not granted was marked infeasible for routing, yet logged Feasible: true in
// rc.Decision.Rows. The decision log must match rows[i].Feasible.
func TestR11NotGrantedRowIsLoggedInfeasible(t *testing.T) {
	s := New(func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{}, nil
	}, route.Ordered, clock.NewFake(t0), func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
	sp := specs(t, "plan", "open")
	sp[0].GrantedOnly = true
	if err := s.Load(sp, map[string][]string{"pub": {"plan", "open"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	rc := request(t, body)
	rc.Who = &reqctx.Principal{}
	defer rc.Finish()
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
		t.Fatal(err)
	}
	if len(rc.Decision.Rows) != 2 || rc.Decision.Rows[0].Channel != "plan" || rc.Decision.Rows[0].Feasible || rc.Decision.Rows[0].Why != "not granted" {
		t.Fatalf("decision rows: %+v", rc.Decision.Rows)
	}
}

// R7: with one request at a time, a slow wait (> overloadOver = 5 s) ending in a single 503/529 rested the
// place at once, bringing back one-failure rests. The silent-wait bound must sit well above normal TTFT,
// separate from overloadOver.
func TestR7SlowSingleFailureDoesNotRest(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		clk.Advance(6 * time.Second) // slower than overloadOver (5 s), not a 15 s hang
		return proxy.Failure{Status: http.StatusServiceUnavailable}, errUp
	}, clk, "a")
	runOne(t, s)
	if r, _ := resting(s, "a", clk.Now()); r {
		t.Fatal("a single 6 s failure rested the place at once")
	}
	idle(t, s)
}

// BUG-46: a request that read the table before a reload still tries the old mapping. Its refusal must rest the
// old upstream model, not the new one. Places were named by the public model, so the reset of R6 and the
// switch of tables left a window in which the old mapping's 429 rested the new mapping (failed first).
func TestBUG46ARefusalOfTheOldMappingDoesNotRestTheNew(t *testing.T) {
	clk := clock.NewFake(t0)
	opts := proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}
	var s *Stage
	s = stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, up *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		if up.BaseURL == "http://b.test" { // the first try fails; meanwhile the configuration changes a's mapping
			sp := specs(t, "b", "a")
			sp[1].Models = map[string]string{"pub": "a/new"}
			if err := s.Load(sp, map[string][]string{"pub": {"b", "a"}}, opts); err != nil {
				t.Error(err)
			}
			return proxy.Failure{Status: http.StatusServiceUnavailable}, errUp
		}
		return proxy.Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}, errUp
	}, clk, "b", "a")
	runOne(t, s)
	if s.tab.Load().channels["a"].Models["pub"] != "a/new" {
		t.Fatal("the reload did not happen")
	}
	if r, _ := resting(s, "a", clk.Now()); r {
		t.Fatal("the new mapping rests for what the old one did")
	}
}

// SEC-4: a channel whose credential the provider refused answered every later request with "no capacity", and
// GET /admin/channels showed only rest_until: the owner could not tell a dead key from a busy provider. Each
// rest now names the verdict that started it, and a successful probe clears it.
func TestSEC4ARestNamesItsReason(t *testing.T) {
	for _, tc := range []struct {
		status int
		place  int // 0 = the whole channel, 1 = the model
		reason string
	}{{http.StatusUnauthorized, 0, "auth"}, {http.StatusTooManyRequests, 1, "rate"}} {
		t.Run(tc.reason, func(t *testing.T) {
			clk := clock.NewFake(t0)
			fail := true
			s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
				if fail {
					return proxy.Failure{Status: tc.status}, errUp
				}
				return proxy.Failure{}, nil
			}, clk, "a")
			runOne(t, s)
			places := s.Channels()[0].Places
			if len(places) <= tc.place || places[tc.place].RestReason != tc.reason || !clk.Now().Before(places[tc.place].RestUntil) {
				t.Fatalf("after a %d: places %+v, want place %d resting for %q", tc.status, places, tc.place, tc.reason)
			}
			fail = false
			_, until := resting(s, "a", clk.Now())
			clk.Advance(until.Sub(clk.Now()) + time.Second)
			runOne(t, s) // the probe succeeds
			if p := s.Channels()[0].Places[tc.place]; p.RestReason != "" {
				t.Fatalf("a successful probe kept the reason: %+v", p)
			}
			idle(t, s)
		})
	}
}

// OP-6: a channel whose account is empty answers 400 "insufficient credits" (Command Code). The request moves to the
// next channel and the empty one rests for money, instead of the client receiving the provider's refusal.
func TestOP6AnEmptyAccountRestsAndTheRequestMovesOn(t *testing.T) {
	clk := clock.NewFake(t0)
	calls := 0
	s := stage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		calls++
		if calls%2 == 1 { // the empty channel is asked first each time it is not resting
			return proxy.Failure{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"You have insufficient credits to make this request.","type":"invalid_request_error","code":"BAD_REQUEST"}}`)}, errUp
		}
		return proxy.Failure{}, nil
	}, clk, "a", "b")
	rc := request(t, body)
	err := s.Run(context.Background(), httptest.NewRecorder(), rc)
	rc.Finish()
	if err != nil || calls != 2 {
		t.Fatalf("err %v after %d calls: the request did not move to the next channel", err, calls)
	}
	first := s.Channels()[0].Places[0]
	if first.RestReason != "money" || !clk.Now().Before(first.RestUntil) {
		t.Fatalf("the empty channel: %+v, want the whole channel resting for money", first)
	}
	// Weeks until the account is topped up: each time the rest ends, one request probes it, is still answered by
	// the next channel, and the empty channel rests longer (30 min, 2 h, 8 h, ...), never resetting to healthy.
	last := first.RestUntil.Sub(clk.Now())
	for probe := range 4 {
		clk.Advance(s.Channels()[0].Places[0].RestUntil.Sub(clk.Now()) + time.Second)
		before := calls
		rc := request(t, body)
		err := s.Run(context.Background(), httptest.NewRecorder(), rc)
		rc.Finish()
		p := s.Channels()[0].Places[0]
		if err != nil || calls != before+2 || p.RestReason != "money" || p.RestUntil.Sub(clk.Now()) <= last {
			t.Fatalf("probe %d: err %v, %d calls, place %+v (last rest %v): want the answer from the next channel and a longer rest", probe, err, calls-before, p, last)
		}
		last = p.RestUntil.Sub(clk.Now())
	}
	idle(t, s)
}

// formal/Failover.tla, ClientFirst: a provider that judges a bad request before it checks money answers a
// probe of an empty account with an ordinary 400. That says the request was bad, not that the account can
// pay, so the money rest must stay; ending it sends the next good request to the empty account again.
func TestAClientErrorOnAProbeDoesNotEndAMoneyRest(t *testing.T) {
	clk := clock.NewFake(t0)
	var sent []string
	s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, up *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		sent = append(sent, up.Name)
		if up.Name != "a" {
			return proxy.Failure{}, nil
		}
		if len(sent) == 1 {
			return proxy.Failure{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"insufficient credits"}}`)}, errUp
		}
		return proxy.Failure{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"temperature must be at most 2"}}`)}, errUp
	}, clk, "a", "b")
	run := func() {
		rc := request(t, body)
		_ = s.Run(context.Background(), httptest.NewRecorder(), rc)
		rc.Finish()
	}
	run() // a refuses for money and rests; b answers
	clk.Advance(s.Channels()[0].Places[0].RestUntil.Sub(clk.Now()) + time.Second)
	run() // the probe: a judges the request bad
	if p := s.Channels()[0].Places[0]; p.RestReason != "money" {
		t.Fatalf("after a client error on the probe: %+v, want the money rest kept", p)
	}
	idle(t, s)
}

// A failed attempt carries the provider's words for the failure log, and its status; a success carries none.
func TestAFailedAttemptKeepsTheProvidersWords(t *testing.T) {
	clk := clock.NewFake(t0)
	s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, up *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		if up.Name == "a" {
			return proxy.Failure{Status: http.StatusInternalServerError, Body: []byte(`{"error":{"message":"zorblax"}}`)}, errUp
		}
		return proxy.Failure{}, nil
	}, clk, "a", "b")
	rc := request(t, body)
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
		t.Fatal(err)
	}
	rc.Finish()
	at := rc.Decision.Attempts
	if len(at) != 2 || at[0].Said != `{"error":{"message":"zorblax"}}` || at[0].Status != 500 || at[1].Said != "" || at[1].Status != 0 {
		t.Fatalf("attempts %+v", at)
	}
	idle(t, s)
}
