// Package load replays a trace against an OpenAI-compatible server, open loop: every request is
// sent at its planned time whether or not earlier ones have finished, and its latency counts from
// the planned time. A slow server therefore cannot slow the arrivals and hide its own queue
// (coordinated omission).
package load

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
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
			one(ctx, c, t, o, start, i, &results[i])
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

func one(ctx context.Context, c *http.Client, t *trace.Trace, o Options, start time.Time, i int, res *Result) {
	r := t.Requests[i]
	body := Body(r, o.Model, t.Header.BlockTokens, t.Header.Seed<<32^uint64(i)<<1|1)
	plan := start.Add(r.At())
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
