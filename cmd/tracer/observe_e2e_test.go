package main

import (
	"bufio"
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
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/route"
)

// TestBUG99EarlyClientGoneRequestLogEndToEnd verifies over real TCP that cancelling a client request
// before the upstream sends response headers (status=0, error_code="client_gone") still emits an
// explicit ms.overhead field in the written JSONL request log alongside completed 200 requests.
func TestBUG99EarlyClientGoneRequestLogEndToEnd(t *testing.T) {
	firstArrived := make(chan struct{}, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "slow-abort") {
			select {
			case firstArrived <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()

	logDir := filepath.Join(t.TempDir(), "logs")
	cfgPath := filepath.Join(t.TempDir(), "prod.json")
	raw := fmt.Sprintf(`{
		"listen":{"public":"127.0.0.1:0","admin":"127.0.0.1:0","ops":"127.0.0.1:0"},
		"limits":{"max_context_tokens":131072,"max_open_requests":100,"body_budget_bytes":16777216,"max_sched_delay":"0s"},
		"timeouts":{"upstream_header":"2s","first_token":"2s","keep_alive_after":"3s"},
		"request_log":{"dir":%q},
		"channels":[{"id":"c1","base_url":%q,"profile":"openai","models":{"m":"m1"}}],
		"routing":{"m":["c1"]}
	}`, logDir, up.URL)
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
		done <- runWithPolicy(ctx, cfg, route.Ordered, slog.New(slog.DiscardHandler), func(p, _, _ string) {
			pub = p
			close(ready)
		}, nil)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}

	// 1. Trigger an early client disconnect before upstream headers arrive.
	abortCtx, abortCancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(abortCtx, "POST", "http://"+pub+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"slow-abort"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	go func() {
		select {
		case <-firstArrived:
			time.Sleep(15 * time.Millisecond)
			abortCancel()
		case <-time.After(2 * time.Second):
			abortCancel()
		}
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("expected cancelled client request, got %d", resp.StatusCode)
	}

	// 2. Also run a normal request.
	resp, err := http.Post("http://"+pub+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"fast"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("normal request status = %d", resp.StatusCode)
	}

	// Shut down so reqlog flushes cleanly to disk.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	files, err := filepath.Glob(filepath.Join(logDir, "requests-*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("expected request log files in %s: %v", logDir, err)
	}
	var sawEarly, sawOK bool
	for _, f := range files {
		fp, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(fp)
		for sc.Scan() {
			var row struct {
				Status    int                `json:"status"`
				ErrorCode string             `json:"error_code"`
				MS        map[string]float64 `json:"ms"`
			}
			if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
				fp.Close()
				t.Fatal(err)
			}
			v, ok := row.MS["overhead"]
			if !ok || v < 0 {
				fp.Close()
				t.Fatalf("log line missing non-negative ms.overhead: %s", sc.Text())
			}
			if row.Status == 0 && row.ErrorCode == "client_gone" {
				sawEarly = true
			}
			if row.Status == 200 {
				sawOK = true
			}
		}
		fp.Close()
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
	}
	if !sawEarly || !sawOK {
		t.Fatalf("missing expected log lines: sawEarly=%v sawOK=%v", sawEarly, sawOK)
	}
}
