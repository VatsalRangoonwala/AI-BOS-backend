package httpserver

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

type Config struct {
	Addr              string
	FrontendOrigins   []string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	RequestTimeout    time.Duration
	StreamTimeout     time.Duration
	ShutdownTimeout   time.Duration
	MaxBodyBytes      int64
	Production        bool
	JWTSecret         []byte
}

type Server struct {
	httpServer      *http.Server
	shutdownTimeout time.Duration
}

func New(cfg Config, logger *slog.Logger, dependencies Dependencies, hooks observability.Hooks) *Server {
	noopHooks := observability.NoopHooks()
	if hooks.Metrics == nil {
		hooks.Metrics = noopHooks.Metrics
	}
	if hooks.Tracer == nil {
		hooks.Tracer = noopHooks.Tracer
	}

	router := chi.NewRouter()
	router.Use(requestIDMiddleware)
	router.Use(securityHeadersMiddleware(cfg.Production))
	router.Use(cors.Handler(cors.Options{
		AllowedOrigins:   cfg.FrontendOrigins,
		AllowedMethods:   []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "Idempotency-Key", "If-Match", "X-Business-ID", CSRFHeaderName, requestIDHeader, "traceparent"},
		ExposedHeaders:   []string{requestIDHeader, CSRFHeaderName, "traceparent"},
		AllowCredentials: true,
		MaxAge:           300,
	}))
	router.Use(bodyLimitMiddleware(cfg.MaxBodyBytes))
	router.Use(tracingMiddleware(hooks.Tracer))
	router.Use(accessLogMiddleware(logger, hooks.Metrics))
	router.Use(recoveryMiddleware(logger))
	router.Use(routeTimeoutMiddleware(cfg.RequestTimeout, cfg.StreamTimeout))

	router.Get("/healthz", healthHandler)
	router.Get("/readyz", readinessHandler(dependencies, hooks.Metrics, logger))
	if dependencies.Metrics != nil {
		router.Get("/metrics", metricsHandler(dependencies.Metrics, dependencies.MetricsToken))
	}

	if dependencies.Identity != nil || dependencies.Businesses != nil || dependencies.Plans != nil || dependencies.Webhooks != nil || dependencies.Contact != nil || dependencies.Me != nil || dependencies.MeRouter != nil {
		router.Route("/api/v1", func(api chi.Router) {
			if dependencies.Identity != nil {
				api.Mount("/auth", dependencies.Identity)
			}
			if dependencies.Businesses != nil {
				api.Mount("/businesses", dependencies.Businesses)
			}
			if dependencies.Plans != nil {
				api.Mount("/plans", dependencies.Plans)
			}
			if dependencies.Webhooks != nil {
				api.Mount("/webhooks", dependencies.Webhooks)
			}
			if dependencies.Contact != nil {
				api.Mount("/contact", dependencies.Contact)
			}
			if dependencies.MeRouter != nil {
				api.Group(func(meRouter chi.Router) {
					meRouter.Use(Authenticate(cfg.JWTSecret))
					meRouter.Use(RequireAuth)
					meRouter.Use(RequireCSRFForCookies)
					meRouter.Mount("/me", dependencies.MeRouter)
				})
			} else if dependencies.Me != nil {
				api.Group(func(meRouter chi.Router) {
					meRouter.Use(Authenticate(cfg.JWTSecret))
					meRouter.Use(RequireAuth)
					meRouter.Use(RequireCSRFForCookies)
					meRouter.Get("/me", dependencies.Me)
				})
			}
		})
	}
	router.NotFound(func(response http.ResponseWriter, request *http.Request) {
		writeError(response, request, http.StatusNotFound, "not_found", "The requested resource was not found", nil)
	})
	router.MethodNotAllowed(func(response http.ResponseWriter, request *http.Request) {
		writeError(response, request, http.StatusMethodNotAllowed, "method_not_allowed", "The request method is not allowed", nil)
	})

	return &Server{
		httpServer: &http.Server{
			Addr:              cfg.Addr,
			Handler:           router,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout,
			ReadTimeout:       cfg.ReadTimeout,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       cfg.IdleTimeout,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		},
		shutdownTimeout: cfg.ShutdownTimeout,
	}
}

func routeTimeoutMiddleware(requestTimeout, streamTimeout time.Duration) func(http.Handler) http.Handler {
	stdTimeout := chimiddleware.Timeout(requestTimeout)
	if streamTimeout <= 0 {
		streamTimeout = requestTimeout
	}
	return func(next http.Handler) http.Handler {
		stdWrapped := stdTimeout(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/businesses/") && strings.HasSuffix(r.URL.Path, "/messages") {
				ctx, cancel := context.WithTimeout(r.Context(), streamTimeout)
				defer cancel()
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			stdWrapped.ServeHTTP(w, r)
		})
	}
}

func (server *Server) Handler() http.Handler {
	return server.httpServer.Handler
}

func (server *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", server.httpServer.Addr)
	if err != nil {
		return err
	}
	return server.Serve(ctx, listener)
}

func (server *Server) Serve(ctx context.Context, listener net.Listener) error {
	serveErrors := make(chan error, 1)
	go func() {
		serveErrors <- server.httpServer.Serve(listener)
	}()

	select {
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), server.shutdownTimeout)
		defer cancel()

		shutdownErr := server.httpServer.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = server.httpServer.Close()
		}
		serveErr := <-serveErrors
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(shutdownErr, serveErr)
	}
}
