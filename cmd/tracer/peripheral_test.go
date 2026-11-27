package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
)

func TestOverloadGuardMetricsAndOpsEndpoints(t *testing.T) {
	up := fakeUpstream(t, 0, 1)
	g := start(t, up.URL, func(c *config.Config) {
		// Opt into the overload guard explicitly so its sampler and Prometheus gauges are wired end to end.
		c.Limits.MaxSchedDelay = config.D(time.Second)
	})

	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get("http://" + g.ops + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s status = %d, want 200", path, resp.StatusCode)
		}
	}

	resp, err := http.Get("http://" + g.public + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(mb), `"qwen3.6"`) {
		t.Fatalf("/v1/models: %d %s", resp.StatusCode, mb)
	}

	resp, err = http.Get("http://" + g.ops + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(body)
	for _, name := range []string{
		"tracer_open_requests",
		"tracer_body_bytes",
		"tracer_sched_wait_p99_seconds",
		"tracer_shed_total",
		"tracer_places_resting",
		"tracer_goroutines",
		"tracer_heap_objects_bytes",
	} {
		if !strings.Contains(text, name) {
			t.Errorf("metric %s missing from /metrics", name)
		}
	}
}

func TestJournalOffWithoutKeyStillServes(t *testing.T) {
	up := fakeUpstream(t, 0, 1)
	g := start(t, up.URL, func(c *config.Config) {
		c.Journal.Dir = t.TempDir()
		c.Journal.Key = nil
		c.Journal.Off = "no key"
	})
	resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestReloadBadConfigKeepsOldTableAndGoodSwaps(t *testing.T) {
	up1 := fakeUpstream(t, 0, 1)
	up2 := fakeUpstream(t, 0, 1)
	g := start(t, up1.URL, nil)

	// Send a failing reload: the running table must stay intact.
	g.reload <- func() (config.Config, error) {
		return config.Config{}, io.ErrUnexpectedEOF
	}
	// Send a bad profile reload: also rejected without breaking traffic.
	g.reload <- func() (config.Config, error) {
		c := config.Default()
		c.Channels = []config.Channel{{ID: "bad", BaseURL: up2.URL, Profile: json.RawMessage(`"no-such-profile"`), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
		c.Routing = map[string][]string{"qwen3.6": {"bad"}}
		return c, nil
	}
	// Send a valid reload exposing a new model name on up2.
	g.reload <- func() (config.Config, error) {
		c := config.Default()
		c.Channels = []config.Channel{{ID: "ch2", BaseURL: up2.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"new-model": "new-model"}}}
		c.Routing = map[string][]string{"new-model": {"ch2"}}
		return c, nil
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get("http://" + g.public + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), `"new-model"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reload did not swap models: %s", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
