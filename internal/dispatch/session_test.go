package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/telemetry"
)

// D-73 (SEC-5, SEC-7): a profile that names a session_header gets it from the gateway, not from the client: one
// stable value per account and conversation, so a plain OpenAI client works on OpenCode Go, every turn of a
// conversation carries the same value, two accounts never share one, and what the client wrote never goes
// upstream.
func TestTheGatewayNamesTheSessionForAProfileThatAsks(t *testing.T) {
	type sent struct{ name, value string }
	var last sent
	send := func(_ context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext, _ *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		last = sent{rc.SessionHeader, rc.SessionValue}
		return proxy.Failure{}, nil
	}
	load := func(prof string) *Stage {
		s := New(send, route.Ordered, clock.NewFake(t0), func() float64 { return 0 }, NewMetrics(telemetry.NewRegistry()))
		sp := Spec{ID: "oc", BaseURL: "http://oc.test", Profile: profile(t, prof), Models: map[string]string{"pub": "m"}}
		if err := s.Load([]Spec{sp}, map[string][]string{"pub": {"oc"}}, proxy.UpstreamOptions{MaxIdleConns: 1, IdleConnTimeout: time.Second, ConnectTimeout: time.Second}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	run := func(s *Stage, b string, account int64, h http.Header) sent {
		t.Helper()
		rc := request(t, b)
		rc.Header = h
		if account != 0 {
			rc.Who = &reqctx.Principal{AccountID: account}
		}
		last = sent{}
		if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
			t.Fatal(err)
		}
		rc.Finish()
		return last
	}
	s := load(`"opencode-go"`)
	first := run(s, turn("conv-a", 1), 1, nil)
	if first.name != "x-opencode-session" || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(first.value) {
		t.Fatalf("a plain client got %+v, want x-opencode-session with 32 hex digits", first)
	}
	if again := run(s, turn("conv-a", 3), 1, nil); again != first {
		t.Fatalf("a later turn of the conversation got %+v, the first %+v", again, first)
	}
	if other := run(s, turn("conv-b", 1), 1, nil); other.value == first.value {
		t.Fatal("two conversations share a session value")
	}
	if stranger := run(s, turn("conv-a", 1), 2, nil); stranger.value == first.value {
		t.Fatal("two accounts share a session value")
	}
	canary := http.Header{"X-Opencode-Session": {"CANARY-1"}}
	a, b := run(s, turn("x", 1), 1, canary), run(s, turn("y", 2), 1, canary)
	if a.value == "CANARY-1" || a != b {
		t.Fatalf("the client's session %+v / %+v: want one gateway value for one client session", a, b)
	}
	if none := run(s, `{"model":"pub","messages":[{"role":"system","content":"x"}]}`, 1, nil); none != (sent{}) {
		t.Fatalf("no conversation, yet %+v", none)
	}
	if plain := run(load(`"openai"`), turn("conv-a", 1), 1, nil); plain != (sent{}) {
		t.Fatalf("a profile without session_header got %+v", plain)
	}
}
