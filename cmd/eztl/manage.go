package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/service"
)

// openService connects to the state store named in the worker config and
// returns the definitions service. The config's own connections stay owned by
// the file (import skips them).
func openService(ctx context.Context, path string) (*service.Service, func(), error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, nil, err
	}
	dbCfg := *cfg
	dbCfg.Definitions.Source = config.DefinitionsDatabase
	dbCfg.Pipelines = nil
	log := newLogger(cfg.Engine.LogLevel)
	a, err := app.New(&dbCfg, app.DefaultRegistry(), log, app.Options{Version: version})
	if err != nil {
		return nil, nil, err
	}
	if err := a.WaitForStore(ctx); err != nil {
		a.Close()
		return nil, nil, err
	}
	return &service.Service{Repo: a.Repo, Registry: app.DefaultRegistry(), FileConns: cfg.Connections, Log: log}, a.Close, nil
}

func runImport(args []string) int {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	path := fs.String("config", defaultConfigPath(), "worker config (state store connection)")
	file := fs.String("f", "", "definitions YAML to import (a worker config or an export)")
	dryRun := fs.Bool("dry-run", false, "validate and report without writing")
	actor := fs.String("actor", "cli", "name recorded in the audit log")
	_ = fs.Parse(args)
	if *file == "" {
		fmt.Fprintln(os.Stderr, "import: -f is required")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	data, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defs, err := config.ParseDefinitions(data, os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	svc, closeFn, err := openService(ctx, *path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer closeFn()
	res, err := svc.Import(ctx, defs, *actor, *dryRun)
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runExport(args []string) int {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	path := fs.String("config", defaultConfigPath(), "worker config (state store connection)")
	_ = fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	svc, closeFn, err := openService(ctx, *path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer closeFn()
	b, err := svc.Export(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = os.Stdout.Write(b)
	return 0
}
