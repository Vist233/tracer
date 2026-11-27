package main

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
)

// A client that pauses longer than the client-write timeout between two requests on one kept-alive connection
// (a client waiting for Retry-After, an agent thinking): the second request must be answered. The write deadline
// set for the first answer must not outlive it (found by the live load to OpenCode Go: 96 of 1,000 lost).
func TestAKeptAliveConnectionAfterAPause(t *testing.T) {
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, func(c *config.Config) { c.Timeouts.ClientWrite = config.D(300 * time.Millisecond) })
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: time.Minute}}
	for i, body := range []string{streamBody(), wholeBody(), streamBody()} {
		if i > 0 {
			time.Sleep(600 * time.Millisecond) // longer than client_write
		}
		resp, err := client.Post("http://"+g.public+"/v1/chat/completions", "application/json", bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatalf("request %d after a pause on a kept-alive connection: %v", i, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(b) == 0 {
			t.Fatalf("request %d: %d %q", i, resp.StatusCode, b)
		}
	}
}

func wholeBody() string {
	return `{"model":"qwen3.6","messages":[{"role":"user","content":"` + secretPrompt + `"}]}`
}
