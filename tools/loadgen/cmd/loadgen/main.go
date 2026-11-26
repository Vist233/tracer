// Command loadgen makes workload traces and replays them, open loop.
//
//	loadgen pairs -in sharegpt.json -out pairs.json
//	loadgen gen -workload short -pairs pairs.json -rate 5 -duration 60 -out short.jsonl
//	loadgen run -trace short.jsonl -url http://127.0.0.1:8080 -warmup 10s -out results.jsonl
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"loadgen/load"
	"loadgen/report"
	"loadgen/trace"
	"loadgen/workload"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: loadgen pairs|gen|run [flags]")
		os.Exit(2)
	}
	cmds := map[string]func([]string) error{"pairs": pairs, "gen": gen, "run": run}
	f, ok := cmds[os.Args[1]]
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
	if err := f(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

// pairs extracts a sample of (input, output) lengths from ShareGPT: lengths only, no text.
func pairs(args []string) error {
	fs := flag.NewFlagSet("pairs", flag.ExitOnError)
	in := fs.String("in", "", "ShareGPT JSON file")
	out := fs.String("out", "", "output file")
	n := fs.Int("n", 20000, "pairs to keep")
	per := fs.Float64("bytes-per-token", 3.8, "bytes per token (D-42)")
	_ = fs.Parse(args)
	f, err := os.Open(*in)
	if err != nil {
		return err
	}
	defer f.Close()
	p, err := trace.ShareGPTPairs(f, *per)
	if err != nil {
		return err
	}
	return create(*out, func(w *bufio.Writer) error { return json.NewEncoder(w).Encode(p.Sample(*n, 1)) })
}

func gen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	var w workload.Spec
	fs.StringVar(&w.Workload, "workload", "short", "short, long, mixed, agent or fixed")
	fs.StringVar(&w.Data, "data", "../../../datasets", "dataset directory")
	fs.StringVar(&w.Arrivals, "arrivals", trace.Poisson, "poisson, bursty or uniform")
	fs.Float64Var(&w.Rate, "rate", 1, "requests per second")
	fs.Float64Var(&w.DurationS, "duration", 60, "seconds")
	fs.Uint64Var(&w.Seed, "seed", 1, "seed")
	fs.IntVar(&w.MaxTokens, "max-tokens", 0, "drop requests longer than this (0: none)")
	fs.IntVar(&w.Keys, "keys", 100, "client keys")
	fs.IntVar(&w.IPs, "ips", 100, "client IPs")
	fs.IntVar(&w.FixedIn, "in", 512, "input tokens (fixed)")
	fs.IntVar(&w.FixedOut, "out-tokens", 64, "output tokens (fixed)")
	out := fs.String("out", "", "trace file")
	_ = fs.Parse(args)
	t, err := w.Trace()
	if err != nil {
		return err
	}
	return create(*out, func(b *bufio.Writer) error { return t.Write(b) })
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	path := fs.String("trace", "", "trace file")
	url := fs.String("url", "http://127.0.0.1:8080", "server base URL")
	model := fs.String("model", "qwen3.6", "model name")
	warm := fs.Duration("warmup", 0, "leave out requests planned before this")
	timeout := fs.Duration("timeout", 5*time.Minute, "per-request limit from its planned time")
	check := fs.Bool("check-length", true, "require exactly the planned output length (the mock's behaviour)")
	out := fs.String("out", "", "raw results (JSON lines)")
	keyFile := fs.String("keys", "", "file with one client key per line (a gateway with a store); trace keys map onto them")
	_ = fs.Parse(args)
	var keys []string
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		keys = strings.Fields(string(b))
		if len(keys) == 0 {
			return errors.New("no key in " + *keyFile)
		}
	}
	f, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := trace.Read(f)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rs := load.Run(ctx, t, load.Options{URL: *url, Model: *model, Timeout: *timeout, CheckLength: *check, Keys: keys})
	if *out != "" {
		if err := create(*out, func(w *bufio.Writer) error { return report.WriteResults(w, rs) }); err != nil {
			return err
		}
	}
	s := report.Summarize(rs, report.Options{Warmup: *warm, Duration: time.Duration(t.Header.DurationS * float64(time.Second))})
	fmt.Print(s.Text())
	if !s.Valid {
		return errors.New("invalid run")
	}
	return nil
}

func create(path string, fn func(*bufio.Writer) error) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	if err := errors.Join(fn(w), w.Flush()); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
