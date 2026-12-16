// Command eztl runs Easy ETL, a replica-safe ETL engine.
//
//	eztl -config config.yaml            # long-running scheduler (K8s Deployment / Docker)
//	eztl -config config.yaml -once      # run each pipeline's current slot once and exit
//	eztl -config config.yaml -validate  # validate config + adapter options and exit
//	eztl -healthcheck http://127.0.0.1:8080/healthz  # probe helper for images without curl
//
//	eztl admin -config admin.yaml                                    # management API (+ console backend)
//	eztl import -config worker.yaml -f definitions.yaml [-dry-run]  # load definitions into the database
//	eztl export -config worker.yaml > definitions.yaml               # dump database definitions (no secrets)
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // embedded tz database for cron timezones in distroless images

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run())
}

func defaultConfigPath() string {
	if p := os.Getenv("ETL_CONFIG"); p != "" {
		return p
	}
	return "/etc/eztl/config.yaml"
}

func run() int {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "import":
			return runImport(os.Args[2:])
		case "export":
			return runExport(os.Args[2:])
		case "admin":
			return runAdmin(os.Args[2:])
		}
	}
	path := flag.String("config", defaultConfigPath(), "path to config YAML (env ETL_CONFIG)")
	validate := flag.Bool("validate", false, "validate configuration and exit")
	once := flag.Bool("once", false, "run the current slot of every pipeline once and exit")
	health := flag.String("healthcheck", "", "GET this URL, exit 0 on 2xx (container healthcheck)")
	flag.Parse()

	if *health != "" {
		return healthcheck(*health)
	}

	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	log := newLogger(cfg.Engine.LogLevel).With("instance", cfg.Engine.InstanceID)
	log.Info("starting eztl", "version", version, "definitions", cfg.Definitions.Source)

	a, err := app.New(cfg, app.DefaultRegistry(), log, app.Options{Version: version})
	if err != nil {
		log.Error("invalid pipeline configuration", "err", err)
		return 2
	}
	defer a.Close()
	if *validate {
		if cfg.Definitions.Source == config.DefinitionsDatabase {
			fmt.Println("configuration OK (pipelines are loaded from the database at runtime)")
			return 0
		}
		fmt.Printf("configuration OK: %d enabled pipeline(s)\n", len(a.Pipelines()))
		return 0
	}

	// SIGTERM (K8s/Docker stop) starts a graceful drain; a second signal is
	// ignored by the context but the drain timeout still bounds shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := a.Run(ctx, *once); err != nil {
		log.Error("engine stopped with error", "err", err)
		return 1
	}
	log.Info("engine stopped")
	return 0
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func healthcheck(url string) int {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		fmt.Fprintln(os.Stderr, "unhealthy:", resp.Status)
		return 1
	}
	return 0
}
