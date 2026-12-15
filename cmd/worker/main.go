package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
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
	notifService := notifications.NewService(notifRepo, notifProviders)
	subRepo := subscriptions.NewRepository(database.RawPool())
	subService := subscriptions.NewService(subRepo, cfg.Razorpay, cfg.AI, isLocalOrTest, subscriptions.ServiceOptions{
		Logger: logger,
	})

	outboxWorker := outbox.NewWorker(outbox.NewPostgresStore(database.RawPool()), logger)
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

	healthTicker := time.NewTicker(cfg.Worker.HealthInterval)
	defer healthTicker.Stop()
	reconcileInterval := cfg.Razorpay.ReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = 5 * time.Minute
	}
	reconcileTicker := time.NewTicker(reconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			bootstrapLogger.Debug("worker shutdown complete")
			return nil
		case <-reconcileTicker.C:
			if updated, recErr := subService.ReconcileSubscriptions(ctx, 25); recErr != nil {
				logger.Warn("subscription reconciliation failed", "error", recErr)
			} else if updated > 0 {
				logger.Info("reconciled subscriptions", "updated", updated)
			}
		case <-healthTicker.C:
			if err := database.Check(ctx); err != nil {
				logger.Warn("dependency health check failed", "dependency", "postgres")
			} else if count, bizIDs, syncErr := paymentRepo.SyncOverdueInvoicesWithBusinesses(ctx); syncErr != nil {
				logger.Warn("overdue invoice sync failed", "error", syncErr)
			} else if count > 0 {
				logger.Info("marked overdue invoices", "count", count)
				if analyticsCache != nil {
					for _, bid := range bizIDs {
						analyticsCache.InvalidateBusiness(ctx, bid)
					}
				}
			}
			if err := cache.Check(ctx); err != nil {
				logger.Warn("dependency health check failed", "dependency", "redis")
			}
		}
	}
}
