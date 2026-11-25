// Command mockllm serves N simulated LLM backends, one per port, with an OpenAI-compatible API
// and vLLM-style /metrics, plus an admin port for fault injection.
//
//	go run ./cmd/mockllm -backends 3 -port 18001 -admin-port 18000 -profile a100-35b
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"mockllm/engine"
	"mockllm/server"
)

func main() {
	addr := flag.String("addr", "127.0.0.1", "listen address")
	port := flag.Int("port", 18001, "port of the first backend; backend i listens on port+i")
	adminPort := flag.Int("admin-port", 18000, "admin port (faults, stats); 0 disables it")
	n := flag.Int("backends", 3, "number of backends")
	profileName := flag.String("profile", engine.A100_35B.Name, fmt.Sprintf("engine profile %v", engine.ProfileNames()))
	model := flag.String("model", "qwen3.6", "served model name")
	prefix := flag.String("prefix-caching", "profile", "prefix caching: on, off or profile")
	step := flag.Duration("step", 0, "override the profile's step base time (0: keep)")
	defOut := flag.Int("default-output", 256, "output tokens when a request sets no limit")
	seed := flag.Uint64("seed", 1, "seed for fault injection")
	flag.Parse()

	p, err := engine.Lookup(*profileName)
	if err != nil {
		fatal(err)
	}
	switch *prefix {
	case "on":
		p.PrefixCaching = true
	case "off":
		p.PrefixCaching = false
	}
	if *step > 0 {
		p.StepBase = *step
	}
	if err := p.Validate(); err != nil {
		fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opt := server.Options{DefaultOutputTokens: *defOut, Seed: *seed}
	var backends []*server.Backend
	var servers []*http.Server
	var wg sync.WaitGroup
	for i := range *n {
		b := server.NewBackend(i, *model, p)
		backends = append(backends, b)
		wg.Go(func() { b.Run(ctx) })
		servers = append(servers, newServer(net.JoinHostPort(*addr, strconv.Itoa(*port+i)), server.Handler(b, opt)))
	}
	if *adminPort > 0 {
		servers = append(servers, newServer(net.JoinHostPort(*addr, strconv.Itoa(*adminPort)), server.AdminHandler(backends)))
	}
	for _, s := range servers {
		go func() {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				fatal(err)
			}
		}()
	}
	slog.Info("mockllm ready", "profile", p.Name, "backends", *n, "first_port", *port,
		"admin_port", *adminPort, "prefix_caching", p.PrefixCaching)

	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	wg.Wait()
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
}

func fatal(err error) {
	slog.Error("mockllm", "err", err)
	os.Exit(1)
}
