package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/xiidea/eztl/internal/admin"
	"github.com/xiidea/eztl/internal/admin/auth"
	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/service"
)

// runAdmin serves the management API. It shares only the state database with
// workers and never runs pipelines itself.
func runAdmin(args []string) int {
	fs := flag.NewFlagSet("admin", flag.ExitOnError)
	path := fs.String("config", defaultConfigPath(), "config YAML (state store, admin and auth sections)")
	_ = fs.Parse(args)

	cfg, err := config.Load(*path)
	if err == nil {
		err = cfg.ValidateAdmin()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	log := newLogger(cfg.Engine.LogLevel).With("instance", cfg.Engine.InstanceID, "role", "admin")
	keys, err := secrets.FromEnv(os.LookupEnv)
	if err != nil {
		log.Error("invalid encryption key", "err", err)
		return 2
	}
	if keys == nil {
		log.Warn("no encryption key configured (ETL_CRYPTO_KEY): connections with secrets cannot be created or read")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	dbCfg := *cfg
	dbCfg.Definitions.Source = config.DefinitionsDatabase
	dbCfg.Pipelines = nil
	a, err := app.New(&dbCfg, app.DefaultRegistry(), log, app.Options{Version: version, Keys: keys})
	if err != nil {
		log.Error("startup failed", "err", err)
		return 2
	}
	defer a.Close()
	if err := a.WaitForStore(ctx); err != nil {
		log.Error("state store unavailable", "err", err)
		return 1
	}

	users := auth.NewUsers(a.Store)
	if cfg.Auth.LocalEnabled {
		created, err := users.Bootstrap(ctx, cfg.Auth.BootstrapUsername, cfg.Auth.BootstrapPassword)
		if err != nil {
			log.Error("bootstrap administrator failed", "err", err)
			return 1
		}
		if created {
			log.Warn("created bootstrap administrator; it must change its password at first sign-in, and the configured password should then be removed",
				"username", cfg.Auth.BootstrapUsername)
		} else if n, _ := users.Count(ctx); n == 0 {
			log.Warn("local auth is enabled but no local account exists; set ETL_AUTH_BOOTSTRAP_USERNAME/PASSWORD")
		}
	}
	startCtx, cancel := context.WithTimeout(ctx, cfg.Engine.StartupTimeout)
	authn, err := auth.New(startCtx, cfg.Auth, users, log)
	cancel()
	if err != nil {
		log.Error("authentication setup failed", "err", err)
		return 1
	}

	srv := admin.New(admin.Deps{
		Config: cfg, Store: a.Store, Repo: a.Repo, Users: users, Auth: authn, Keys: keys, Log: log, Version: version,
		Service: &service.Service{Repo: a.Repo, Registry: app.DefaultRegistry(), FileConns: cfg.Connections, Log: log},
	})
	if err := srv.Run(ctx); err != nil {
		log.Error("admin API stopped with error", "err", err)
		return 1
	}
	log.Info("admin API stopped")
	return 0
}
