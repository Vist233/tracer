// Command gateway is the composition root (design.md P6): it reads the configuration, builds every
// module, puts the stages in order, starts the listeners, and shuts everything down in order.
// It contains wiring only; no request logic lives here.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/metrics"
	"syscall"
	"time"

	"llmgateway/internal/capacity"
	"llmgateway/internal/clock"
	"llmgateway/internal/config"
	"llmgateway/internal/dispatch"
	"llmgateway/internal/observe"
	"llmgateway/internal/parse"
	"llmgateway/internal/pipeline"
	"llmgateway/internal/protocol"
	"llmgateway/internal/provider"
	"llmgateway/internal/proxy"
	"llmgateway/internal/route"
	"llmgateway/internal/server"
	"llmgateway/internal/telemetry"
)

func main() {
	path := flag.String("config", "", "path to the JSON config (empty: defaults)")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := config.Load(*path, os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	reload := make(chan func() (config.Config, error))
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() { // ends with the process
		for range hup {
			reload <- func() (config.Config, error) { return config.Load(*path, os.Getenv) }
		}
	}()
	if err := run(ctx, cfg, logger, nil, reload); err != nil {
		logger.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

// run builds the gateway and serves until ctx is cancelled. ready, if set, receives the bound
// addresses (tests use port 0).
func run(ctx context.Context, cfg config.Config, logger *slog.Logger, ready func(public, admin, ops string), reload <-chan func() (config.Config, error)) error {
	clk := clock.Real{}
	reg := telemetry.NewRegistry()

	reqlog, err := telemetry.NewRequestLog(cfg.RequestLog.Dir, cfg.RequestLog.QueueSize, cfg.RequestLog.KeepDays, time.Now, reg)
	if err != nil {
		return fmt.Errorf("request log: %w", err)
	}
	defer reqlog.Close()

	t := cfg.Timeouts
	sender := &proxy.Sender{
		Clock: clk, M: proxy.NewMetrics(reg),
		MaxResponseBytes: cfg.Limits.MaxResponseBytes, SettleBytesPerToken: cfg.Estimate.SettleBytesPerToken,
		T: proxy.Timeouts{
			UpstreamHeader: t.UpstreamHeader.Std(), FirstContent: t.FirstToken.Std(), IdleGap: t.IdleGap.Std(),
			ClientWrite: t.ClientWrite.Std(), StreamTotal: t.StreamTotal.Std(), NonStreamTotal: t.NonStreamTotal.Std(),
			KeepAliveAfter: t.KeepAliveAfter.Std(), KeepAliveEvery: t.KeepAliveEvery.Std(),
		},
	}
	d := dispatch.New(sender.Send, capacity.New(), route.Ordered, clk, rand.Float64, dispatch.NewMetrics(reg))
	if err := loadTable(d, cfg); err != nil {
		return err
	}
	defer d.Close()
	// Phase 1 order. Later phases insert auth, guard, estimate, limiter, billing and router here.
	pl, err := pipeline.New(clk, parse.Stage{Clock: clk}, d)
	if err != nil {
		return err
	}
	rec := observe.New(reg, reqlog, clk, pl.Names())

	start := time.Now().Unix()
	srv, err := server.New(server.Options{
		Config: cfg, Clock: clk, Chat: pl, Logger: logger, OnDone: rec.Done,
		Models: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(protocol.ModelList(d.Models(), start, "llm-gateway"))
		}),
		Metrics: reg.Handler(),
	})
	if err != nil {
		return err
	}
	reg.GaugeFunc("llmgw_open_requests", "Requests in progress.", func() float64 { return float64(srv.OpenRequests()) })
	reg.GaugeFunc("llmgw_body_bytes", "Request-body bytes held in memory (budget D-41).", func() float64 { return float64(srv.BodyBytes()) })
	reg.GaugeFunc("llmgw_goroutines", "Goroutines.", func() float64 { return float64(runtime.NumGoroutine()) })
	reg.GaugeFunc("llmgw_heap_objects_bytes", "Bytes of live heap objects (memory per stream = delta / streams).", heapBytes)

	if err := srv.Start(); err != nil {
		return err
	}
	if ready != nil {
		ready(srv.Addrs())
	}
	for {
		select {
		case <-ctx.Done():
			return srv.Shutdown()
		case err := <-srv.Err():
			_ = srv.Shutdown()
			return fmt.Errorf("listener failed: %w", err)
		case next := <-reload:
			// Channels and routing only; a bad file changes nothing.
			if next, err := next(); err != nil {
				logger.Error("reload refused", "err", err)
			} else if err := loadTable(d, next); err != nil {
				logger.Error("reload refused", "err", err)
			} else {
				logger.Info("reloaded", "channels", len(next.Channels))
			}
		}
	}
}

// loadTable builds the channel table of a configuration and swaps it in.
func loadTable(d *dispatch.Stage, cfg config.Config) error {
	var specs []dispatch.Spec
	for _, ch := range cfg.Channels {
		p, err := provider.Parse(ch.Profile)
		if err != nil {
			return fmt.Errorf("channel %s: %w", ch.ID, err)
		}
		specs = append(specs, dispatch.Spec{ID: ch.ID, BaseURL: ch.BaseURL, APIKey: ch.APIKey, Profile: p, Models: ch.Models})
	}
	return d.Load(specs, cfg.Routing, proxy.UpstreamOptions{
		MaxIdleConns: cfg.Pool.MaxIdleConns, IdleConnTimeout: cfg.Pool.IdleConnTimeout, ConnectTimeout: cfg.Timeouts.UpstreamConnect.Std(),
	})
}

// heapBytes reads live heap object bytes from runtime/metrics (no stop-the-world, unlike
// runtime.ReadMemStats), so scraping it is cheap.
func heapBytes() float64 {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return float64(sample[0].Value.Uint64())
}
