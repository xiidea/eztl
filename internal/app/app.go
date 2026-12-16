// Package app is the composition root of a worker: it turns configuration and
// definitions into wired adapters, the state store, the scheduler and the
// probe server, and keeps them in sync with the definitions at runtime.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiidea/eztl/internal/adapters/destination/rdbmsdest"
	"github.com/xiidea/eztl/internal/adapters/source/rdbmssource"
	"github.com/xiidea/eztl/internal/adapters/source/restsource"
	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/adapters/transform"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/engine"
	"github.com/xiidea/eztl/internal/platform/httpserver"
	"github.com/xiidea/eztl/internal/platform/metrics"
	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/registry"
	"github.com/xiidea/eztl/internal/schedule"
)

// DefaultRegistry returns a registry with every built-in adapter. To add a new
// adapter, implement the port and register it here (or on the returned Set
// from your own main) — the engine needs no changes.
func DefaultRegistry() *registry.Set {
	r := registry.NewSet()
	r.Sources.MustRegister("rdbms", rdbmssource.New)
	r.Sources.MustRegister("rest", restsource.New)
	transform.RegisterBuiltins(r.Transforms)
	r.Destinations.MustRegister("rdbms", rdbmsdest.New)
	return r
}

// Options are optional App dependencies.
type Options struct {
	Version string           // reported in heartbeats
	Keys    *secrets.Keyring // defaults to ETL_CRYPTO_KEY* from the environment
}

// App is a runnable worker.
type App struct {
	cfg  *config.Config
	log  *slog.Logger
	reg  *registry.Set
	opts Options

	conns      *connManager
	httpClient *http.Client // for inline (connection-less) REST sources

	Store     *sqlstore.Store
	Repo      *definitions.Repo // nil in file mode
	Defs      definitions.Source
	Scheduler *engine.Scheduler
	Metrics   *metrics.Metrics
	startedAt time.Time

	mu          sync.Mutex
	revision    int64
	loaded      bool
	buildErrors map[string]string
	built       map[*engine.Pipeline][]string // instance -> connection keys it captured
}

// New wires a worker. Nothing touches the network: pools open lazily. In
// file mode every pipeline is built here, so New doubles as deep validation.
func New(cfg *config.Config, reg *registry.Set, log *slog.Logger, opts ...Options) (*App, error) {
	a := &App{
		cfg: cfg, log: log, reg: reg, conns: newConnManager(), Metrics: metrics.New(),
		buildErrors: map[string]string{}, built: map[*engine.Pipeline][]string{}, startedAt: time.Now(),
		httpClient: &http.Client{Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 16,
			IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
		}},
	}
	if len(opts) > 0 {
		a.opts = opts[0]
	}
	if err := a.conns.Sync(cfg.Connections); err != nil {
		return nil, err
	}
	sh, _ := a.conns.Current(cfg.Store.Connection)
	d, _ := sqldb.DialectFor(sh.sql.Dialect)
	st, err := sqlstore.New(sh.sql.DB, d, cfg.Store.TablePrefix)
	if err != nil {
		a.Close()
		return nil, err
	}
	a.Store = st

	switch cfg.Definitions.Source {
	case config.DefinitionsDatabase:
		keys := a.opts.Keys
		if keys == nil {
			if keys, err = secrets.FromEnv(os.LookupEnv); err != nil {
				a.Close()
				return nil, err
			}
		}
		a.Repo = definitions.NewRepo(st, keys)
		a.Defs = definitions.DatabaseSource{Repo: a.Repo, FileConns: cfg.Connections}
	default:
		a.Defs = definitions.FileSource{Cfg: cfg}
	}

	a.Scheduler, err = engine.NewScheduler(engine.SchedulerConfig{
		InstanceID:        cfg.Engine.InstanceID,
		TickInterval:      cfg.Engine.TickInterval,
		TickJitter:        cfg.Engine.TickJitter,
		MaxConcurrentRuns: cfg.Engine.MaxConcurrentRuns,
		LeaseTTL:          cfg.Store.LeaseTTL,
		DrainTimeout:      cfg.Engine.ShutdownTimeout,
		Requests:          st,
	}, st, nil, log, a.Metrics)
	if err != nil {
		a.Close()
		return nil, err
	}

	if cfg.Definitions.Source != config.DefinitionsDatabase {
		if err := a.Reload(context.Background()); err != nil {
			a.Close()
			return nil, err
		}
		if errs := a.BuildErrors(); len(errs) > 0 {
			a.Close()
			return nil, joinErrors(errs)
		}
	}
	return a, nil
}

// Pipelines returns the pipelines currently scheduled.
func (a *App) Pipelines() []*engine.Pipeline { return a.Scheduler.Pipelines() }

// BuildErrors returns definitions that failed to build on the last reload.
func (a *App) BuildErrors() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]string, len(a.buildErrors))
	for k, v := range a.buildErrors {
		out[k] = v
	}
	return out
}

// Revision is the definitions revision currently applied.
func (a *App) Revision() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.revision
}

// Reload loads the definitions, syncs connection pools, rebuilds pipelines
// and reconciles the scheduler. A definition that fails to build is skipped
// and reported; it never stops the other pipelines.
func (a *App) Reload(ctx context.Context) error {
	snap, err := a.Defs.Load(ctx)
	if err != nil {
		return fmt.Errorf("load definitions: %w", err)
	}
	errs := map[string]string{}
	for k, v := range snap.Errors {
		errs[k] = v
	}
	if err := a.conns.Sync(snap.Connections); err != nil {
		return err
	}
	var pipelines []*engine.Pipeline
	for _, pc := range snap.Pipelines {
		rec := a.conns.recorder()
		p, err := BuildPipeline(pc, a.reg, rec, a.httpClient, a.log)
		if err != nil {
			errs["pipeline:"+pc.ID] = err.Error()
			continue
		}
		keys := rec.keys()
		p.Version = fingerprint(pc) + "|" + strings.Join(keys, ",")
		a.mu.Lock()
		a.built[p] = keys
		a.mu.Unlock()
		pipelines = append(pipelines, p)
	}
	res, err := a.Scheduler.Reconcile(pipelines)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.revision, a.loaded, a.buildErrors = snap.Revision, true, errs
	a.mu.Unlock()
	if len(res.Added)+len(res.Updated)+len(res.Removed) > 0 {
		a.log.Info("definitions applied", "revision", snap.Revision, "added", res.Added,
			"updated", res.Updated, "removed", res.Removed, "unchanged", len(res.Unchanged))
	}
	for k, v := range errs {
		a.log.Error("definition skipped", "definition", k, "err", v)
	}
	a.gc()
	return nil
}

// gc forgets replaced pipeline instances once their runs have finished and
// closes connection pools nothing references any more.
func (a *App) gc() {
	current := map[*engine.Pipeline]bool{}
	for _, p := range a.Scheduler.Pipelines() {
		current[p] = true
	}
	a.mu.Lock()
	inUse := map[string]bool{}
	for p, keys := range a.built {
		if !current[p] && !a.Scheduler.IsRunning(p) {
			delete(a.built, p)
			continue
		}
		for _, k := range keys {
			inUse[k] = true
		}
	}
	a.mu.Unlock()
	a.conns.GC(inUse)
}

// BuildPipeline turns a pipeline definition into an executable pipeline using
// the registry factories (shared by workers, `-validate` and the admin API).
func BuildPipeline(pc config.PipelineConfig, reg *registry.Set, conns ports.ConnectionProvider, hc *http.Client, log *slog.Logger) (*engine.Pipeline, error) {
	wrap := func(err error) error { return fmt.Errorf("pipeline %q: %w", pc.ID, err) }
	sched, err := schedule.Parse(pc.Schedule.Cron, pc.Schedule.Interval, pc.Schedule.Timezone)
	if err != nil {
		return nil, wrap(err)
	}
	bc := ports.BuildContext{
		PipelineID: pc.ID, BatchSize: pc.Batch.Size, HTTPClient: hc, Connections: conns,
		Logger: log.With("pipeline", pc.ID),
	}
	src, err := reg.Sources.Build(pc.Source.Type, bc, pc.Source.Options)
	if err != nil {
		return nil, wrap(err)
	}
	var chain transform.Chain
	for i, tc := range pc.Transforms {
		t, err := reg.Transforms.Build(tc.Type, bc, tc.Options)
		if err != nil {
			return nil, wrap(fmt.Errorf("transforms[%d]: %w", i, err))
		}
		chain = append(chain, t)
	}
	dst, err := reg.Destinations.Build(pc.Destination.Type, bc, pc.Destination.Options)
	if err != nil {
		return nil, wrap(err)
	}
	p := &engine.Pipeline{
		ID: pc.ID, Schedule: sched, Source: src, Destination: dst,
		Concurrency: engine.Concurrency{
			Buffer: pc.Batch.Buffer, TransformWorkers: pc.Batch.TransformWorkers, LoadWorkers: pc.Batch.LoadWorkers,
		},
		Retry:         pc.Retry,
		MaxAttempts:   pc.MaxAttempts,
		RunTimeout:    pc.RunTimeout,
		MisfireGrace:  pc.MisfireGrace,
		RunRetryDelay: pc.RunRetryDelay,
	}
	if len(chain) > 0 {
		p.Transformer = chain
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// WaitForStore pings the store (with backoff) and runs migrations if enabled.
func (a *App) WaitForStore(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Engine.StartupTimeout)
	defer cancel()
	pol := retry.Policy{MaxAttempts: 100, InitialBackoff: 250 * time.Millisecond, MaxBackoff: 5 * time.Second, Multiplier: 2,
		Classify: func(error) (bool, time.Duration) { return true, 0 },
		Notify: func(attempt int, err error, wait time.Duration) {
			a.log.Warn("state store not reachable yet", "attempt", attempt, "wait", wait, "err", err)
		}}
	if err := retry.Do(ctx, pol, a.Store.Ping); err != nil {
		return fmt.Errorf("state store unreachable: %w", err)
	}
	if *a.cfg.Store.AutoMigrate {
		if err := retry.Do(ctx, pol, a.Store.Migrate); err != nil {
			return fmt.Errorf("migrate state store: %w", err)
		}
	}
	return nil
}

// Run serves probes and runs the scheduler until ctx is cancelled, then
// drains. once=true runs each pipeline's current slot a single time and exits.
func (a *App) Run(ctx context.Context, once bool) error {
	if err := a.WaitForStore(ctx); err != nil {
		return err
	}
	if !a.isLoaded() {
		if err := a.Reload(ctx); err != nil {
			return err
		}
	}
	if once {
		return a.Scheduler.RunOnce(ctx)
	}
	srvCtx, stopSrv := context.WithCancel(context.Background())
	defer stopSrv()
	tick := a.cfg.Engine.TickInterval
	srv := httpserver.New(a.cfg.Engine.HTTPAddr, httpserver.Checks{
		Live: func() error {
			if since := time.Since(a.Scheduler.LastTick()); since > 3*tick+30*time.Second {
				return fmt.Errorf("scheduler loop stalled for %s", since)
			}
			return nil
		},
		Ready: func(ctx context.Context) error {
			if a.Scheduler.Draining() {
				return errors.New("draining")
			}
			return a.Store.Ping(ctx)
		},
		Metrics: a.Metrics.Render,
	}, a.log)
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Run(srvCtx) }()

	loopCtx, stopLoop := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); a.maintain(loopCtx) }()

	schedErr := a.Scheduler.Run(ctx) // returns after drain
	stopLoop()
	<-loopDone
	a.unregister()
	stopSrv()
	return errors.Join(schedErr, <-srvErr)
}

func (a *App) isLoaded() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loaded
}

// maintain polls for definition changes, collects retired pools and writes
// heartbeats until ctx is done.
func (a *App) maintain(ctx context.Context) {
	interval := a.cfg.Definitions.PollInterval
	t := time.NewTicker(interval)
	defer t.Stop()
	a.heartbeat(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(ctx, interval)
		if rev, err := a.Defs.Revision(rctx); err != nil {
			a.log.Warn("definitions revision check failed", "err", err)
		} else if rev != a.Revision() {
			if err := a.Reload(rctx); err != nil {
				a.log.Error("definitions reload failed; keeping the current set", "err", err)
			}
		} else {
			a.gc()
		}
		cancel()
		a.heartbeat(ctx)
	}
}

func (a *App) heartbeat(ctx context.Context) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	ids := []string{}
	for _, p := range a.Pipelines() {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)
	info := map[string]any{
		"role": "worker", "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"gomaxprocs": runtime.GOMAXPROCS(0), "goroutines": runtime.NumGoroutine(),
		"heapMB": mem.HeapAlloc >> 20, "pipelines": ids, "errors": a.BuildErrors(),
		"definitions": a.cfg.Definitions.Source, "maxConcurrentRuns": a.cfg.Engine.MaxConcurrentRuns,
	}
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := a.Store.Heartbeat(hctx, sqlstore.InstanceInfo{
		InstanceID: a.cfg.Engine.InstanceID, Version: a.version(), StartedAt: a.startedAt,
		ActiveRuns: a.Scheduler.ActiveRuns(), Revision: a.Revision(), Info: info,
	})
	if err != nil && ctx.Err() == nil {
		a.log.Warn("heartbeat failed", "err", err)
	}
}

// unregister removes this instance's heartbeat after a clean shutdown.
func (a *App) unregister() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Store.RemoveInstance(ctx, a.cfg.Engine.InstanceID); err != nil {
		a.log.Warn("could not remove instance heartbeat", "err", err)
	}
}

func (a *App) version() string {
	if a.opts.Version == "" {
		return "dev"
	}
	return a.opts.Version
}

// Close releases database pools.
func (a *App) Close() { a.conns.CloseAll() }

func joinErrors(m map[string]string) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	errs := make([]error, 0, len(keys))
	for _, k := range keys {
		errs = append(errs, errors.New(m[k]))
	}
	return errors.Join(errs...)
}
