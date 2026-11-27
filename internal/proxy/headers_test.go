package proxy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

func TestForwardHeadersEdges(t *testing.T) {
	client := http.Header{}
	client.Set("X-Opencode-Session", "sess-123")
	client.Set("X-Exact-256", strings.Repeat("a", 256))
	client.Set("X-Too-Long", strings.Repeat("b", 257))
	client.Set("X-Ctrl", "bad\x1fvalue")
	client.Set("X-Del", "bad\x7fvalue")
	client.Set("X-Non-Ascii", "héllo")
	client.Set("X-Empty", "")
	client.Set("X-Not-Listed", "secret-val")

	dst := http.Header{}
	forwardHeaders(dst, client, []string{
		"x-opencode-session",
		"x-exact-256",
		"x-too-long",
		"x-ctrl",
		"x-del",
		"x-non-ascii",
		"x-empty",
		"x-missing",
	})
	if got := dst.Get("x-opencode-session"); got != "sess-123" {
		t.Errorf("x-opencode-session = %q", got)
	}
	if got := dst.Get("x-exact-256"); len(got) != 256 {
		t.Errorf("x-exact-256 len = %d, want 256", len(got))
	}
	for _, drop := range []string{"x-too-long", "x-ctrl", "x-del", "x-non-ascii", "x-empty", "x-missing", "x-not-listed"} {
		if got := dst.Get(drop); got != "" {
			t.Errorf("%s should not be forwarded, got %q", drop, got)
		}
	}
}

func TestSetUpstreamAndStreamHeaders(t *testing.T) {
	h := http.Header{}
	setUpstreamHeaders(h, "req-1", "key-secret", true, 42)
	if h.Get("Accept") != "text/event-stream" || h.Get("Authorization") != "Bearer key-secret" || h.Get("Content-Length") != "42" {
		t.Fatalf("stream headers: %v", h)
	}
	h2 := http.Header{}
	setUpstreamHeaders(h2, "req-2", "", false, 10)
	if h2.Get("Accept") != "application/json" || h2.Get("Authorization") != "" {
		t.Fatalf("non-stream headers: %v", h2)
	}
	sh := http.Header{}
	setStreamHeaders(sh)
	if sh.Get("Content-Type") != "text/event-stream" || sh.Get("Cache-Control") != "no-cache" {
		t.Fatalf("stream response headers: %v", sh)
	}
}

func TestStreamAndConnectErrorsAndSanitize(t *testing.T) {
	mkCtx := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}
	for _, tc := range []struct {
		cause error
		code  string
		sub   string
	}{
		{errFirstContent, protocol.CodeUpstreamTimeout, "no content"},
		{errIdle, protocol.CodeUpstreamTimeout, "silent"},
		{errTotal, protocol.CodeUpstreamTimeout, "exceeded"},
		{context.Canceled, protocol.CodeUpstream, "closed the stream early"},
	} {
		pe := streamError(mkCtx(tc.cause), time.Second, 2*time.Second, 3*time.Second)
		if pe.Code != tc.code || !strings.Contains(pe.Message, tc.sub) {
			t.Errorf("cause %v: got %+v", tc.cause, pe)
		}
	}
	// connectError with client canceled returns ok=false.
	if _, ok := connectError(mkCtx(context.Canceled), context.Background(), context.Canceled, time.Second, time.Minute); ok {
		t.Fatal("client canceled should not send error")
	}
	if pe, ok := connectError(context.Background(), mkCtx(errTotal), context.Canceled, time.Second, time.Minute); !ok || pe.Code != protocol.CodeUpstreamTimeout {
		t.Fatalf("total timeout: %+v %v", pe, ok)
	}

	up := &Upstream{APIKey: "sk-upstream-secret", BaseURL: "https://api.secret.internal:8443", host: "api.secret.internal:8443", hostname: "api.secret.internal"}
	raw := "failed calling https://api.secret.internal:8443 with sk-upstream-secret on api.secret.internal " + strings.Repeat("x", 600)
	got := sanitize(raw, up)
	for _, secret := range []string{"sk-upstream-secret", "api.secret.internal"} {
		if strings.Contains(got, secret) {
			t.Errorf("sanitize leaked %q: %s", secret, got)
		}
	}
	if !strings.HasSuffix(got, "…") || len(got) > 504 {
		t.Errorf("sanitize did not truncate: len=%d", len(got))
	}
}
