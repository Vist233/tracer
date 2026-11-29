package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/route"
)

// TestBUG98ProfileExtendsRoundRobinEndToEnd verifies over real TCP with -race and concurrent callers that
// child profiles extending built-ins align default thinking and header forwarding across commandcode and
// opencode-go in round-robin for both deepseek-flash and glm-5.3 (including null reasoning_effort inputs
// that used to panic in Editor.Build on duplicate defaults).
func TestBUG98ProfileExtendsRoundRobinEndToEnd(t *testing.T) {
	type seenReq struct {
		channel  string
		model    string
		effort   string
		hasThink bool
		session  string
	}
	var mu sync.Mutex
	var seen []seenReq
	var ccHits, ocHits atomic.Int64

	recordServer := func(ch string, hits *atomic.Int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			effort, _ := doc["reasoning_effort"].(string)
			model, _ := doc["model"].(string)
			_, hasThink := doc["thinking"]
			mu.Lock()
			seen = append(seen, seenReq{
				channel:  ch,
				model:    model,
				effort:   effort,
				hasThink: hasThink,
				session:  r.Header.Get("X-Opencode-Session"),
			})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
		}))
	}
	ccSrv := recordServer("commandcode", &ccHits)
	defer ccSrv.Close()
	ocSrv := recordServer("opencode", &ocHits)
	defer ocSrv.Close()

	cfgPath := filepath.Join(t.TempDir(), "prod.json")
	raw := fmt.Sprintf(`{
		"listen":{"public":"127.0.0.1:0","admin":"127.0.0.1:0","ops":"127.0.0.1:0"},
		"limits":{"max_context_tokens":1000000,"max_open_requests":200,"body_budget_bytes":16777216,"max_sched_delay":"0s"},
		"timeouts":{"upstream_header":"1s","first_token":"2s","keep_alive_after":"3s"},
		"channels":[
			{
				"id":"commandcode",
				"base_url":%q,
				"profile":{
					"id":"commandcode-medium",
					"extends":"commandcode",
					"request":[
						{"member":"reasoning_effort","default":"medium"},
						{"member":"thinking","when":{"type":"disabled"},"refuse":"this channel ignores thinking.disabled; use reasoning_effort"},
						{"member":"thinking","drop":true}
					]
				},
				"models":{"deepseek-flash":"deepseek/deepseek-v4.1-flash","glm-5.3":"zai-org/GLM-5.3","cc-only":"zai-org/GLM-5.3"}
			},
			{
				"id":"opencode",
				"base_url":%q,
				"profile":{
					"id":"opencode-go-medium",
					"extends":"opencode-go",
					"request":[{"member":"reasoning_effort","default":"medium"}]
				},
				"models":{"deepseek-flash":"deepseek-v4.1-flash","glm-5.3":"glm-5.3"}
			}
		],
		"routing":{
			"deepseek-flash":["opencode","commandcode"],
			"glm-5.3":["opencode","commandcode"],
			"cc-only":["commandcode"]
		}
	}`, ccSrv.URL, ocSrv.URL)
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeouts.Drain = config.D(2 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	var pub string
	go func() {
		done <- runWithPolicy(ctx, cfg, route.NewRoundRobin(), slog.New(slog.DiscardHandler), func(p, _, _ string) {
			pub = p
			close(ready)
		}, nil)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	payloads := []string{
		`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"deepseek-flash","reasoning_effort":null,"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","thinking":{"type":"enabled"},"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`,
	}
	const workers = 6
	const perWorker = 4 // 24 requests total -> 12 per channel
	var wg sync.WaitGroup
	errs := make(chan string, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				body := payloads[(id+j)%len(payloads)]
				req, err := http.NewRequest("POST", "http://"+pub+"/v1/chat/completions", strings.NewReader(body))
				if err != nil {
					errs <- err.Error()
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Opencode-Session", "ses_rr_e2e")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					errs <- err.Error()
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					errs <- fmt.Sprintf("status %d: %s", resp.StatusCode, b)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	if ccHits.Load() != 12 || ocHits.Load() != 12 {
		t.Fatalf("round-robin split: commandcode=%d opencode=%d, want 12/12", ccHits.Load(), ocHits.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	for _, s := range seen {
		if s.effort != "medium" {
			t.Errorf("channel %s model %s: reasoning_effort=%q, want medium", s.channel, s.model, s.effort)
		}
		if s.channel == "commandcode" {
			if s.hasThink {
				t.Errorf("commandcode should have stripped thinking field")
			}
			if s.session != "" {
				t.Errorf("commandcode unexpectedly received X-Opencode-Session=%q", s.session)
			}
		}
		if s.channel == "opencode" && (len(s.session) != 32 || s.session == "ses_rr_e2e") { // set by the gateway (D-73)
			t.Errorf("opencode X-Opencode-Session = %q, want the gateway's 32-digit value", s.session)
		}
	}

	// Child conditional refuse on commandcode-medium still blocks thinking.disabled with 400.
	resp, err := http.Post("http://"+pub+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"cc-only","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(b), "thinking.disabled") {
		t.Fatalf("expected 400 for thinking.disabled on cc-only, got %d: %s", resp.StatusCode, b)
	}
}
