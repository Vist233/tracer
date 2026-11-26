package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/protocol"
)

// Scaling out, seen from the outside: several real gateways against one upstream. What is shared between
// instances is only the log directory (on one machine) and, from step 4, PostgreSQL and Redis.

// stream sends one streaming request and reports whether it ended with [DONE].
func stream(t *testing.T, addr string) bool {
	resp, err := http.Post("http://"+addr+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
	if err != nil {
		t.Logf("send: %v", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b := make([]byte, 300)
		n, _ := resp.Body.Read(b)
		t.Logf("status %d %s", resp.StatusCode, b[:n])
		return false
	}
	sr := protocol.NewSSEReader(resp.Body, nil)
	for {
		ev, err := sr.Next()
		if err != nil {
			return false
		}
		if ev.Done {
			return true
		}
	}
}

// logIDs reads every request log line in dir; each must be one whole JSON object with an id.
func logIDs(t *testing.T, dir string) map[string]int {
	t.Helper()
	ids := map[string]int{}
	files, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var line struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(sc.Bytes(), &line); err != nil || line.ID == "" {
				t.Fatalf("a broken log line: %q", sc.Bytes())
			}
			ids[line.ID]++
		}
		f.Close()
	}
	return ids
}

// Two instances serve side by side and write one log directory: every request answered, every request
// logged exactly once, ids unique across instances (they are the ledger's key from step 4).
func TestScaleOutTwoInstancesSideBySide(t *testing.T) {
	up := fakeUpstream(t, 0, 5)
	dir := t.TempDir()
	shared := func(c *config.Config) { c.RequestLog.Dir = dir }
	gs := []*gw{start(t, up.URL, shared), start(t, up.URL, shared)}
	const n = 400
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := range n {
		// Ramp in: 400 connects in one instant overflow the fake upstream's accept queue (macOS: 128), which
		// the gateway rightly reports as "upstream unreachable"; real traffic does not arrive like that.
		time.Sleep(500 * time.Microsecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if stream(t, gs[i%2].public) { // a round-robin balancer in front
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	gs[0].stop()
	gs[1].stop()
	if ok.Load() != n {
		t.Fatalf("%d of %d answered", ok.Load(), n)
	}
	ids := logIDs(t, dir)
	if len(ids) != n {
		t.Fatalf("%d distinct ids in the log, want %d", len(ids), n)
	}
	for id, c := range ids {
		if c != 1 {
			t.Fatalf("id %s logged %d times", id, c)
		}
	}
}

// A rolling restart: the old instance drains its open streams while the new one takes every new request.
// Nothing is cut and nothing is refused.
func TestScaleOutRollingRestart(t *testing.T) {
	up := fakeUpstream(t, 40*time.Millisecond, 20) // streams of about 0.8 s
	dir := t.TempDir()
	shared := func(c *config.Config) { c.RequestLog.Dir = dir }
	old, fresh := start(t, up.URL, shared), start(t, up.URL, shared)
	var oldOK, freshOK atomic.Int64
	var wg sync.WaitGroup
	const open, after = 50, 50
	for range open {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if stream(t, old.public) {
				oldOK.Add(1)
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for metric(t, old.ops, "tracer_open_streams") != "50" {
		if time.Now().After(deadline) {
			t.Fatalf("streams did not open: %s", metric(t, old.ops, "tracer_open_streams"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	stopped := make(chan struct{})
	go func() { old.stop(); close(stopped) }() // SIGTERM to the old one: it drains
	for range after {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if stream(t, fresh.public) { // the balancer already sends new requests to the new one
				freshOK.Add(1)
			}
		}()
	}
	wg.Wait()
	<-stopped
	fresh.stop()
	if oldOK.Load() != open || freshOK.Load() != after {
		t.Fatalf("old instance finished %d of %d, new one answered %d of %d", oldOK.Load(), open, freshOK.Load(), after)
	}
	if ids := logIDs(t, dir); len(ids) != open+after {
		t.Fatalf("%d logged, want %d", len(ids), open+after)
	}
}
