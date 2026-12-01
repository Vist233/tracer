package main

import (
	"encoding/json"
	"fmt"
	"io"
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
)

// OP-6, over TCP: a Command Code channel whose account is empty answers 400 "insufficient credits". The client gets
// its answer from the next channel, never the provider's refusal, and the empty channel is not asked again while
// it rests.
func TestOP6AnEmptyCommandCodeAccountFailsOver(t *testing.T) {
	var empty atomic.Int64
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		empty.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`))
	}))
	t.Cleanup(a.Close)
	b := fakeUpstream(t, 0, 2)
	g := start(t, a.URL, func(c *config.Config) {
		c.Channels[0].Profile = json.RawMessage(`"commandcode"`)
		c.Channels = append(c.Channels, config.Channel{ID: "second", BaseURL: b.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}})
		c.Routing["qwen3.6"] = []string{"fake", "second"}
	})
	for i := range 2 {
		resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || strings.Contains(sb.String(), "credits") {
			t.Fatalf("request %d: status %d body %q: the client saw the empty account", i, resp.StatusCode, sb.String())
		}
	}
	if n := empty.Load(); n != 1 {
		t.Fatalf("the empty channel was asked %d times, want once (then it rests)", n)
	}
}

// TestOP6EmptyAccountUnderLoad: 10,000 requests, 50 clients each sending one every 100 ms (about 500 a second,
// 20 seconds), half streaming, through a route whose first channel
// is an empty Command Code account and whose second answers. The refusal names a 200 ms reset, so the rest ends
// many times during the run; each time, the next real request tries the empty channel again, is refused, and goes
// on to the second channel in the same attempt. Every one of the 10,000 must be answered, none may carry the
// refusal, the empty channel must be tried again after every rest, and never twice inside one rest. The 50 requests
// already out together when the first refusal comes back are one observation and are left out of that last check.
// TRACER_STRESS_REFUSAL=1 runs it (make stress-refusal).
func TestOP6EmptyAccountUnderLoad(t *testing.T) {
	if os.Getenv("TRACER_STRESS_REFUSAL") == "" {
		t.Skip("set TRACER_STRESS_REFUSAL=1 (make stress-refusal)")
	}
	const total, clients, pace, reset = 10000, 50, 100 * time.Millisecond, 200 * time.Millisecond
	var mu sync.Mutex
	var tried []time.Time
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tried = append(tried, time.Now())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After-Ms", fmt.Sprint(reset.Milliseconds()))
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`))
	}))
	t.Cleanup(a.Close)
	b := fakeUpstream(t, 0, 2)
	g := start(t, a.URL, func(c *config.Config) {
		c.Channels[0].Profile = json.RawMessage(`"commandcode"`)
		c.Channels = append(c.Channels, config.Channel{ID: "second", BaseURL: b.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}})
		c.Routing["qwen3.6"] = []string{"fake", "second"}
	})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: clients}, Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	plain := `{"model":"qwen3.6","messages":[{"role":"user","content":"hi"}]}`
	var next, ok atomic.Int64
	var bad sync.Map
	began := time.Now()
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for {
				i := next.Add(1)
				if i > total {
					return
				}
				if i > clients {
					time.Sleep(pace)
				}
				body := plain
				if i%2 == 0 {
					body = streamBody()
				}
				resp, err := client.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body))
				if err != nil {
					bad.Store(i, err.Error())
					continue
				}
				got, rerr := io.ReadAll(resp.Body)
				resp.Body.Close()
				if rerr != nil || resp.StatusCode != 200 || strings.Contains(string(got), "credits") || strings.Contains(string(got), `"error"`) || !strings.Contains(string(got), "ok") && !strings.Contains(string(got), "[DONE]") {
					bad.Store(i, fmt.Sprintf("status %d err %v body %.200q", resp.StatusCode, rerr, got))
					continue
				}
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	took := time.Since(began)
	n := 0
	bad.Range(func(k, v any) bool {
		if n < 5 {
			t.Errorf("request %v: %v", k, v)
		}
		n++
		return true
	})
	mu.Lock()
	defer mu.Unlock()
	// A rest lasts the named 200 ms plus up to 1 s of spread, so over the run the empty channel ends at least
	// took/1.2 s rests; each must have been followed by one try. After the opening burst, two tries closer than the
	// reset would mean a request reached a resting channel.
	least := int(took/(reset+time.Second)) - 1
	burst, closest := 0, time.Hour
	for i := 1; i < len(tried); i++ {
		d := tried[i].Sub(tried[i-1])
		if tried[i].Sub(tried[0]) < reset {
			burst = i + 1
			continue
		}
		closest = min(closest, d)
	}
	t.Logf("%d answered of %d in %v (%.0f r/s); empty channel tried %d times (opening burst %d, at least %d rests ended), closest later tries %v apart; failed %d",
		ok.Load(), total, took.Round(time.Millisecond), float64(total)/took.Seconds(), len(tried), burst, least, closest, n)
	if ok.Load() != total || n != 0 {
		t.Fatalf("%d of %d answered, %d failed: want every request answered", ok.Load(), total, n)
	}
	if len(tried)-burst < max(least, 2) {
		t.Fatalf("the empty channel was tried %d times after the burst in %v: want a try after each rest (at least %d)", len(tried)-burst, took, least)
	}
	if closest < reset-20*time.Millisecond {
		t.Fatalf("two tries %v apart: a resting channel was asked", closest)
	}
}

// emptyThenFunded is a Command Code upstream whose account is empty until funded is set; refusals name a short
// reset so tests need not wait half an hour.
func emptyThenFunded(t *testing.T, funded *atomic.Bool, calls *atomic.Int64, reset time.Duration) *httptest.Server {
	t.Helper()
	ok := fakeUpstream(t, 0, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if funded.Load() {
			ok.Config.Handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After-Ms", fmt.Sprint(reset.Milliseconds()))
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, g *gw, body string) (int, string) {
	t.Helper()
	resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

// OP-6: when the empty account is the only channel for the model, the client is told the gateway's own error,
// never the provider's refusal (whose words are about the owner's account), and a resting channel is not asked.
func TestOP6AnEmptyAccountAloneIsTheGatewaysError(t *testing.T) {
	var funded atomic.Bool
	var calls atomic.Int64
	a := emptyThenFunded(t, &funded, &calls, time.Minute)
	g := start(t, a.URL, func(c *config.Config) { c.Channels[0].Profile = json.RawMessage(`"commandcode"`) })
	for i, want := range []int{http.StatusBadGateway, http.StatusServiceUnavailable} {
		status, body := post(t, g, streamBody())
		if status != want || strings.Contains(body, "credits") || strings.Contains(body, "purchase") {
			t.Fatalf("request %d: %d %q, want %d without the provider's words", i, status, body, want)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the empty channel was asked %d times, want once: the second request found it resting", n)
	}
}

// OP-6: once the owner tops the account up, the first request after the rest is answered by that channel again
// and it stays in use; nothing has to be restarted. Every request in between was answered by the other channel.
func TestOP6ATopUpBringsTheChannelBack(t *testing.T) {
	var funded atomic.Bool
	var calls atomic.Int64
	a := emptyThenFunded(t, &funded, &calls, 100*time.Millisecond)
	var second atomic.Int64
	b0 := fakeUpstream(t, 0, 2)
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		b0.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(b.Close)
	g := start(t, a.URL, func(c *config.Config) {
		c.Channels[0].Profile = json.RawMessage(`"commandcode"`)
		c.Channels = append(c.Channels, config.Channel{ID: "second", BaseURL: b.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}})
		c.Routing["qwen3.6"] = []string{"fake", "second"}
	})
	for i := range 3 {
		if status, body := post(t, g, streamBody()); status != 200 || strings.Contains(body, "credits") {
			t.Fatalf("empty, request %d: %d %q", i, status, body)
		}
	}
	if second.Load() != 3 || metric(t, g.ops, `tracer_attempts_total{channel="fake",verdict="money"}`) == "" {
		t.Fatalf("while empty the second channel answered %d of 3; money verdicts %q", second.Load(), metric(t, g.ops, `tracer_attempts_total{channel="fake",verdict="money"}`))
	}
	funded.Store(true)
	time.Sleep(1300 * time.Millisecond) // the named 100 ms and up to 1 s of spread
	before := second.Load()
	for i := range 5 {
		if status, body := post(t, g, streamBody()); status != 200 || strings.Contains(body, "credits") {
			t.Fatalf("funded, request %d: %d %q", i, status, body)
		}
	}
	if got := second.Load() - before; got != 0 {
		t.Fatalf("after the top-up the second channel still answered %d of 5: the first channel did not come back", got)
	}
}

// The provider's words for a failure are kept in the failure log (3 days) so an unknown refusal can be read and
// taught to the profile (OP-6), scrubbed of the upstream's address, and never in the request log or the answer.
func TestTheProvidersWordsGoToTheFailureLogOnly(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"message":"zorblax quota spent on %s"}}`, r.Host)
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	g := start(t, up.URL, func(c *config.Config) { c.RequestLog.Dir = dir })
	status, body := post(t, g, streamBody())
	if status == http.StatusOK || strings.Contains(body, "zorblax") {
		t.Fatalf("%d %q: want an error without the provider's words", status, body)
	}
	host := strings.TrimPrefix(up.URL, "http://")
	var failures string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(dir, "failures-*.jsonl"))
		for _, f := range files {
			b, _ := os.ReadFile(f)
			failures += string(b)
		}
		if failures != "" {
			break
		}
	}
	if !strings.Contains(failures, "zorblax quota spent on [upstream]") || strings.Contains(failures, host) || !strings.Contains(failures, `"status":500`) {
		t.Fatalf("failure log %q: want the provider's words with its address scrubbed", failures)
	}
	requests, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	for _, f := range requests {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "zorblax") {
			t.Fatalf("the request log holds the provider's words: %s", b)
		}
	}
}
