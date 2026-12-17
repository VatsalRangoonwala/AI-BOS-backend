package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/logging"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/storage"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
)

func main() {
	logger := logging.New(os.Stdout, "info")
	if err := run(logger); err != nil {
		logger.Error("worker stopped", "error", err)
		os.Exit(1)
	}
}

func run(bootstrapLogger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(os.Stdout, cfg.App.LogLevel).With("service", "worker", "environment", cfg.App.Environment)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	database, err := postgres.Open(ctx, postgres.Config{
		URL:             cfg.Postgres.URL,
		PoolMax:         cfg.Postgres.PoolMax,
		PoolMin:         cfg.Postgres.PoolMin,
		ConnectTimeout:  cfg.Postgres.ConnectTimeout,
		HealthTimeout:   cfg.Postgres.HealthTimeout,
		MaxConnLifetime: cfg.Postgres.MaxConnLifetime,
		MaxConnIdleTime: cfg.Postgres.MaxConnIdleTime,
	})
	if err != nil {
		return err
	}
	defer database.Close()

	cache, err := redisstore.Open(redisstore.Config{
		URL:           cfg.Redis.URL,
		DialTimeout:   cfg.Redis.DialTimeout,
		ReadTimeout:   cfg.Redis.ReadTimeout,
		WriteTimeout:  cfg.Redis.WriteTimeout,
		HealthTimeout: cfg.Redis.HealthTimeout,
	})
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := cache.Close(); closeErr != nil {
			logger.Error("close Redis client", "error", closeErr)
		}
	}()

	if err := database.Check(ctx); err != nil {
		return errors.New("postgres startup health check failed")
	}
	if err := cache.Check(ctx); err != nil {
		return errors.New("redis startup health check failed")
	}

	invoiceRepo := invoices.NewRepository(database.RawPool())
	objectStore, err := storage.New(cfg.Storage)
	if err != nil {
		return err
	}
	invoiceRepo.SetObjectStore(objectStore)
	paymentRepo := payments.NewRepository(database.RawPool())
	analyticsCache := analytics.NewRedisCache(cache.RawClient(), cfg.Analytics.CacheTTL)
	isLocalOrTest := cfg.App.Environment == config.EnvironmentLocal || cfg.App.Environment == config.EnvironmentTest
	notifRepo := notifications.NewRepository(database.RawPool())
	notifProviders := notifications.NewProviderBundle(cfg.Notification, isLocalOrTest)
	notifications.LogEmailProviderStatus(logger, cfg.Notification, isLocalOrTest)
	notifService := notifications.NewService(notifRepo, notifProviders)
	subRepo := subscriptions.NewRepository(database.RawPool())
	subService := subscriptions.NewService(subRepo, cfg.Razorpay, cfg.AI, isLocalOrTest, subscriptions.ServiceOptions{
		Logger: logger,
	})

	metricsRegistry := observability.NewRegistry()
	metricsRegistry.RegisterPoolStats(func() observability.PoolStats {
		st := database.RawPool().Stat()
		return observability.PoolStats{
			TotalConns:    st.TotalConns(),
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			MaxConns:      st.MaxConns(),
		}
	})
	tracer := observability.NewW3CTracer()

	outboxStore := outbox.NewPostgresStore(database.RawPool())
	outboxWorker := outbox.NewWorker(
		outboxStore,
		logger,
		outbox.WithMetrics(metricsRegistry),
		outbox.WithTracer(tracer),
	)
	cleanupRunner := outbox.NewCleanupRunner(
		outbox.NewPostgresCleanupStore(database.RawPool()),
		logger,
		metricsRegistry,
		cfg.Worker.CleanupBatchSize,
	)
	notifService.RegisterOutboxHandlers(outboxWorker)
	outboxWorker.Register("invoice.issued", func(ctx context.Context, ev outbox.Event) error {
		fileID, err := invoiceRepo.EnsureInvoicePDFFile(ctx, ev.BusinessID, ev.AggregateID)
		if err != nil {
			if errors.Is(err, invoices.ErrInvoiceNotFound) {
				logger.Warn("invoice missing for issued outbox event", "invoiceId", ev.AggregateID, "businessId", ev.BusinessID)
				return nil
			}
			return err
		}
		logger.Info("recorded invoice pdf metadata", "invoiceId", ev.AggregateID, "businessId", ev.BusinessID, "fileId", fileID)
		return nil
	})
	outboxWorker.Register("payment.allocated", func(_ context.Context, ev outbox.Event) error {
		logger.Info("allocated payment outbox event", "paymentId", ev.AggregateID, "businessId", ev.BusinessID)
		return nil
	})

	logger.Info("worker started")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		outboxWorker.Run(ctx, 2*time.Second)
	}()

	if cfg.Observability.MetricsEnabled && cfg.Observability.WorkerMetricsAddr != "" {
		metricsServer := buildWorkerMetricsServer(cfg.Observability.WorkerMetricsAddr, cfg.Observability.MetricsToken, metricsRegistry)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Warn("worker metrics server stopped", "error", err)
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = metricsServer.Shutdown(shutdownCtx)
		}()
	}

	healthTicker := time.NewTicker(cfg.Worker.HealthInterval)
	defer healthTicker.Stop()
	reconcileInterval := cfg.Razorpay.ReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = 5 * time.Minute
	}
	reconcileTicker := time.NewTicker(reconcileInterval)
	defer reconcileTicker.Stop()
	cleanupInterval := cfg.Worker.CleanupInterval
	if cleanupInterval <= 0 {
		cleanupInterval = 15 * time.Minute
	}
	cleanupTicker := time.NewTicker(cleanupInterval)
	defer cleanupTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			bootstrapLogger.Debug("worker shutdown complete")
			return nil
		case <-reconcileTicker.C:
			started := time.Now()
			if updated, recErr := subService.ReconcileSubscriptions(ctx, 25); recErr != nil {
				metricsRegistry.ObserveMaintenanceJob("subscription_reconcile", "error", time.Since(started))
				logger.Warn("subscription reconciliation failed", "error", recErr)
			} else {
				metricsRegistry.ObserveMaintenanceJob("subscription_reconcile", "ok", time.Since(started))
				if updated > 0 {
					logger.Info("reconciled subscriptions", "updated", updated)
				}
			}
		case <-cleanupTicker.C:
			if _, cleanErr := cleanupRunner.RunOnce(ctx); cleanErr != nil {
				logger.Warn("worker cleanup failed", "error", cleanErr)
			}
		case <-healthTicker.C:
			pgStarted := time.Now()
			pgErr := database.Check(ctx)
			metricsRegistry.ObserveDependencyCheck(ctx, "postgres", pgErr == nil, time.Since(pgStarted))
			if pgErr != nil {
				logger.Warn("dependency health check failed", "dependency", "postgres")
			} else {
				if qStats, statErr := outboxStore.GetQueueStats(ctx); statErr == nil {
					metricsRegistry.SetOutboxQueueStats(qStats.Pending, qStats.Processing, qStats.DeadLetter, qStats.OldestPendingAgeSec)
				}
				syncStarted := time.Now()
				if count, bizIDs, syncErr := paymentRepo.SyncOverdueInvoicesWithBusinesses(ctx); syncErr != nil {
					metricsRegistry.ObserveMaintenanceJob("overdue_sync", "error", time.Since(syncStarted))
					logger.Warn("overdue invoice sync failed", "error", syncErr)
				} else {
					metricsRegistry.ObserveMaintenanceJob("overdue_sync", "ok", time.Since(syncStarted))
					if count > 0 {
						logger.Info("marked overdue invoices", "count", count)
						if analyticsCache != nil {
							for _, bid := range bizIDs {
								analyticsCache.InvalidateBusiness(ctx, bid)
							}
						}
					}
				}
			}
			redisStarted := time.Now()
			redisErr := cache.Check(ctx)
			metricsRegistry.ObserveDependencyCheck(ctx, "redis", redisErr == nil, time.Since(redisStarted))
			if redisErr != nil {
				logger.Warn("dependency health check failed", "dependency", "redis")
			}
		}
	}
}

func buildWorkerMetricsServer(addr, token string, reg *observability.Registry) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"status":"ok"}}`))
	})
	metricsHandler := reg.HTTPHandler("worker")
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if token != "" {
			authHeader := r.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			supplied := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			if len(supplied) != len(token) || subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		metricsHandler.ServeHTTP(w, r)
	})
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
}
