package experiment

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loadgen/load"
	"loadgen/report"
)

// Usage is what the gateway process consumed (zero for direct variants).
type Usage struct {
	OverheadMS      float64 `json:"overhead_ms"` // mean time added by the gateway (its own marks)
	PeakOpen        float64 `json:"peak_open"`
	PeakHeapMB      float64 `json:"peak_heap_mb"`
	PeakRSSMB       float64 `json:"peak_rss_mb"`
	HeapPerStreamKB float64 `json:"heap_per_stream_kb"` // at the sample with most open streams
	RSSPerStreamKB  float64 `json:"rss_per_stream_kb"`
	CPUPer1000      float64 `json:"cpu_s_per_1000"`
	Goroutines      float64 `json:"peak_goroutines"`
}

// Procs starts the real binaries. Ports 18300-18390 must be free.
type Procs struct {
	Gateway, Mock string // binaries
	Work          string // scratch directory
	// GatewayPrefix and MockPrefix run before the binary, for example taskset -c 0-3 (must exec).
	GatewayPrefix, MockPrefix []string
}

const (
	mockURL    = "http://127.0.0.1:18301"
	mockAdmin  = "http://127.0.0.1:18300"
	gatewayURL = "http://127.0.0.1:18380"
	opsURL     = "http://127.0.0.1:18390"
)

// Exec implements Exec with fresh processes.
func (p Procs) Exec(ctx context.Context, s Spec, v Variant, rate float64, repeat int) (run Run, raw []load.Result, err error) {
	run = Run{Variant: v.Name, Rate: rate, Repeat: repeat}
	w := s.Workload
	w.Rate, w.Seed = rate, w.Seed+uint64(repeat) // the same trace for every variant
	t, err := w.Trace()
	if err != nil {
		return run, nil, err
	}
	for _, u := range []string{mockAdmin, opsURL} { // a stranger's answer would be measured as ours
		if c, err := net.DialTimeout("tcp", strings.TrimPrefix(u, "http://"), time.Second); err == nil {
			c.Close()
			return run, nil, fmt.Errorf("%s is in use: another experiment is running", u)
		}
	}
	args := []string{"-port", "18301", "-admin-port", "18300", "-backends", strconv.Itoa(max(s.Mock.Backends, 1)), "-profile", s.Mock.Profile}
	if s.Mock.Step != "" {
		args = append(args, "-step", s.Mock.Step)
	}
	mock, err := p.start("mock", p.MockPrefix, p.Mock, args...)
	if err != nil {
		return run, nil, err
	}
	defer stop(mock)
	if err := ready(ctx, mockAdmin+"/mock/stats"); err != nil {
		return run, nil, fmt.Errorf("mock: %w", err)
	}
	opt := load.Options{URL: mockURL, Model: "qwen3.6", CheckLength: true, NonStream: s.NonStream}
	var gw *exec.Cmd
	samples := make(chan Usage, 1)
	watch, endWatch := context.WithCancel(ctx)
	defer endWatch()
	if !v.Direct {
		cfg := filepath.Join(p.Work, "gateway.json")
		if err := writeJSON(cfg, merge(baseConfig(filepath.Join(p.Work, "logs")), v.Config)); err != nil {
			return run, nil, err
		}
		if gw, err = p.start("gateway", p.GatewayPrefix, p.Gateway, "-config", cfg); err != nil {
			return run, nil, err
		}
		defer stop(gw)
		if err := ready(ctx, opsURL+"/healthz"); err != nil {
			return run, nil, fmt.Errorf("gateway: %w", err)
		}
		opt.URL = gatewayURL
		go func() { samples <- sample(watch, gw.Process.Pid) }()
	}
	faults, endFaults := context.WithCancel(ctx)
	faulted := make(chan error, 1)
	go func() { faulted <- inject(faults, s.Mock.Faults) }()
	if s.Closed {
		raw = load.RunClosed(ctx, t, opt, int(rate), secs(s.Workload.DurationS))
	} else {
		raw = load.Run(ctx, t, opt)
	}
	endFaults()
	if err := <-faulted; err != nil {
		return run, nil, err
	}
	if ctx.Err() != nil {
		return run, nil, ctx.Err()
	}
	if run.Sent, err = received(ctx); err != nil {
		return run, raw, err
	}
	run.Summary = report.Summarize(raw, s.reportOptions())
	if gw != nil {
		endWatch()
		run.Usage = <-samples
		m, err := scrape(ctx)
		if err != nil {
			return run, raw, fmt.Errorf("the gateway did not survive the run: %w", err)
		}
		if n := m["tracer_overhead_seconds_count"]; n > 0 {
			run.Usage.OverheadMS = 1000 * m["tracer_overhead_seconds_sum"] / n
		}
		stop(gw)
		if ps := gw.ProcessState; ps != nil && len(raw) > 0 {
			run.Usage.CPUPer1000 = (ps.UserTime() + ps.SystemTime()).Seconds() / float64(len(raw)) * 1000
		}
	}
	select {
	case <-time.After(secs(max(s.CooldownS, 1))):
	case <-ctx.Done():
	}
	return run, raw, nil
}

// baseConfig is the reference gateway configuration. The load generator is a trusted proxy here, so
// its CF-Connecting-IP is believed, as Cloudflare's is in production.
func baseConfig(logs string) map[string]any {
	return map[string]any{
		"listen":          map[string]any{"public": "127.0.0.1:18380", "admin": "127.0.0.1:18381", "ops": "127.0.0.1:18390"},
		"channels":        []any{map[string]any{"id": "mock", "base_url": mockURL, "profile": "openai", "models": map[string]any{"qwen3.6": "qwen3.6"}}},
		"routing":         map[string]any{"qwen3.6": []any{"mock"}},
		"limits":          map[string]any{"max_context_tokens": 200000},
		"trusted_proxies": []any{"127.0.0.0/8"},
		"request_log":     map[string]any{"dir": logs},
	}
}

// inject posts the faults at their times, counted from now, until done or ctx ends.
func inject(ctx context.Context, faults []Fault) error {
	start := time.Now()
	faults = slices.Clone(faults)
	slices.SortStableFunc(faults, func(a, b Fault) int { return cmp.Compare(a.AtS, b.AtS) })
	for _, f := range faults {
		select {
		case <-time.After(time.Until(start.Add(secs(f.AtS)))):
		case <-ctx.Done():
			return nil
		}
		b, _ := json.Marshal(f.Set)
		resp, err := http.Post(fmt.Sprintf("%s/mock/faults?backend=%d", mockAdmin, f.Backend), "application/json", bytes.NewReader(b))
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("fault %s refused: %d", b, resp.StatusCode)
		}
	}
	return nil
}

// received is the number of requests each backend has seen.
func received(ctx context.Context) ([]uint64, error) {
	b, err := get(ctx, mockAdmin+"/mock/stats")
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Requests uint64 `json:"requests"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, err
	}
	var out []uint64
	for _, r := range rows {
		out = append(out, r.Requests)
	}
	return out, nil
}

// merge returns base with patch applied: objects merge, everything else replaces.
func merge(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		b, okB := out[k].(map[string]any)
		p, okP := v.(map[string]any)
		if okB && okP {
			v = merge(b, p)
		}
		out[k] = v
	}
	return out
}

func (p Procs) start(name string, prefix []string, bin string, args ...string) (*exec.Cmd, error) {
	if err := os.MkdirAll(filepath.Join(p.Work, "logs"), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(filepath.Join(p.Work, name+".log"))
	if err != nil {
		return nil, err
	}
	defer f.Close() // the child has its own copy
	argv := append(append(append([]string{}, prefix...), bin), args...)
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdout, c.Stderr = f, f
	return c, c.Start()
}

func stop(c *exec.Cmd) {
	if c.ProcessState != nil {
		return
	}
	_ = c.Process.Signal(syscall.SIGTERM)
	kill := time.AfterFunc(40*time.Second, func() { _ = c.Process.Kill() })
	defer kill.Stop()
	_ = c.Wait()
}

func ready(ctx context.Context, url string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := get(ctx, url)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("not ready: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func get(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func scrape(ctx context.Context) (map[string]float64, error) {
	b, err := get(ctx, opsURL+"/metrics")
	if err != nil {
		return nil, err
	}
	return parseMetrics(string(b)), nil
}

func parseMetrics(text string) map[string]float64 {
	out := map[string]float64{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		name, val, ok := strings.Cut(sc.Text(), " ")
		if !ok || strings.HasPrefix(name, "#") {
			continue
		}
		if v, err := strconv.ParseFloat(val, 64); err == nil {
			out[name] = v
		}
	}
	return out
}

// sample reads the gateway's gauges and RSS twice a second until ctx ends.
func sample(ctx context.Context, pid int) Usage {
	var u Usage
	heap0, rss0 := math.NaN(), 0.0
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if m, err := scrape(ctx); err == nil {
			heap, open, rss := m["tracer_heap_objects_bytes"], m["tracer_open_streams"], rssKB(pid)
			if math.IsNaN(heap0) {
				heap0, rss0 = heap, rss
			}
			u.PeakHeapMB = max(u.PeakHeapMB, heap/(1<<20))
			u.PeakRSSMB = max(u.PeakRSSMB, rss/1024)
			u.Goroutines = max(u.Goroutines, m["tracer_goroutines"])
			if open > u.PeakOpen {
				u.PeakOpen = open
				u.HeapPerStreamKB = (heap - heap0) / 1024 / open
				u.RSSPerStreamKB = (rss - rss0) / open
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return u
		}
	}
}

func rssKB(pid int) float64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return v
}

func round3(v float64) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 3, 64), 64)
	return f
}
