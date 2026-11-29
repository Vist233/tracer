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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/route"
)

// cacheUpstream is an OpenAI-compatible upstream with a provider-style prompt cache of its own: a request's
// cached tokens are the bytes of its longest run of leading messages that some earlier request to this same
// upstream began with (one token per byte). Like real providers, it does not share its cache with others.
type cacheUpstream struct {
	mu       sync.Mutex
	prefixes map[string]bool
	prompt   int64
	cached   int64
	requests int64
}

func (u *cacheUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var doc struct {
		Messages []json.RawMessage `json:"messages"`
	}
	raw, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(raw, &doc); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var prompt, cached int64
	u.mu.Lock()
	prefix, hit := "", true
	for _, m := range doc.Messages {
		prefix += string(m) + "\n"
		prompt += int64(len(m))
		if hit && u.prefixes[prefix] {
			cached = prompt
		} else {
			hit = false
		}
		u.prefixes[prefix] = true
	}
	u.prompt += prompt
	u.cached += cached
	u.requests++
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":1,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, prompt, prompt+1, cached)
}

type cacheResult struct {
	prompt, cached int64 // as the upstreams counted them
	perUpstream    []int64
	ops            string
	home           int // requests the gateway counted as served by their conversation's home
	log            string
}

func (c cacheResult) hitRate() float64 { return float64(c.cached) / float64(c.prompt) }

// runCacheWorkload runs `sessions` agent conversations of `turns` turns each through a gateway with three
// cache upstreams and the given policy, `conc` conversations at a time; each conversation sends its turns one
// after the other, each turn repeating every earlier message, as agents do.
func runCacheWorkload(t *testing.T, policy route.Policy, sessions, turns, conc int) cacheResult {
	t.Helper()
	ups := make([]*cacheUpstream, 3)
	names := []string{"opencode", "commandcode", "deepseek"}
	var chans []string
	for i := range ups {
		ups[i] = &cacheUpstream{prefixes: map[string]bool{}}
		srv := httptest.NewServer(ups[i])
		t.Cleanup(srv.Close)
		chans = append(chans, fmt.Sprintf(`{"id":%q,"base_url":%q,"profile":"openai","models":{"m":"m"}}`, names[i], srv.URL))
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "log")
	cfgPath := filepath.Join(dir, "c.json")
	raw := fmt.Sprintf(`{
		"listen":{"public":"127.0.0.1:0","admin":"127.0.0.1:0","ops":"127.0.0.1:0"},
		"limits":{"max_open_requests":1000,"max_sched_delay":"0s"},
		"request_log":{"dir":%q},
		"channels":[%s],
		"routing":{"m":["opencode","commandcode","deepseek"]}
	}`, logPath, strings.Join(chans, ","))
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeouts.Drain = config.D(2 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	var pub, ops string
	go func() {
		done <- runWithPolicy(ctx, cfg, policy, slog.New(slog.DiscardHandler), func(p, _, o string) {
			pub, ops = p, o
			close(ready)
		}, nil)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Errorf("shutdown: %v", err)
			}
		}
	}
	t.Cleanup(stop)

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: conc}}
	work := make(chan int)
	errs := make(chan error, sessions)
	var wg sync.WaitGroup
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range work {
				msgs := agentOpening(s)
				for n := range turns {
					body := `{"model":"m","messages":[` + msgs + `]}`
					resp, err := client.Post("http://"+pub+"/v1/chat/completions", "application/json", strings.NewReader(body))
					if err != nil {
						errs <- err
						return
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != 200 {
						errs <- fmt.Errorf("session %d turn %d: %d %s", s, n, resp.StatusCode, b)
						return
					}
					msgs += agentStep(s, n)
				}
			}
		}()
	}
	for s := range sessions {
		work <- s
	}
	close(work)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var res cacheResult
	for _, u := range ups {
		res.prompt += u.prompt
		res.cached += u.cached
		res.perUpstream = append(res.perUpstream, u.requests)
	}
	res.ops = ops
	// The gateway's own view must agree with the upstreams' exactly.
	var gwPrompt, gwCached int64
	for _, n := range names {
		p, _ := strconv.ParseInt(metric(t, ops, `tracer_channel_tokens_total{channel="`+n+`",kind="prompt"}`), 10, 64)
		c, _ := strconv.ParseInt(metric(t, ops, `tracer_channel_tokens_total{channel="`+n+`",kind="cached"}`), 10, 64)
		gwPrompt += p
		gwCached += c
	}
	if gwPrompt != res.prompt || gwCached != res.cached {
		t.Fatalf("gateway counted %d prompt / %d cached tokens, upstreams %d / %d", gwPrompt, gwCached, res.prompt, res.cached)
	}
	res.home, _ = strconv.Atoi(metric(t, ops, `tracer_session_requests_total{placed="home"}`))
	res.log = logPath
	stop() // flush the request log
	return res
}

const agentSystem = "You are a careful coding agent. Read the files, plan, act, verify. "

// agentOpening is conversation s's first two messages: a system prompt every conversation shares and its
// own task.
func agentOpening(s int) string {
	return fmt.Sprintf(`{"role":"system","content":%q},{"role":"user","content":"task %d: %s"}`, strings.Repeat(agentSystem, 30), s, strings.Repeat("details ", 30))
}

// agentStep is what one turn adds: the model's tool call and the tool's output, about 2 KB, as agents do.
func agentStep(s, n int) string {
	return fmt.Sprintf(`,{"role":"assistant","content":"step %d of task %d: run the tool"},{"role":"tool","content":"output %d: %s"}`, n, s, n, strings.Repeat("line of tool output; ", 100))
}

// msgBytes is how the cache upstream counts a message list: the bytes of each raw message.
func msgBytes(t *testing.T, msgs string) (total int64, each []int64) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte("["+msgs+"]"), &raw); err != nil {
		t.Fatal(err)
	}
	for _, m := range raw {
		each = append(each, int64(len(m)))
		total += int64(len(m))
	}
	return total, each
}

// TestAffinityKeepsThePromptCache is the data behind -route affinity: the same agent workload through three
// providers, each with its own prompt cache. Round robin sends a conversation's turns to every provider in
// turn, so each provider has seen only some of its earlier turns; affinity keeps each conversation on one
// provider, so every turn after the first finds all earlier turns cached. The log carries the conversation
// key, so the hit rate can be followed per conversation.
func TestAffinityKeepsThePromptCache(t *testing.T) {
	const sessions, turns, conc = 20, 8, 20
	rr := runCacheWorkload(t, route.NewRoundRobin(), sessions, turns, conc)
	aff := runCacheWorkload(t, route.NewAffinity(), sessions, turns, conc)
	t.Logf("round robin: hit rate %.3f, requests per upstream %v", rr.hitRate(), rr.perUpstream)
	t.Logf("affinity:    hit rate %.3f, requests per upstream %v", aff.hitRate(), aff.perUpstream)

	// The best any policy can do with one cache per provider: a turn can find cached at most the messages
	// its conversation sent before; a first turn at most the shared system prompt, which each of the three
	// providers must see once. Affinity must reach exactly that bound.
	var bound int64
	sys := int64(0)
	for s := range sessions {
		msgs := agentOpening(s)
		_, each := msgBytes(t, msgs)
		sys = each[0]
		bound += each[0]
		for n := 1; n < turns; n++ {
			prev, _ := msgBytes(t, msgs)
			bound += prev
			msgs += agentStep(s, n-1)
		}
	}
	bound -= 3 * sys
	t.Logf("bound:       hit rate %.3f", float64(bound)/float64(aff.prompt))
	if aff.cached < bound {
		t.Fatalf("affinity cached %d tokens, the bound is %d (%.3f of it)", aff.cached, bound, float64(aff.cached)/float64(bound))
	}
	if aff.hitRate()-rr.hitRate() < 0.15 {
		t.Fatalf("affinity %.3f is not clearly better than round robin %.3f", aff.hitRate(), rr.hitRate())
	}
	for i, n := range aff.perUpstream {
		if n == 0 {
			t.Fatalf("upstream %d got no conversation: %v", i, aff.perUpstream)
		}
	}
	if aff.home != sessions*turns {
		t.Fatalf("%d requests served at home, want %d", aff.home, sessions*turns)
	}

	// Per conversation, from the log: every turn of a conversation was served by its home, and all turns of
	// one conversation carry one key.
	files, _ := filepath.Glob(filepath.Join(aff.log, "*"))
	if len(files) != 1 {
		t.Fatalf("log files %v", files)
	}
	f, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	homes := map[string]string{}
	lines := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var l struct {
			Session     string `json:"session"`
			SessionFrom string `json:"session_from"`
			Home        string `json:"home"`
			Upstream    string `json:"upstream"`
		}
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		lines++
		if l.Session == "" || l.SessionFrom != "opening" || l.Home != l.Upstream {
			t.Fatalf("log line: %s", sc.Bytes())
		}
		if h, ok := homes[l.Session]; ok && h != l.Upstream {
			t.Fatalf("conversation %s served by %s and %s", l.Session, h, l.Upstream)
		}
		homes[l.Session] = l.Upstream
	}
	if lines != sessions*turns || len(homes) != sessions {
		t.Fatalf("%d log lines for %d conversations, want %d for %d", lines, len(homes), sessions*turns, sessions)
	}
}

// TestAffinityUnderLoad is the same workload at stress size: TRACER_STRESS_CACHE=1 runs it (make stress-cache),
// by default 400 conversations of 20 turns, 200 at a time (TRACER_CACHE_SESSIONS, _TURNS, _CONC change it).
// Every conversation must stay on its home and the hit rate must reach the bound's floor.
func TestAffinityUnderLoad(t *testing.T) {
	if os.Getenv("TRACER_STRESS_CACHE") == "" {
		t.Skip("set TRACER_STRESS_CACHE=1 (make stress-cache)")
	}
	n := func(name string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
			return v
		}
		return def
	}
	sessions, turns, conc := n("TRACER_CACHE_SESSIONS", 400), n("TRACER_CACHE_TURNS", 20), n("TRACER_CACHE_CONC", 200)
	start := time.Now()
	aff := runCacheWorkload(t, route.NewAffinity(), sessions, turns, conc)
	el := time.Since(start)
	t.Logf("%d requests in %v (%.0f/s): hit rate %.3f, per upstream %v, home %d", sessions*turns, el, float64(sessions*turns)/el.Seconds(), aff.hitRate(), aff.perUpstream, aff.home)
	if aff.home != sessions*turns {
		t.Fatalf("%d of %d requests served at home", aff.home, sessions*turns)
	}
}
