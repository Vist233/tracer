// Command gateway is the composition root: it reads the configuration, builds every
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

	"github.com/Vist233/tracer/internal/admin"
	"github.com/Vist233/tracer/internal/auth"
	"github.com/Vist233/tracer/internal/budget"
	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/dispatch"
	"github.com/Vist233/tracer/internal/journal"
	"github.com/Vist233/tracer/internal/observe"
	"github.com/Vist233/tracer/internal/parse"
	"github.com/Vist233/tracer/internal/pipeline"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/provider"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/server"
	"github.com/Vist233/tracer/internal/store"
	"github.com/Vist233/tracer/internal/telemetry"
)

func main() {
	path := flag.String("config", "", "path to the JSON config (empty: defaults)")
	routePolicy := flag.String("route", "ordered", "routing policy: ordered (the route's order), affinity (each conversation keeps one channel, for the prompt cache) or round-robin")
	flag.Parse()
	var policy route.Policy
	switch *routePolicy {
	case "ordered":
		policy = route.Ordered
	case "affinity":
		policy = route.NewAffinity()
	case "round-robin":
		policy = route.NewRoundRobin()
	default:
		fmt.Fprintf(os.Stderr, "unknown -route policy %q (want ordered, affinity or round-robin)\n", *routePolicy)
		os.Exit(2)
	}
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
	if err := runWithPolicy(ctx, cfg, policy, logger, nil, reload); err != nil {
		logger.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

// run builds the gateway with ordered routing and serves until ctx is cancelled.
func run(ctx context.Context, cfg config.Config, logger *slog.Logger, ready func(public, admin, ops string), reload <-chan func() (config.Config, error)) error {
	return runWithPolicy(ctx, cfg, route.Ordered, logger, ready, reload)
}

// runWithPolicy builds the gateway with the given route policy and serves until ctx is cancelled.
// ready, if set, receives the bound addresses (tests use port 0).
func runWithPolicy(ctx context.Context, cfg config.Config, policy route.Policy, logger *slog.Logger, ready func(public, admin, ops string), reload <-chan func() (config.Config, error)) error {
	clk := clock.Real{}
	reg := telemetry.NewRegistry()

	reqlog, err := telemetry.NewRequestLog(cfg.RequestLog.Dir, cfg.RequestLog.QueueSize, cfg.RequestLog.KeepDays, time.Now, reg)
	if err != nil {
		return fmt.Errorf("request log: %w", err)
	}
	defer reqlog.Close()
	faillog, err := telemetry.NewFailureLog(cfg.RequestLog.Dir, cfg.RequestLog.QueueSize, time.Now, reg)
	if err != nil {
		return fmt.Errorf("failure log: %w", err)
	}
	defer faillog.Close()

	t := cfg.Timeouts
	sender := &proxy.Sender{
		Clock: clk, M: proxy.NewMetrics(reg),
		MaxResponseBytes: cfg.Limits.MaxResponseBytes, SettleBytesPerToken: cfg.Estimate.SettleBytesPerToken,
		T: proxy.Timeouts{
			UpstreamHeader: t.UpstreamHeader.Std(), FirstContent: t.FirstToken.Std(), IdleGap: t.IdleGap.Std(),
			ClientWrite: t.ClientWrite.Std(), StreamTotal: t.StreamTotal.Std(), NonStreamTotal: t.NonStreamTotal.Std(),
			KeepAliveAfter: t.KeepAliveAfter.Std(), KeepAliveEvery: t.KeepAliveEvery.Std(),
			PrefillBytesPerSecond: float64(cfg.UpstreamTimeouts.PrefillTokensPerSecond) * cfg.Estimate.SettleBytesPerToken,
		},
	}
	if policy == nil {
		policy = route.Ordered
	}
	d := dispatch.New(sender.Send, policy, clk, rand.Float64, dispatch.NewMetrics(reg))
	if err := loadTable(d, cfg); err != nil {
		return err
	}
	defer d.Close()
	// Keys are checked in the server before the body (auth); with a store, the budget stage admits each request
	// between parse and dispatch, and its loop talks to PostgreSQL in the background (D-58, D-62).
	stages := []pipeline.Stage{parse.Stage{Clock: clk}}
	var who func(http.Header, time.Time) (*reqctx.Principal, *protocol.Error)
	var adminAPI http.Handler
	stopBudget := func() {}
	if cfg.Store.PostgresURL != "" {
		bud := budget.New(budget.Options{Clock: clk, Reg: reg, StreamTotal: t.StreamTotal.Std(), NonStreamTotal: t.NonStreamTotal.Std(), Attempts: dispatch.MaxAttempts})
		st, keys, closeStore, err := openKeys(ctx, cfg, logger, reg, bud.SetPrices)
		if err != nil {
			return err
		}
		defer closeStore()
		bud.UseBank(st)
		if cfg.Store.RedisURL != "" { // optional: limits shared by every gateway (D-62)
			lim, warning, err := store.OpenRedis(ctx, cfg.Store.RedisURL)
			if err != nil {
				return err
			}
			defer lim.Close()
			if warning != "" {
				logger.Warn(warning)
			}
			bud.UseShared(lim)
		}
		who = keys.Who
		adminAPI = admin.Handler(st, cfg.Store.AdminToken, func() []admin.Channel { return channelsView(d, clk.Now()) })
		stages = append(stages, &budget.Stage{B: bud, ReserveBytesPerToken: cfg.Estimate.ReserveBytesPerToken})
		bctx, cancel := context.WithCancel(context.Background()) // outlives ctx: the loop flushes after the drain
		done := make(chan struct{})
		go func() { defer close(done); bud.Run(bctx) }() // stopped by stopBudget, after the server drained
		reg.GaugeFunc("tracer_budget_pending_charges", "Charges waiting for the flush.", func() float64 { return float64(bud.Pending()) })
		stopBudget = func() { cancel(); <-done } // twice is harmless: done stays closed
		defer stopBudget()                       // every way out, a failed start too (BUG-67)
	}
	d.SetQueue(cfg.Queue.MaxWait.Std(), cfg.Queue.PerKey, cfg.Queue.PerModel)
	stages = append(stages, d)
	pl, err := pipeline.New(clk, stages...)
	if err != nil {
		return err
	}
	rec := observe.New(reg, reqlog, clk, pl.Names())
	rec.UseFailures(faillog)
	var onStart func(*reqctx.RequestContext)
	switch jc := cfg.Journal; {
	case jc.Dir != "" && jc.Key == nil:
		logger.Warn("journal off", "reason", jc.Off)
	case jc.Dir != "":
		j, err := journal.New(journal.Options{Dir: jc.Dir, Key: jc.Key, Instance: cfg.Store.Instance, QueueBytes: jc.QueueBytes,
			SyncEvery: jc.SyncEvery.Std(), KeepDays: jc.KeepDays, Now: time.Now, Reg: reg})
		if err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		defer j.Close(5 * time.Second) // after the server drained: the last records are written, within 5 s
		rec.UseJournal(j)
		capture := int(cfg.Limits.MaxResponseBytes)
		onStart = func(rc *reqctx.RequestContext) { rc.Capture, rc.OnBody = capture, rec.Body }
	}

	start := time.Now().Unix()
	srv, err := server.New(server.Options{
		Config: cfg, Clock: clk, Chat: pl, Logger: logger, OnDone: rec.Done, OnStart: onStart, Auth: who, Admin: adminAPI,
		Models: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(protocol.ModelList(d.ModelsFor(reqctx.WhoFrom(r.Context())), start, "tracer"))
		}),
		Metrics: reg.Handler(),
	})
	if err != nil {
		return err
	}
	reg.GaugeFunc("tracer_open_requests", "Requests in progress.", func() float64 { return float64(srv.OpenRequests()) })
	reg.GaugeFunc("tracer_body_bytes", "Request-body bytes held in memory (budget D-41).", func() float64 { return float64(srv.BodyBytes()) })
	reg.GaugeFunc("tracer_sched_wait_p99_seconds", "99th percentile of the time a goroutine waited for a CPU, last sample (overload guard, BUG-87).", func() float64 { _, p, _ := srv.Overload(); return p.Seconds() })
	reg.GaugeFunc("tracer_shed_total", "Requests refused because the process was out of CPU (overload guard, BUG-87).", func() float64 { _, _, n := srv.Overload(); return float64(n) })
	reg.GaugeFunc("tracer_places_resting", "Places (a channel, or a model on one) resting after refusals now.", func() float64 {
		return float64(resting(d, clk.Now()))
	})
	reg.GaugeFunc("tracer_goroutines", "Goroutines.", func() float64 { return float64(runtime.NumGoroutine()) })
	reg.GaugeFunc("tracer_heap_objects_bytes", "Bytes of live heap objects (memory per stream = delta / streams).", heapBytes)

	if err := srv.Start(); err != nil {
		return err
	}
	if ready != nil {
		ready(srv.Addrs())
	}
	for {
		select {
		case <-ctx.Done():
			err := srv.Shutdown()
			// Every request must have settled before the last flush; a handler that ignores cancellation is
			// waited for at most a little longer (BUG-63).
			for t0 := time.Now(); srv.OpenRequests() > 0 && time.Since(t0) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
			}
			stopBudget() // flush once more and give the leases back
			return err
		case err := <-srv.Err():
			_ = srv.Shutdown()
			stopBudget()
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

// openKeys connects to PostgreSQL, brings the schema up to date, loads the keys and reloads them every
// key_reload until ctx ends. Without keys at start the gateway does not start: it cannot tell anybody apart.
func openKeys(ctx context.Context, cfg config.Config, logger *slog.Logger, reg *telemetry.Registry, setPrices func(map[string]budget.Price)) (*store.Store, *auth.Keys, func(), error) {
	st, err := store.Open(ctx, cfg.Store.PostgresURL, cfg.Store.Instance)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := st.Migrate(ctx); err != nil {
		st.Close()
		return nil, nil, nil, err
	}
	lctx, cancel := context.WithCancel(ctx)
	keys := &auth.Keys{}
	failed := reg.Counter("tracer_key_reload_failures_total", "Key reloads that failed; the last good keys stay in use.")
	load := func() error {
		sctx, stop := context.WithTimeout(lctx, cfg.Timeouts.KeyReload.Std())
		defer stop()
		snap, err := st.Snapshot(sctx)
		if err != nil {
			return err
		}
		keys.Load(entries(snap, func(id int64, err error) { logger.Error("key left out: bad limits", "key_id", id, "err", err) }))
		prices := make(map[string]budget.Price, len(snap.Prices))
		for _, p := range snap.Prices {
			prices[p.Model] = budget.Price{Input: p.Input, Cached: p.Cached, Output: p.Output, MaxOutput: int64(p.MaxOutput)}
		}
		setPrices(prices)
		return nil
	}
	if err := load(); err != nil {
		cancel()
		st.Close()
		return nil, nil, nil, err
	}
	reg.GaugeFunc("tracer_keys", "Usable client keys.", func() float64 { return float64(keys.Len()) })
	done := make(chan struct{})
	go func() { // stopped by the returned close (or ctx); close waits for it
		defer close(done)
		tick := time.NewTicker(cfg.Timeouts.KeyReload.Std())
		defer tick.Stop()
		for {
			select {
			case <-lctx.Done():
				return
			case <-tick.C:
				if err := load(); err != nil {
					failed.Inc()
					logger.Error("key reload failed; the last keys stay in use", "err", err)
				}
			}
		}
	}()
	return st, keys, func() { cancel(); <-done; st.Close() }, nil
}

// entries turns the store's keys into what auth keeps. Limits are parsed here, once per snapshot; a key whose
// limits cannot be read is left out (R-d: unknown limits are not "no limits"), and counted.
func entries(snap *store.Snapshot, bad func(keyID int64, err error)) []auth.Entry {
	out := make([]auth.Entry, 0, len(snap.Keys))
	for _, k := range snap.Keys {
		lim, err := reqctx.ParseLimits(k.Limits)
		if err != nil {
			bad(k.ID, err)
			continue
		}
		out = append(out, auth.Entry{Hash: k.Hash, Expires: k.Expires, Who: reqctx.Principal{
			KeyID: k.ID, AccountID: k.AccountID, Owner: k.Owner, Models: k.Models, Channels: k.Channels, Limits: lim,
		}})
	}
	return out
}

// loadTable builds the channel table of a configuration and swaps it in.
func loadTable(d *dispatch.Stage, cfg config.Config) error {
	var specs []dispatch.Spec
	for _, ch := range cfg.Channels {
		p, err := provider.Parse(ch.Profile)
		if err != nil {
			return fmt.Errorf("channel %s: %w", ch.ID, err)
		}
		specs = append(specs, dispatch.Spec{ID: ch.ID, BaseURL: ch.BaseURL, APIKey: ch.APIKey, Profile: p, Models: ch.Models, GrantedOnly: ch.Access == config.AccessGranted})
	}
	return d.Load(specs, cfg.Routing, proxy.UpstreamOptions{
		MaxIdleConns: cfg.Pool.MaxIdleConns, IdleConnTimeout: cfg.Pool.IdleConnTimeout, ConnectTimeout: cfg.Timeouts.UpstreamConnect.Std(),
	})
}

// channelsView is the admin API's view of the running channels (the seam between dispatch and admin, which
// may not import each other).
func channelsView(d *dispatch.Stage, now time.Time) []admin.Channel {
	var out []admin.Channel
	for _, ch := range d.Channels() {
		c := admin.Channel{ID: ch.ID, GrantedOnly: ch.GrantedOnly, Models: ch.Models}
		for _, p := range ch.Places {
			pl := admin.Place{Model: p.Model, Inflight: p.Inflight, Requests: p.Requests, Resting: now.Before(p.RestUntil)}
			if !p.RestUntil.IsZero() {
				pl.RestUntil, pl.RestReason = &p.RestUntil, p.RestReason
			}
			c.Places = append(c.Places, pl)
		}
		out = append(out, c)
	}
	return out
}

// resting counts the places resting now, read at scrape time.
func resting(d *dispatch.Stage, now time.Time) (n int) {
	for _, ch := range d.Channels() {
		for _, p := range ch.Places {
			if now.Before(p.RestUntil) {
				n++
			}
		}
	}
	return n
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
