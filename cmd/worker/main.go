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

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/logging"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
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
	paymentRepo := payments.NewRepository(database.RawPool())
	outboxWorker := outbox.NewWorker(outbox.NewPostgresStore(database.RawPool()), logger)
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
	outboxWorker.Register("payment_reminder.scheduled", func(ctx context.Context, ev outbox.Event) error {
		if err := paymentRepo.ProcessScheduledReminder(ctx, ev.BusinessID, ev.AggregateID); err != nil {
			return err
		}
		logger.Info("processed scheduled payment reminder", "reminderId", ev.AggregateID, "businessId", ev.BusinessID)
		return nil
	})
	outboxWorker.Register("payment_reminder.requested", func(_ context.Context, ev outbox.Event) error {
		logger.Info("queued payment reminder delivery", "reminderId", ev.AggregateID, "businessId", ev.BusinessID)
		return nil
	})
	outboxWorker.Register("payment.recorded", func(_ context.Context, ev outbox.Event) error {
		logger.Info("recorded payment outbox event", "paymentId", ev.AggregateID, "businessId", ev.BusinessID)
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
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			bootstrapLogger.Debug("worker shutdown complete")
			return nil
		case <-healthTicker.C:
			if err := database.Check(ctx); err != nil {
				logger.Warn("dependency health check failed", "dependency", "postgres")
			} else if count, syncErr := paymentRepo.SyncOverdueInvoices(ctx); syncErr != nil {
				logger.Warn("overdue invoice sync failed", "error", syncErr)
			} else if count > 0 {
				logger.Info("marked overdue invoices", "count", count)
			}
			if err := cache.Check(ctx); err != nil {
				logger.Warn("dependency health check failed", "dependency", "redis")
			}
		}
	}
}
