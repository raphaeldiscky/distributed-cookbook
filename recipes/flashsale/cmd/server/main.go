// Command flashsale-server runs the flashsale recipe's HTTP server.
//
// Usage:
//
//	RECIPE_FLASHSALE_ADAPTER=pg_cond go run ./recipes/flashsale/cmd/server
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/raphaeldiscky/distributed-cookbook/pkg/closer"
	"github.com/raphaeldiscky/distributed-cookbook/pkg/httpserver"
	"github.com/raphaeldiscky/distributed-cookbook/pkg/logger"
	"github.com/raphaeldiscky/distributed-cookbook/pkg/pgconn"
	"github.com/raphaeldiscky/distributed-cookbook/pkg/redisconn"
	"github.com/raphaeldiscky/distributed-cookbook/pkg/telemetry"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/config"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/handler"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/metrics"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/middleware"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/repository"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/routes"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/service"
)

const serviceName = "flashsale"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config.Load()
	log := logger.New(cfg.Shared.LogLevel)
	// The envelope goes in the startup line on purpose: a strategy comparison is
	// only a comparison if every run had the same external constraints, and the
	// cheapest way to prove that after the fact is to have each server say what
	// its constraints were.
	log.Info("starting flashsale",
		slog.String("default_kind", string(cfg.DefaultKind)),
		slog.Int("port", cfg.Port),
		slog.Int("max_inflight", cfg.MaxInFlight),
		slog.Int("postgres_max_conns", int(cfg.Shared.PostgresMaxConns)),
		slog.Bool("tracing_enabled", cfg.Shared.TracingEnabled),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	telCfg := telemetry.DefaultConfig(serviceName, cfg.Shared.OTLPEndpoint)
	telCfg.TracingEnabled = cfg.Shared.TracingEnabled

	tel, err := telemetry.New(ctx, telCfg)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}

	defer func() {
		if err := tel.Shutdown(context.Background()); err != nil {
			log.Error("telemetry shutdown", slog.String("err", err.Error()))
		}
	}()

	pool, err := pgconn.New(ctx, cfg.Shared.PostgresDSN, cfg.Shared.PostgresMaxConns)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()

	rdb, err := redisconn.New(ctx, cfg.Shared.RedisAddr)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}

	defer closer.LogOnError(rdb, log, "redis")

	// Build every Inventory implementation up front. The server holds all of
	// them and routes per-request via POST /checkout/:adapter, so one process
	// serves every adapter and a load test can switch between them without a
	// restart. cfg.DefaultKind is the fallback when the client omits the
	// :adapter path segment.
	//
	// ctx is the server's lifetime context, which KindGoChan's owner goroutine
	// runs on until shutdown cancels it.
	inventories := make(map[repository.Kind]repository.Inventory, len(repository.AllKinds))

	deps := repository.Deps{
		Pool:    pool,
		Redis:   rdb,
		Brokers: cfg.Shared.KafkaBrokers,
		Log:     log,
	}

	for _, kind := range repository.AllKinds {
		inv, err := repository.New(ctx, kind, deps)
		if err != nil {
			return fmt.Errorf("inventory %q: %w", kind, err)
		}

		inventories[kind] = inv
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m := metrics.New(reg)

	// Pre-touch every (kind, outcome) label combination so the series
	// exist at value 0 from the moment Prometheus scrapes, before any
	// traffic. Dashboard panels render all three kinds from second one.
	for kind := range inventories {
		k := string(kind)
		m.OversellTotal.WithLabelValues(k)
		m.CheckoutLatency.WithLabelValues(k)

		for _, outcome := range metrics.AllOutcomes {
			m.CheckoutAttempts.WithLabelValues(k, string(outcome))
		}
	}

	svc := service.NewCheckout(inventories, cfg.DefaultKind, m, tel.Tracer(), log)
	checkoutHandler := handler.NewCheckout(svc, log)

	e := httpserver.New(serviceName, reg, log)
	routes.Register(
		e,
		checkoutHandler,
		middleware.InFlight(cfg.MaxInFlight, m, string(cfg.DefaultKind)),
	)

	return httpserver.Run(ctx, e, fmt.Sprintf(":%d", cfg.Port), log)
}
