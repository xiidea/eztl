// Package app is the composition root: it turns configuration into wired
// adapters, the state store, the scheduler and the probe server.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/xiidea/eztl/internal/adapters/destination/rdbmsdest"
	"github.com/xiidea/eztl/internal/adapters/source/rdbmssource"
	"github.com/xiidea/eztl/internal/adapters/source/restsource"
	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/adapters/transform"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/engine"
	"github.com/xiidea/eztl/internal/platform/httpserver"
	"github.com/xiidea/eztl/internal/platform/metrics"
	"github.com/xiidea/eztl/internal/platform/retry"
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

// connections implements ports.ConnectionProvider.
type connections map[string]ports.SQLConn

func (c connections) SQL(name string) (ports.SQLConn, error) {
	conn, ok := c[name]
	if !ok {
		names := make([]string, 0, len(c))
		for n := range c {
			names = append(names, n)
		}
		sort.Strings(names)
		return ports.SQLConn{}, fmt.Errorf("unknown connection %q (defined: %v)", name, names)
	}
	return conn, nil
}

// App is a runnable engine instance.
type App struct {
	cfg       *config.Config
	log       *slog.Logger
	conns     connections
	Store     *sqlstore.Store
	Scheduler *engine.Scheduler
	Metrics   *metrics.Metrics
	Pipelines []*engine.Pipeline
}

// New wires everything. Connections open lazily; nothing touches the network
// until Start (or Migrate) is called, so New doubles as deep config validation.
func New(cfg *config.Config, reg *registry.Set, log *slog.Logger) (*App, error) {
	a := &App{cfg: cfg, log: log, conns: connections{}, Metrics: metrics.New()}
	for name, cc := range cfg.Connections {
		db, d, err := sqldb.Open(cc.Driver, cc.DSN, sqldb.PoolConfig{
			MaxOpenConns: cc.MaxOpenConns, MaxIdleConns: cc.MaxIdleConns,
			ConnMaxLifetime: cc.ConnMaxLifetime, ConnMaxIdleTime: cc.ConnMaxIdleTime,
		})
		if err != nil {
			a.Close()
			return nil, fmt.Errorf("connection %s: %w", name, err)
		}
		a.conns[name] = ports.SQLConn{Name: name, Dialect: d.Name(), DB: db}
	}
	sc := a.conns[cfg.Store.Connection]
	d, _ := sqldb.DialectFor(sc.Dialect)
	st, err := sqlstore.New(sc.DB, d, cfg.Store.TablePrefix)
	if err != nil {
		a.Close()
		return nil, err
	}
	a.Store = st

	httpClient := &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConnsPerHost: 8,
		MaxConnsPerHost:     16, // hard cap on concurrent sockets per API host
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}}
	var errs []error
	for _, pc := range cfg.Pipelines {
		if !pc.IsEnabled() {
			continue
		}
		p, err := buildPipeline(pc, reg, a.conns, httpClient, log)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		a.Pipelines = append(a.Pipelines, p)
	}
	if err := errors.Join(errs...); err != nil {
		a.Close()
		return nil, err
	}
	a.Scheduler, err = engine.NewScheduler(engine.SchedulerConfig{
		InstanceID:        cfg.Engine.InstanceID,
		TickInterval:      cfg.Engine.TickInterval,
		TickJitter:        cfg.Engine.TickJitter,
		MaxConcurrentRuns: cfg.Engine.MaxConcurrentRuns,
		LeaseTTL:          cfg.Store.LeaseTTL,
		DrainTimeout:      cfg.Engine.ShutdownTimeout,
	}, st, a.Pipelines, log, a.Metrics)
	if err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func buildPipeline(pc config.PipelineConfig, reg *registry.Set, conns connections, hc *http.Client, log *slog.Logger) (*engine.Pipeline, error) {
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
		Retry:         retry.Policy(pc.Retry),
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

	schedErr := a.Scheduler.Run(ctx) // returns after drain
	stopSrv()
	return errors.Join(schedErr, <-srvErr)
}

// Close releases database pools.
func (a *App) Close() {
	for _, c := range a.conns {
		_ = c.DB.Close()
	}
}
