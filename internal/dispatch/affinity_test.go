package dispatch

import (
	"context"
	"fmt"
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

func affinityStage(t *testing.T, send Send, clk clock.Clock, ids ...string) *Stage {
	t.Helper()
	s := New(send, route.NewAffinity(), clk, func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
	if err := s.Load(specs(t, ids...), map[string][]string{"pub": ids}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	return s
}

func turn(conv string, n int) string {
	msgs := fmt.Sprintf(`{"role":"system","content":"agent"},{"role":"user","content":%q}`, conv)
	for i := range n {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"step %d"},{"role":"tool","content":"result %d"}`, i, i)
	}
	return `{"model":"pub","messages":[` + msgs + `]}`
}

func served(t *testing.T, s *Stage, b string, header http.Header) *reqctx.RequestContext {
	t.Helper()
	rc := request(t, b)
	rc.Header = header
	defer rc.Finish()
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
		t.Fatal(err)
	}
	return rc
}

// Every turn of a conversation goes to the same channel, and that channel is its home; different
// conversations spread over the channels.
func TestEveryTurnOfAConversationGoesToOneChannel(t *testing.T) {
	var last string
	s := affinityStage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		last = u.Name
		return proxy.Failure{}, nil
	}, clock.NewFake(t0), "a", "b", "c")
	homes := map[string]int{}
	for c := range 60 {
		conv := fmt.Sprintf("task %d", c)
		var home string
		for n := range 6 {
			rc := served(t, s, turn(conv, n), nil)
			if rc.Decision.SessionFrom != "opening" || rc.Decision.Home != last {
				t.Fatalf("conversation %d turn %d: from %q home %q served by %q", c, n, rc.Decision.SessionFrom, rc.Decision.Home, last)
			}
			if n == 0 {
				home = last
			} else if last != home {
				t.Fatalf("conversation %d turn %d went to %s, earlier turns to %s", c, n, last, home)
			}
		}
		homes[home]++
	}
	if len(homes) != 3 {
		t.Fatalf("60 conversations used %v", homes)
	}
}

// A prompt_cache_key wins over a session header, which wins over the opening: the client's own name for
// its conversation is the most precise.
func TestTheClientsNameForAConversationWins(t *testing.T) {
	s := affinityStage(t, func(context.Context, http.ResponseWriter, *reqctx.RequestContext, *proxy.Upstream, protocol.Pieces) (proxy.Failure, error) {
		return proxy.Failure{}, nil
	}, clock.NewFake(t0), "a", "b", "c")
	withKey := `{"model":"pub","prompt_cache_key":"conv-7","messages":[{"role":"user","content":"x"}]}`
	h := http.Header{"X-Opencode-Session": {"ses_1"}}
	if rc := served(t, s, withKey, h); rc.Decision.SessionFrom != "key" || rc.Decision.Session != route.SessionKey([]byte(`"conv-7"`), nil) {
		t.Fatalf("%+v", rc.Decision)
	}
	if rc := served(t, s, body, h); rc.Decision.SessionFrom != "header" || rc.Decision.Session != route.SessionKey([]byte("ses_1"), nil) {
		t.Fatalf("%+v", rc.Decision)
	}
	if rc := served(t, s, body, http.Header{"X-Session-Id": {"s"}}); rc.Decision.SessionFrom != "header" {
		t.Fatalf("%+v", rc.Decision)
	}
	if rc := served(t, s, `{"model":"pub","messages":[{"role":"system","content":"x"}]}`, nil); rc.Decision.Session != 0 || rc.Decision.Home != "" {
		t.Fatalf("no user message, no key: %+v", rc.Decision)
	}
}

// While a conversation's home rests (a 429), its turns go to its second choice; when the rest ends they go
// home again, where the provider still holds its cache.
func TestAConversationReturnsHomeAfterARest(t *testing.T) {
	clk := clock.NewFake(t0)
	refuse := ""
	var last string
	s := affinityStage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		last = u.Name
		if u.Name == refuse {
			return proxy.Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"30"}}}, errUp
		}
		return proxy.Failure{}, nil
	}, clk, "a", "b", "c")
	conv := "long task"
	home := served(t, s, turn(conv, 0), nil).Decision.Home
	refuse = home
	rc := served(t, s, turn(conv, 1), nil) // refused at home, answered by the second choice
	if len(rc.Decision.Attempts) != 2 || rc.Decision.Attempts[0].Channel != home || last == home {
		t.Fatalf("attempts %+v served by %s", rc.Decision.Attempts, last)
	}
	second := last
	refuse = ""
	for n := 2; n < 5; n++ { // home rests: the second choice, without trying home
		rc = served(t, s, turn(conv, n), nil)
		if last != second || len(rc.Decision.Attempts) != 1 || rc.Decision.Home != home {
			t.Fatalf("turn %d during the rest: %s %+v", n, last, rc.Decision.Attempts)
		}
	}
	clk.Advance(31 * time.Second)
	if served(t, s, turn(conv, 5), nil); last != home {
		t.Fatalf("after the rest: %s, want home %s", last, home)
	}
}
