package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/internal/security"
	"github.com/studio-hub/studio-hub/internal/storage"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load config failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	gdb, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("connect database failed", "err", err)
		os.Exit(1)
	}
	defer func() { _ = db.Close(gdb) }()

	if _, err := db.Migrate(ctx, gdb); err != nil {
		logger.Error("run migrations failed", "err", err)
		os.Exit(1)
	}

	var rdb *redis.Client
	if cfg.RedisAddr != "" {
		rdb = redis.NewClient(&redis.Options{
			Addr:     cfg.RedisAddr,
			Password: cfg.RedisPass,
		})
		defer func() { _ = rdb.Close() }()
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := rdb.Ping(pingCtx).Err(); err != nil {
			cancel()
			logger.Error("connect redis failed", "addr", cfg.RedisAddr, "err", err)
			os.Exit(1)
		}
		cancel()
	}

	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:       cfg.S3Endpoint,
		PublicEndpoint: cfg.S3PublicEndpoint,
		Region:         cfg.S3Region,
		AccessKey:      cfg.S3AccessKey,
		SecretKey:      cfg.S3SecretKey,
		Bucket:         cfg.S3Bucket,
		UseSSL:         cfg.S3UseSSL,
	})
	if err != nil {
		logger.Error("init s3 store failed", "err", err)
		os.Exit(1)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		logger.Error("ensure s3 bucket failed", "err", err)
		os.Exit(1)
	}

	metricsReg := metrics.NewRegistry(gdb)
	authSvc := auth.NewService(gdb).WithRedis(rdb)
	billingSvc := billing.NewService(gdb).WithMetrics(metricsReg)
	catalogSvc := catalog.NewService(gdb)
	if err := catalogSvc.SeedDefaults(ctx); err != nil {
		logger.Error("seed default catalog failed", "err", err)
		os.Exit(1)
	}
	packReg, err := pack.Load(cfg.PacksDir)
	if err != nil {
		logger.Error("load workflow packs failed", "dir", cfg.PacksDir, "err", err)
		os.Exit(1)
	}
	assetSvc := asset.NewService(gdb, store)
	broker := realtime.NewBroker(rdb)
	engineSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catalogSvc,
		Billing: billingSvc,
		Assets:  assetSvc,
		Store:   store,
		Broker:  broker,
		NoSpend: cfg.NoSpend,
	})
	projectSvc := project.NewService(project.Deps{
		DB:      gdb,
		Packs:   packReg,
		Assets:  assetSvc,
		Store:   store,
		Broker:  broker,
		NoSpend: cfg.NoSpend,
	})

	providers := []router.VideoProvider{
		mock.New(mock.Options{
			Name:          "mock-primary",
			IsPaid:        false,
			PollSteps:     2,
			StepDelay:     100 * time.Millisecond,
			CostUSDMicros: 150_000,
		}),
		mock.New(mock.Options{
			Name:          "mock-fallback",
			IsPaid:        false,
			PollSteps:     1,
			StepDelay:     50 * time.Millisecond,
			CostUSDMicros: 200_000,
		}),
	}
	orch := router.NewOrchestrator(gdb, providers, router.CircuitConfig{
		FailureThreshold: 3,
		Cooldown:         30 * time.Second,
		PollInterval:     100 * time.Millisecond,
		MaxPollRounds:    30,
	}).WithMetrics(metricsReg)

	httpRouter := httpapi.NewRouter(httpapi.Dependencies{
		Config:       cfg,
		DB:           gdb,
		Redis:        rdb,
		Auth:         authSvc,
		Billing:      billingSvc,
		Catalog:      catalogSvc,
		Assets:       assetSvc,
		Engine:       engineSvc,
		Orchestrator: orch,
		Packs:        packReg,
		Projects:     projectSvc,
		Broker:       broker,
		RateLimiter:  security.NewRateLimiter(rdb, "studio:rl:v1"),
		Metrics:      metricsReg,
		Logger:       logger,
	})

	// Optional localhost-only pprof profiler (strictly refuses non-loopback bindings).
	var pprofSrv *http.Server
	if cfg.PprofAddr != "" {
		if !strings.HasPrefix(cfg.PprofAddr, "127.0.0.1:") && !strings.HasPrefix(cfg.PprofAddr, "localhost:") {
			logger.Error("STUDIO_PPROF_ADDR must bind loopback only (127.0.0.1:PORT)", "addr", cfg.PprofAddr)
			os.Exit(1)
		}
		pprofSrv = &http.Server{
			Addr:              cfg.PprofAddr,
			Handler:           http.DefaultServeMux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			logger.Info("pprof debug server listening", "addr", cfg.PprofAddr)
			if err := pprofSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Warn("pprof server stopped", "err", err)
			}
		}()
	}

	// Global WriteTimeout stays 60s for slowloris defense; SSE disables it per-request via ResponseController.
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpRouter,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("studio-hub api listening",
			"addr", cfg.HTTPAddr,
			"env", cfg.Env,
			"no_spend", cfg.NoSpend,
			"trusted_proxies", cfg.TrustedProxies,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining HTTP requests...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if pprofSrv != nil {
			_ = pprofSrv.Shutdown(shutdownCtx)
		}
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "err", err)
			os.Exit(1)
		}
		logger.Info("studio-hub api stopped cleanly")
	}
}
