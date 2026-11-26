package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/journal"
)

// The journal end to end: every request has a request part (the body, as received) and an answer part (the log
// line and what was sent), joined by the request id; refused requests too; nothing readable without the key.
func TestJournalEndToEnd(t *testing.T) {
	key := bytes.Repeat([]byte{3}, 32)
	dir := t.TempDir()
	up := fakeUpstream(t, 0, 3)
	g := start(t, up.URL, func(c *config.Config) {
		c.Journal.Dir, c.Journal.Key = dir, key
	})
	post := func(body string) int {
		req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("User-Agent", "journal-test/1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(streamBody()); code != 200 {
		t.Fatalf("stream: %d", code)
	}
	nonStream := `{"model":"qwen3.6","messages":[{"role":"user","content":"the second prompt"}]}`
	if code := post(nonStream); code != 200 {
		t.Fatalf("non-stream: %d", code)
	}
	if code := post(`{"model":"qwen3.6","messages":[`); code != 400 {
		t.Fatalf("malformed: %d", code)
	}
	g.stop() // the journal is closed after the server drained: everything is written

	type rec struct {
		Type, ID, Body, UserAgent, Answer string
		Line                              json.RawMessage
	}
	byID := map[string][]rec{}
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if len(names) == 0 {
		t.Fatal("no segment written")
	}
	for _, name := range names {
		raw, _ := os.ReadFile(name)
		if bytes.Contains(raw, []byte(secretPrompt)) || bytes.Contains(raw, []byte("the second prompt")) {
			t.Fatalf("%s holds a prompt in plaintext", name)
		}
		torn, err := journal.Read(bytes.NewReader(raw), key, func(b []byte) error {
			var r rec
			if err := json.Unmarshal(b, &r); err != nil {
				return err
			}
			var ua struct {
				UA string `json:"user_agent"`
			}
			json.Unmarshal(b, &ua)
			r.UserAgent = ua.UA
			byID[r.ID] = append(byID[r.ID], r)
			return nil
		})
		if err != nil || torn {
			t.Fatalf("%s: torn %v, err %v", name, torn, err)
		}
	}
	if len(byID) != 3 {
		t.Fatalf("%d requests in the journal, want 3", len(byID))
	}
	var sawStream, sawNonStream, sawRefused bool
	for id, rs := range byID {
		if len(rs) != 2 || rs[0].Type != "request" || rs[1].Type != "answer" {
			t.Fatalf("request %s: %d records %v", id, len(rs), rs)
		}
		req, ans := rs[0], rs[1]
		if req.UserAgent != "journal-test/1" || len(ans.Line) == 0 {
			t.Fatalf("request %s: user agent %q, log line %s", id, req.UserAgent, ans.Line)
		}
		switch {
		case strings.Contains(req.Body, secretPrompt):
			sawStream = strings.Contains(ans.Answer, "data: [DONE]") && strings.Contains(ans.Answer, `"content"`)
		case strings.Contains(req.Body, "the second prompt"):
			sawNonStream = strings.Contains(ans.Answer, `"choices"`)
		case strings.HasSuffix(req.Body, "["):
			sawRefused = strings.Contains(string(ans.Line), `"status":400`)
		}
	}
	if !sawStream || !sawNonStream || !sawRefused {
		t.Fatalf("stream %v, non-stream %v, refused %v: %v", sawStream, sawNonStream, sawRefused, byID)
	}
}

// Without a key the journal is off and the gateway serves as before.
func TestJournalOffWithoutAKey(t *testing.T) {
	dir := t.TempDir()
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, func(c *config.Config) { c.Journal.Dir, c.Journal.Off = dir, "no key" })
	if code := call(g.public, "", []byte(streamBody())); code != 200 {
		t.Fatalf("status %d", code)
	}
	g.stop()
	if names, _ := filepath.Glob(filepath.Join(dir, "*")); len(names) != 0 {
		t.Fatalf("files written without a key: %v", names)
	}
}
