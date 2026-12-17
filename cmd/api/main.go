package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/assistant"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/identity"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/logging"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/ratelimit"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/storage"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/support"
)

type assistantQuotaAdapter struct {
	sub *subscriptions.Service
}

func (a assistantQuotaAdapter) ResolveQuota(ctx context.Context, businessID string) assistant.PlanQuota {
	planKey, limit, capMicros := a.sub.ResolveAIQuota(ctx, businessID)
	return assistant.PlanQuota{
		PlanKey:       planKey,
		ActionLimit:   limit,
		CostCapMicros: capMicros,
	}
}

func main() {
	logger := logging.New(os.Stdout, "info")
	if err := run(logger); err != nil {
		logger.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run(bootstrapLogger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(os.Stdout, cfg.App.LogLevel).With("service", "api", "environment", cfg.App.Environment)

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

	auditRepo := audit.NewRepository(database.RawPool())
	rateLimiter := ratelimit.New(cache.RawClient())
	isLocalOrTest := cfg.App.Environment == config.EnvironmentLocal || cfg.App.Environment == config.EnvironmentTest

	subRepo := subscriptions.NewRepository(database.RawPool())
	subService := subscriptions.NewService(subRepo, cfg.Razorpay, cfg.AI, isLocalOrTest, subscriptions.ServiceOptions{
		Logger: logger,
	})
	subHandler := subscriptions.NewHandler(subService)

	customerRepo := customers.NewRepository(database.RawPool())
	customerService := customers.NewService(customerRepo, auditRepo)
	customerHandler := customers.NewHandler(customerService)

	catalogRepo := catalog.NewRepository(database.RawPool())
	catalogService := catalog.NewService(catalogRepo, auditRepo)
	catalogHandler := catalog.NewHandler(catalogService)

	orderRepo := orders.NewRepository(database.RawPool())
	orderService := orders.NewService(orderRepo)
	orderHandler := orders.NewHandler(orderService)

	invoiceRepo := invoices.NewRepository(database.RawPool(), subService)
	objectStore, err := storage.New(cfg.Storage)
	if err != nil {
		return err
	}
	invoiceRepo.SetObjectStore(objectStore)
	invoiceService := invoices.NewService(invoiceRepo)
	invoiceService.SetObjectStore(objectStore, cfg.Storage.PresignTTL)
	invoiceHandler := invoices.NewHandler(invoiceService)

	paymentRepo := payments.NewRepository(database.RawPool(), subService)
	paymentService := payments.NewService(paymentRepo)
	paymentHandler := payments.NewHandler(paymentService)

	analyticsCache := analytics.NewRedisCache(cache.RawClient(), cfg.Analytics.CacheTTL)
	analyticsRepo := analytics.NewRepository(database.RawPool())
	analyticsService := analytics.NewService(analyticsRepo, analyticsCache)
	analyticsHandler := analytics.NewHandler(analyticsService)

	notifRepo := notifications.NewRepository(database.RawPool())
	notifProviders := notifications.NewProviderBundle(cfg.Notification, isLocalOrTest)
	notifications.LogEmailProviderStatus(logger, cfg.Notification, isLocalOrTest)
	notifService := notifications.NewService(notifRepo, notifProviders, subService)
	notifHandler := notifications.NewHandler(notifService)

	bizRepo := businesses.NewRepository(database.RawPool())
	bizService := businesses.NewService(bizRepo, auditRepo, subService)

	assistantRepo := assistant.NewRepository(database.RawPool())
	assistantService := assistant.NewService(assistantRepo, assistant.DomainDependencies{
		Businesses:    bizService,
		Customers:     customerService,
		Catalog:       catalogService,
		Orders:        orderService,
		Invoices:      invoiceService,
		Payments:      paymentService,
		Analytics:     analyticsService,
		Notifications: notifService,
	}, cfg.AI, isLocalOrTest, cache.RawClient(), assistant.ServiceOptions{
		QuotaResolver:        assistantQuotaAdapter{sub: subService},
		RateLimiter:          rateLimiter,
		AnalyticsInvalidator: analyticsCache,
		Logger:               logger,
	})
	assistantHandler := assistant.NewHandler(assistantService)

	supportRepo := support.NewRepository(database.RawPool())
	supportService := support.NewService(supportRepo)
	supportHandler := support.NewHandler(supportService, rateLimiter)

	bizHandler := businesses.NewHandler(bizService, businesses.SubRouters{
		Customers:               customerHandler.Routes(),
		Products:                catalogHandler.ProductRoutes(),
		Inventory:               catalogHandler.InventoryRoutes(),
		Orders:                  orderHandler.Routes(),
		Invoices:                invoiceHandler.Routes(),
		Payments:                paymentHandler.Routes(),
		PaymentReminders:        paymentHandler.ReminderRoutes(),
		Dashboard:               analyticsHandler.Routes(),
		Notifications:           notifHandler.NotificationRoutes(),
		NotificationPreferences: notifHandler.PreferenceRoutes(),
		NotificationDeliveries:  notifHandler.DeliveryRoutes(),
		OutboxEvents:            notifHandler.OutboxRoutes(),
		Conversations:           assistantHandler.ConversationRoutes(),
		Assistant:               assistantHandler.AssistantRoutes(),
		Subscription:            subHandler.TenantRoutes(),
		SupportTickets:          supportHandler.TicketRoutes(),
		AnalyticsInvalidator:    analyticsCache,
	})

	authMailer := identity.NewAsyncAuthMailer(notifProviders.Email, logger, 0)
	authMailer.Start(ctx)
	defer authMailer.Close()

	frontendURL := ""
	if len(cfg.HTTP.FrontendOrigins) > 0 {
		frontendURL = cfg.HTTP.FrontendOrigins[0]
	}

	userRepo := identity.NewRepository(database.RawPool())
	identityService := identity.NewService(
		userRepo,
		bizRepo,
		auditRepo,
		cfg.Auth.JWTSecret,
		cfg.Auth.AccessTokenTTL,
		cfg.Auth.RefreshTokenTTL,
		identity.ServiceOptions{
			EmailSender: authMailer,
			FrontendURL: frontendURL,
			Logger:      logger,
		},
	)
	identityHandler := identity.NewHandler(
		identityService,
		bizService,
		rateLimiter,
		cfg.App.Environment == config.EnvironmentProduction,
	)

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
	var metricsHandler http.Handler
	if cfg.Observability.MetricsEnabled {
		metricsHandler = metricsRegistry.HTTPHandler("api")
	}

	server := httpserver.New(httpserver.Config{
		Addr:              cfg.HTTP.Addr,
		FrontendOrigins:   cfg.HTTP.FrontendOrigins,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		RequestTimeout:    cfg.HTTP.RequestTimeout,
		StreamTimeout:     cfg.AI.StreamTimeout,
		ShutdownTimeout:   cfg.HTTP.ShutdownTimeout,
		MaxBodyBytes:      cfg.HTTP.MaxBodyBytes,
		Production:        cfg.App.Environment == config.EnvironmentProduction,
		JWTSecret:         cfg.Auth.JWTSecret,
	}, logger, httpserver.Dependencies{
		Postgres:     database,
		Redis:        cache,
		Metrics:      metricsHandler,
		MetricsToken: cfg.Observability.MetricsToken,
		Identity:     identityHandler.Routes(cfg.Auth.JWTSecret),
		Businesses:   bizHandler.Routes(cfg.Auth.JWTSecret),
		Plans:        subHandler.PublicPlanRoutes(),
		Webhooks:     subHandler.WebhookRoutes(),
		Contact:      supportHandler.ContactRoutes(),
		Me:           http.HandlerFunc(identityHandler.GetMe),
		MeRouter:     identityHandler.MeRoutes(),
	}, observability.Hooks{
		Metrics: metricsRegistry,
		Tracer:  tracer,
	})

	logger.Info("api starting", "addr", cfg.HTTP.Addr)
	if err := server.Run(ctx); err != nil {
		return err
	}
	bootstrapLogger.Debug("api shutdown complete")
	return nil
}
