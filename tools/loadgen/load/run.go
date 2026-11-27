// Package load replays a trace against an OpenAI-compatible server, open loop: every request is
// sent at its planned time whether or not earlier ones have finished, and its latency counts from
// the planned time. A slow server therefore cannot slow the arrivals and hide its own queue
// (coordinated omission).
package load

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"loadgen/trace"
)

// Result classes.
const (
	OK       = "ok"
	Refused  = "refused" // 429 or 503: the server declined to take it
	HTTPErr  = "http_error"
	Upstream = "stream_error" // an error event inside the stream
	Cut      = "cut"          // the stream ended without [DONE] and without an error event
	Timeout  = "timeout"      // the client's own limit
	NetErr   = "net_error"
	Wrong    = "wrong_length" // complete, but not the number of tokens asked for
)

// Result is one request's outcome. Durations are in microseconds from the planned send time.
type Result struct {
	Index    int    `json:"i"`
	AtUS     int64  `json:"at_us"`
	LagUS    int64  `json:"lag_us"` // actual minus planned send time: the generator's own lateness
	Class    string `json:"class"`
	Status   int    `json:"status,omitempty"`
	Detail   string `json:"detail,omitempty"`
	TTFTUS   int64  `json:"ttft_us,omitempty"`
	TotalUS  int64  `json:"total_us"`
	TPOTUS   int64  `json:"tpot_us,omitempty"` // mean time per output token after the first
	MaxGapUS int64  `json:"max_gap_us,omitempty"`
	In       int    `json:"in"`
	Out      int    `json:"out"`
	GotIn    int    `json:"got_in,omitempty"`
	GotOut   int    `json:"got_out,omitempty"`
	Cached   int    `json:"cached,omitempty"`
}

// Options configure a run.
type Options struct {
	URL     string // base URL, for example http://127.0.0.1:8080
	Model   string
	Timeout time.Duration // per request, from its planned time
	// CheckLength requires exactly the planned output length (true for the mock).
	CheckLength bool
	// Ahead is how early a request's body is built, so building does not delay the send.
	Ahead time.Duration
	// Keys are real client keys (a gateway with a store); trace key i uses Keys[i mod len]. Empty: "load-key-i",
	// for a gateway without keys.
	Keys []string
	// NonStream sends "stream": false and reads one JSON answer (TTFT is then the whole answer's time).
	NonStream bool
}

// bearer is the key a trace key index sends.
func (o Options) bearer(key int) string {
	if len(o.Keys) > 0 {
		return o.Keys[key%len(o.Keys)]
	}
	return "load-key-" + strconv.Itoa(key)
}

// Run replays the trace and returns one result per request, in trace order. Cancelling ctx stops
// new sends and ends open requests.
func Run(ctx context.Context, t *trace.Trace, o Options) []Result {
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.Ahead == 0 {
		o.Ahead = 50 * time.Millisecond
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{DialContext: d.DialContext, MaxIdleConnsPerHost: 1 << 16, IdleConnTimeout: time.Minute,
		DisableCompression: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}

	results := make([]Result, len(t.Requests)) // each goroutine writes only its own element
	done := make(chan struct{}, 1024)
	start := time.Now().Add(o.Ahead + 10*time.Millisecond)
	sent := 0
	for i, r := range t.Requests {
		results[i] = Result{Index: i, AtUS: r.AtUS, Class: NetErr, Detail: "not sent", In: r.In, Out: r.Out}
		if !sleep(ctx, time.Until(start.Add(r.At()-o.Ahead))) {
			break
		}
		sent++
		go func() {
			defer func() { done <- struct{}{} }()
			one(ctx, c, t, o, start.Add(t.Requests[i].At()), i, &results[i])
		}()
	}
	for range sent {
		<-done
	}
	for i := sent; i < len(results); i++ {
		r := t.Requests[i]
		results[i] = Result{Index: i, AtUS: r.AtUS, Class: NetErr, Detail: "not sent", In: r.In, Out: r.Out}
	}
	return results
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func one(ctx context.Context, c *http.Client, t *trace.Trace, o Options, plan time.Time, i int, res *Result) {
	r := t.Requests[i%len(t.Requests)]
	body := Body(r, o.Model, t.Header.BlockTokens, t.Header.Seed<<32^uint64(i)<<1|1)
	if o.NonStream {
		body = nonStreamBody(body)
	}
	since := func() int64 { return time.Since(plan).Microseconds() }
	ctx, cancel := context.WithDeadline(ctx, plan.Add(o.Timeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		res.Detail = err.Error()
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.bearer(r.Key))
	req.Header.Set("CF-Connecting-IP", fmt.Sprintf("10.%d.%d.%d", r.IP>>16&255, r.IP>>8&255, r.IP&255))
	if !sleep(ctx, time.Until(plan)) {
		return
	}
	res.LagUS = since()
	res.Detail = ""
	resp, err := c.Do(req)
	if err != nil {
		res.TotalUS = since()
		res.Class, res.Detail = errClass(err)
		return
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		res.TotalUS = since()
		res.Class, res.Detail = HTTPErr, string(b)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			res.Class = Refused
		}
		return
	}
	if o.NonStream {
		whole(resp.Body, o, r, since, res)
		return
	}
	var first, last int64
	events := 0
	streamErr := ""
	err = readSSE(bufio.NewReaderSize(resp.Body, 4096), func(data []byte) error {
		ch, err := decode(data)
		if err != nil {
			return fmt.Errorf("bad event: %w", err)
		}
		if ch.Error != nil {
			streamErr = fmt.Sprintf("%v: %s", ch.Error.Code, ch.Error.Message)
		}
		if ch.Usage != nil {
			res.GotIn, res.GotOut, res.Cached = ch.Usage.PromptTokens, ch.Usage.CompletionTokens, ch.Usage.Details.CachedTokens
		}
		if ch.hasContent() {
			now := since()
			if events == 0 {
				first = now
			} else {
				res.MaxGapUS = max(res.MaxGapUS, now-last)
			}
			last = now
			events++
		}
		return nil
	})
	res.TotalUS = since()
	res.TTFTUS = first
	n := res.GotOut
	if n == 0 {
		n = events
		res.GotOut = events
	}
	if n > 1 {
		res.TPOTUS = (last - first) / int64(n-1)
	}
	switch {
	case streamErr != "":
		res.Class, res.Detail = Upstream, streamErr
	case errors.Is(err, errStreamEnded):
		res.Class = Cut
	case err != nil:
		res.Class, res.Detail = errClass(err)
	case o.CheckLength && (events != r.Out || n != r.Out):
		res.Class, res.Detail = Wrong, fmt.Sprintf("%d content events, usage %d, want %d", events, n, r.Out)
	case events == 0:
		res.Class, res.Detail = Wrong, "no content"
	default:
		res.Class = OK
	}
}

func errClass(err error) (class, detail string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return Timeout, ""
	}
	return NetErr, err.Error()
}

// Body builds the JSON request. Prompt text never needs escaping.
func Body(r trace.Request, model string, blockTokens int, unique uint64) []byte {
	b := make([]byte, 0, r.In*4+256)
	b = append(b, `{"model":`...)
	b = strconv.AppendQuote(b, model)
	b = append(b, `,"messages":[{"role":"user","content":"`...)
	b = trace.AppendPrompt(b, r, blockTokens, unique)
	b = append(b, `"}],"stream":true,"stream_options":{"include_usage":true},"max_tokens":`...)
	b = strconv.AppendInt(b, int64(r.Out), 10)
	return append(b, '}')
}

// nonStreamBody turns a streamed request body into a non-stream one.
func nonStreamBody(b []byte) []byte {
	return bytes.Replace(b, []byte(`"stream":true,"stream_options":{"include_usage":true}`), []byte(`"stream":false`), 1)
}

// whole reads a non-stream answer: one JSON object with the message and the usage.
func whole(body io.Reader, o Options, r trace.Request, since func() int64, res *Result) {
	var v struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			Details          struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	err := json.NewDecoder(body).Decode(&v)
	res.TotalUS = since()
	res.TTFTUS = res.TotalUS
	switch {
	case err != nil:
		res.Class, res.Detail = errClass(err)
	case v.Usage == nil || len(v.Choices) == 0:
		res.Class, res.Detail = Wrong, "no usage or no choice"
	default:
		res.GotIn, res.GotOut, res.Cached = v.Usage.PromptTokens, v.Usage.CompletionTokens, v.Usage.Details.CachedTokens
		if o.CheckLength && res.GotOut != r.Out {
			res.Class, res.Detail = Wrong, fmt.Sprintf("usage %d, want %d", res.GotOut, r.Out)
		} else {
			res.Class = OK
		}
	}
}

// RunClosed is the closed loop other gateways' benchmarks use (k6 or Locust virtual users): vus clients, each
// sending the next request as soon as its last answer ended, for d. Requests are taken from the trace in order
// and cycled; AtUS is the actual send time and LagUS 0 (a closed loop has no plan to be late for). Its weakness is
// that a slow server slows the clients and hides its queue (coordinated omission): use it to compare with
// published numbers, and the open loop (Run) for our own judgement.
func RunClosed(ctx context.Context, t *trace.Trace, o Options, vus int, d time.Duration) []Result {
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Minute
	}
	dl := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{DialContext: dl.DialContext, MaxIdleConnsPerHost: 1 << 16, IdleConnTimeout: time.Minute,
		DisableCompression: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	start := time.Now()
	end := start.Add(d)
	var next atomic.Int64
	per := make([][]Result, vus) // each client appends only to its own slice
	var wg sync.WaitGroup
	for k := range vus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil && time.Now().Before(end) {
				i := int(next.Add(1) - 1)
				plan := time.Now()
				res := Result{Index: i, AtUS: plan.Sub(start).Microseconds(), Class: NetErr}
				r := t.Requests[i%len(t.Requests)]
				res.In, res.Out = r.In, r.Out
				one(ctx, c, t, o, plan, i, &res)
				per[k] = append(per[k], res)
			}
		}()
	}
	wg.Wait()
	var out []Result
	for _, rs := range per {
		out = append(out, rs...)
	}
	return out
}
