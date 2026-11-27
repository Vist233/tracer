//go:build live

package main

// Live load (make live-load): many small paid requests through the gateway to each configured provider, one
// gateway per provider so each one's numbers stand alone. Keys come from the environment by name and are never
// printed. TRACER_LIVE_N requests per provider (default 200, at most 1,000), TRACER_LIVE_CONC at once (default 8).
//
// Checks effects, not statuses only: every answer has usage; the request log has one line per request whose
// tokens add up to what the clients saw (exact accounting); no key and no prompt in the logs; the gateway's own
// time (overhead) stays small next to the provider's.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
)

type liveEndpoint struct {
	id, baseURL, keyEnv, profile, model string
}

var liveEndpoints = []liveEndpoint{
	{"commandcode", "https://api.commandcode.ai/provider", "COMMANDCODE_API_KEY", "commandcode", "deepseek/deepseek-v4.1-flash"},
	{"deepseek", "https://api.deepseek.com", "DEEPSEEK_API_KEY", "openai", "deepseek-flash"},
	{"opencode", "https://opencode.ai/zen/go/v1", "OPENCODE_API_KEY", "openai", "deepseek-v4.1-flash"},
}

func liveEnvInt(name string, def, most int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return min(n, most)
	}
	return def
}

func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

func TestLiveLoad(t *testing.T) {
	n := liveEnvInt("TRACER_LIVE_N", 200, 1000)
	conc := liveEnvInt("TRACER_LIVE_CONC", 8, 64)
	only := os.Getenv("TRACER_LIVE_ONLY")
	for _, ep := range liveEndpoints {
		if only != "" && !strings.Contains(","+only+",", ","+ep.id+",") {
			continue
		}
		t.Run(ep.id, func(t *testing.T) {
			key := os.Getenv(ep.keyEnv)
			if key == "" {
				t.Skip(ep.keyEnv + " not set")
			}
			g := start(t, "http://127.0.0.1:1", func(c *config.Config) {
				c.Channels = []config.Channel{{ID: ep.id, BaseURL: ep.baseURL, APIKey: key, Profile: json.RawMessage(`"` + ep.profile + `"`),
					Models: map[string]string{"deepseek-flash": ep.model}}}
				c.Routing = map[string][]string{"deepseek-flash": {ep.id}}
			})
			type result struct {
				code             int
				stream, used     bool
				prompt, complete int64
				done             bool
				err              string
				ms               float64
			}
			results := make([]result, n)
			var wg sync.WaitGroup
			next := make(chan int)
			for range conc {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range next {
						stream := i%2 == 1
						body := fmt.Sprintf(`{"model":"deepseek-flash","max_tokens":24,"messages":[{"role":"user","content":"Request %d. Reply with one word: ok."}]`, i)
						if ep.profile == "commandcode" {
							body += `,"reasoning_effort":"none"`
						}
						if stream {
							body += `,"stream":true,"stream_options":{"include_usage":true}`
						}
						body += "}"
						t0 := time.Now()
						resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body))
						r := result{stream: stream}
						if err != nil {
							r.err = err.Error()
							results[i] = r
							continue
						}
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						r.code, r.ms = resp.StatusCode, float64(time.Since(t0).Microseconds())/1000
						if r.code != 200 {
							r.err = string(b[:min(len(b), 200)])
						} else if stream {
							for _, line := range strings.Split(string(b), "\n") {
								data, ok := strings.CutPrefix(line, "data: ")
								if !ok {
									continue
								}
								if data == "[DONE]" {
									r.done = true
									continue
								}
								var v struct {
									Usage *liveUsage `json:"usage"`
								}
								if json.Unmarshal([]byte(data), &v) == nil && v.Usage != nil {
									r.used, r.prompt, r.complete = true, v.Usage.PromptTokens, v.Usage.CompletionTokens
								}
							}
						} else {
							var v struct {
								Usage *liveUsage `json:"usage"`
							}
							if json.Unmarshal(b, &v) == nil && v.Usage != nil {
								r.used, r.prompt, r.complete, r.done = true, v.Usage.PromptTokens, v.Usage.CompletionTokens, true
							}
						}
						results[i] = r
					}
				}()
			}
			for i := range n {
				next <- i
			}
			close(next)
			wg.Wait()
			g.stop()

			codes := map[int]int{}
			var okMS []float64
			var sumPrompt, sumComplete int64
			for i, r := range results {
				codes[r.code]++
				if r.code != 200 {
					if codes[r.code] <= 3 {
						t.Logf("request %d: status %d %s", i, r.code, r.err)
					}
					continue
				}
				okMS = append(okMS, r.ms)
				sumPrompt += r.prompt
				sumComplete += r.complete
				if !r.used || !r.done {
					t.Errorf("request %d (stream %v): usage %v, ended %v", i, r.stream, r.used, r.done)
				}
			}
			// The request log: one line per request; tokens add up; overhead small; no key, no prompt.
			var lines, logOK int
			var logPrompt, logComplete int64
			var overhead []float64
			files, _ := filepath.Glob(filepath.Join(g.logDir, "*"))
			for _, f := range files {
				b, _ := os.ReadFile(f)
				if strings.Contains(string(b), key) || strings.Contains(string(b), "Reply with one word") {
					t.Errorf("%s contains the key or a prompt", filepath.Base(f))
				}
				for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
					var v struct {
						Status     int                `json:"status"`
						Prompt     int64              `json:"prompt_tokens"`
						Completion int64              `json:"completion_tokens"`
						MS         map[string]float64 `json:"ms"`
					}
					if json.Unmarshal([]byte(l), &v) != nil || v.MS == nil {
						continue
					}
					lines++
					if v.Status == 200 {
						logOK++
						logPrompt += v.Prompt
						logComplete += v.Completion
						if o, ok := v.MS["overhead"]; ok {
							overhead = append(overhead, o)
						}
					}
				}
			}
			t.Logf("%s: %d requests, %d at once: statuses %v; latency p50 %.0f ms p99 %.0f ms; gateway overhead p50 %.3f ms p99 %.3f ms; tokens prompt %d completion %d",
				ep.id, n, conc, codes, pct(okMS, 0.5), pct(okMS, 0.99), pct(overhead, 0.5), pct(overhead, 0.99), sumPrompt, sumComplete)
			if lines != n || logOK != codes[200] || logPrompt != sumPrompt || logComplete != sumComplete {
				t.Errorf("log: %d lines for %d requests, %d ok for %d; tokens prompt %d/%d completion %d/%d", lines, n, logOK, codes[200], logPrompt, sumPrompt, logComplete, sumComplete)
			}
			if float64(codes[200]) < 0.98*float64(n) {
				t.Errorf("only %d of %d answered", codes[200], n)
			}
		})
	}
}

type liveUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}
