package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func rawRequest(t *testing.T, addr, req string) *http.Response {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	for {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode >= 200 { // skip interim 1xx responses (100 Continue)
			return resp
		}
	}
}

func TestHTTPCornerCases(t *testing.T) {
	h := start(t, testConfig(), echo)
	cases := []struct {
		name, req string
		status    int
	}{
		{"HEAD", "HEAD /v1/chat/completions HTTP/1.1\r\nHost: x\r\n\r\n", 405},
		{"PUT", "PUT /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}", 405},
		{"trailing slash", "POST /v1/chat/completions/ HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}", 404},
		{"query string", "POST /v1/chat/completions?x=1 HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}", 200},
		{"models wrong method", "POST /v1/models HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", 405},

		// curl sends this for bodies over 1 KB; the body must still arrive.
		{"expect 100-continue", "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: 2\r\n\r\n{}", 200},
		{"empty body", "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", 200},
		{"huge header", "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nX-Big: " + strings.Repeat("a", 70<<10) + "\r\nContent-Length: 2\r\n\r\n{}", 431},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := rawRequest(t, h.public, tc.req)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
	if h.s.BodyBytes() != 0 || h.s.OpenRequests() != 0 {
		t.Fatalf("leaked: body %d open %d", h.s.BodyBytes(), h.s.OpenRequests())
	}
}

// Request-smuggling shape: both Content-Length and Transfer-Encoding. Per RFC 9112 the chunked
// encoding wins and Content-Length is ignored (Go does this, and so does Cloudflare in front), so
// the gateway and its front proxy agree on where the body ends.
func TestContentLengthAndChunkedTogether(t *testing.T) {
	h := start(t, testConfig(), echo)
	resp := rawRequest(t, h.public, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "3" {
		t.Fatalf("status %d body %q: the chunked body must be the one read", resp.StatusCode, b)
	}
}

func TestClientIDBoundary(t *testing.T) {
	h := start(t, testConfig(), echo)
	for n, echoed := range map[int]bool{128: true, 129: false} {
		req, _ := http.NewRequest("POST", "http://"+h.public+pathChat, strings.NewReader("{}"))
		req.Header.Set("x-request-id", strings.Repeat("a", n))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.Header.Get("x-client-request-id") != "") != echoed {
			t.Errorf("length %d: echoed %v", n, !echoed)
		}
	}
}

// A listener that stops serving on its own must be reported, so the process can stop instead of
// staying up and deaf.
func TestListenerFailureIsReported(t *testing.T) {
	h := start(t, testConfig(), echo)
	h.s.lnPublic.Close() // simulate the listener dying underneath the server
	select {
	case err := <-h.s.Err():
		if err == nil {
			t.Fatal("nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener failure not reported")
	}
}

// Shutdown twice must be harmless (signal plus a listener failure can both trigger it).
func TestShutdownTwice(t *testing.T) {
	h := start(t, testConfig(), echo)
	h.stopped = true
	if err := h.s.Shutdown(); err != nil {
		t.Fatal(err)
	}
	_ = h.s.Shutdown()
}
