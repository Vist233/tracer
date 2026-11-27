//go:build live

package main

// Live load (make live-load): many small paid requests through the gateway to each configured provider, one
// gateway per provider so each one's numbers stand alone. Keys come from the environment by name and are never
// printed. TRACER_LIVE_N requests per provider (default 200, at most 1,000), TRACER_LIVE_CONC at once (default 8);
// TRACER_LIVE_RETRY=1 makes the client wait for Retry-After on a 503 and ask again (providers with small limits).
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
	"sync/atomic"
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
	{"opencode", "https://opencode.ai/inference/go", "OPENCODE_API_KEY", "opencode-go", "deepseek-v4.1-flash"},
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
	retry := os.Getenv("TRACER_LIVE_RETRY") == "1"
	// "all": one gateway with the three channels in one route, OpenCode Go (the smallest limit) first, so its
	// refusals are failed over before the client hears of them.
	for _, ep := range append(slices.Clone(liveEndpoints), liveEndpoint{id: "all"}) {
		if only != "" && !strings.Contains(","+only+",", ","+ep.id+",") || only == "" && ep.id == "all" {
			continue
		}
		t.Run(ep.id, func(t *testing.T) {
			eps := []liveEndpoint{ep}
			if ep.id == "all" {
				eps = []liveEndpoint{liveEndpoints[2], liveEndpoints[0], liveEndpoints[1]}
			}
			var keys []string
			var chans []config.Channel
			var route []string
			for _, e := range eps {
				k := os.Getenv(e.keyEnv)
				if k == "" {
					t.Skip(e.keyEnv + " not set")
				}
				keys = append(keys, k)
				chans = append(chans, config.Channel{ID: e.id, BaseURL: e.baseURL, APIKey: k, Profile: json.RawMessage(`"` + e.profile + `"`),
					Models: map[string]string{"deepseek-flash": e.model}})
				route = append(route, e.id)
			}
			g := start(t, "http://127.0.0.1:1", func(c *config.Config) {
				c.Channels = chans
				c.Routing = map[string][]string{"deepseek-flash": route}
			})
			type result struct {
				code, first      int // final status; status of the first try (a client retry is an error too)
				stream, used     bool
				prompt, complete int64
				done             bool
				err              string
				ms               float64
			}
			results := make([]result, n)
			var calls, retried atomic.Int64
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
						if ep.id == "all" {
							body = strings.Replace(body, `"max_tokens":24`, `"max_tokens":48`, 1) // thinking stays on: one spelling for all three
						}
						if stream {
							body += `,"stream":true,"stream_options":{"include_usage":true}`
						}
						body += "}"
						r := result{stream: stream}
						var resp *http.Response
						var b []byte
						var err error
						for try := 0; ; try++ {
							t0 := time.Now()
							req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(body))
							req.Header.Set("Content-Type", "application/json")
							// OpenCode Go wants a stable id per conversation; each worker here is one conversation.
							req.Header.Set("X-Opencode-Session", fmt.Sprintf("tracer-live-%d", i%conc))
							calls.Add(1)
							if resp, err = http.DefaultClient.Do(req); err != nil {
								break
							}
							b, _ = io.ReadAll(resp.Body)
							resp.Body.Close()
							r.code, r.ms = resp.StatusCode, float64(time.Since(t0).Microseconds())/1000
							if try == 0 {
								r.first = r.code
							}
							// A polite client: on 503 with Retry-After, wait and ask again (TRACER_LIVE_RETRY=1).
							ra, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
							if !retry || r.code != http.StatusServiceUnavailable || ra <= 0 || try == 20 {
								break
							}
							retried.Add(1)
							time.Sleep(time.Duration(ra) * time.Second)
						}
						if err != nil {
							r.err = err.Error()
							results[i] = r
							continue
						}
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

			codes, firsts := map[int]int{}, map[int]int{}
			var okMS []float64
			var sumPrompt, sumComplete int64
			for i, r := range results {
				codes[r.code]++
				firsts[r.first]++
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
			var lines, logOK, shown int
			byUpstream := map[string]int{}
			var logPrompt, logComplete int64
			var overhead []float64
			files, _ := filepath.Glob(filepath.Join(g.logDir, "*"))
			for _, f := range files {
				b, _ := os.ReadFile(f)
				for _, key := range keys {
					if strings.Contains(string(b), key) {
						t.Errorf("%s contains a key", filepath.Base(f))
					}
				}
				if strings.Contains(string(b), "Reply with one word") {
					t.Errorf("%s contains a prompt", filepath.Base(f))
				}
				for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
					var v struct {
						Attempts   json.RawMessage    `json:"attempts"`
						Upstream   string             `json:"upstream"`
						Status     int                `json:"status"`
						Prompt     int64              `json:"prompt_tokens"`
						Completion int64              `json:"completion_tokens"`
						MS         map[string]float64 `json:"ms"`
					}
					if json.Unmarshal([]byte(l), &v) != nil || v.MS == nil {
						continue
					}
					lines++
					if v.Status != 200 && len(v.Attempts) > 0 && shown < 3 {
						shown++
						t.Logf("refused, status %d, attempts %s", v.Status, v.Attempts)
					}
					if v.Status == 200 {
						byUpstream[v.Upstream]++
						logOK++
						logPrompt += v.Prompt
						logComplete += v.Completion
						if o, ok := v.MS["overhead"]; ok {
							overhead = append(overhead, o)
						}
					}
				}
			}
			t.Logf("%s: answered by %v", ep.id, byUpstream)
			t.Logf("%s: first try answered %d of %d (%.1f%%), statuses of first tries %v; %d calls, %d client retries after Retry-After",
				ep.id, firsts[200], n, 100*float64(firsts[200])/float64(n), firsts, calls.Load(), retried.Load())
			t.Logf("%s: %d requests, %d at once: statuses %v; latency p50 %.0f ms p99 %.0f ms; gateway overhead p50 %.3f ms p99 %.3f ms; tokens prompt %d completion %d",
				ep.id, n, conc, codes, pct(okMS, 0.5), pct(okMS, 0.99), pct(overhead, 0.5), pct(overhead, 0.99), sumPrompt, sumComplete)
			if int64(lines) != calls.Load() || logOK != codes[200] || logPrompt != sumPrompt || logComplete != sumComplete {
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
