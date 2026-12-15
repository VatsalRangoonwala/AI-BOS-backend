package observability_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

func TestRegistryRenderAndHTTPHandler(t *testing.T) {
	t.Parallel()

	reg := observability.NewRegistry()
	reg.RegisterPoolStats(func() observability.PoolStats {
		return observability.PoolStats{TotalConns: 10, AcquiredConns: 2, IdleConns: 8, MaxConns: 20}
	})

	reg.IncHTTPInFlight()
	reg.ObserveHTTPRequest(context.Background(), http.MethodGet, `/api/v1/customers`, http.StatusOK, 120*time.Millisecond)
	reg.ObserveHTTPRequest(context.Background(), http.MethodPost, `/api/v1/orders`, http.StatusCreated, 450*time.Millisecond)
	reg.DecHTTPInFlight()

	reg.ObserveDependencyCheck(context.Background(), "postgres", true, 5*time.Millisecond)
	reg.ObserveDependencyCheck(context.Background(), "redis", false, 15*time.Millisecond)

	reg.ObserveOutboxEvent("invoice.issued", "processed", 30*time.Millisecond)
	reg.SetOutboxQueueStats(3, 1, 2, 42.5)

	reg.ObserveMaintenanceJob("cleanup", "ok", 80*time.Millisecond)
	reg.AddCleanupDeleted("refresh_sessions", 5)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	reg.HTTPHandler("api").ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain; version=0.0.4") {
		t.Fatalf("Content-Type = %q", ct)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`aibos_process_uptime_seconds{service="api"}`,
		`aibos_http_requests_in_flight 0`,
		`aibos_http_requests_total{method="GET",route="/api/v1/customers",status="200"} 1`,
		`aibos_http_request_duration_seconds_bucket{method="GET",route="/api/v1/customers",le="0.3"} 1`,
		`aibos_http_request_duration_seconds_bucket{method="POST",route="/api/v1/orders",le="0.3"} 0`,
		`aibos_http_request_duration_seconds_bucket{method="POST",route="/api/v1/orders",le="0.5"} 1`,
		`aibos_dependency_up{dependency="postgres"} 1`,
		`aibos_dependency_up{dependency="redis"} 0`,
		`aibos_outbox_events_total{event_type="invoice.issued",outcome="processed"} 1`,
		`aibos_outbox_pending_events 3`,
		`aibos_outbox_dead_letter_events 2`,
		`aibos_outbox_oldest_pending_age_seconds 42.500`,
		`aibos_worker_maintenance_runs_total{job="cleanup",outcome="ok"} 1`,
		`aibos_worker_cleanup_rows_deleted_total{target="refresh_sessions"} 5`,
		`aibos_db_pool_acquired_conns 2`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q\nbody:\n%s", want, body)
		}
	}
}

func TestRegistryConcurrentObservations(t *testing.T) {
	t.Parallel()

	reg := observability.NewRegistry()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				reg.IncHTTPInFlight()
				reg.ObserveHTTPRequest(context.Background(), http.MethodGet, "/healthz", http.StatusOK, time.Millisecond)
				reg.ObserveOutboxEvent("order.confirmed", "processed", time.Millisecond)
				reg.AddCleanupDeleted("auth_tokens", int64(id%2+1))
				reg.DecHTTPInFlight()
			}
		}(i)
	}
	wg.Wait()

	out := reg.Render("api")
	if !strings.Contains(out, `aibos_http_requests_total{method="GET",route="/healthz",status="200"} 400`) {
		t.Fatalf("unexpected concurrent count in:\n%s", out)
	}
}

func TestW3CTracerPropagation(t *testing.T) {
	t.Parallel()

	tracer := observability.NewW3CTracer()

	t.Run("Generates new trace and span IDs when no traceparent provided", func(t *testing.T) {
		t.Parallel()
		ctx, span := tracer.Start(context.Background(), "http.request")
		defer span.End()

		traceID := observability.TraceIDFromContext(ctx)
		spanID := observability.SpanIDFromContext(ctx)
		tp := observability.TraceparentFromContext(ctx)
		if len(traceID) != 32 || len(spanID) != 16 || !strings.HasPrefix(tp, "00-"+traceID+"-"+spanID+"-") {
			t.Fatalf("invalid generated traceparent: trace=%q span=%q tp=%q", traceID, spanID, tp)
		}
	})

	t.Run("Preserves incoming trace ID and mints child span ID", func(t *testing.T) {
		t.Parallel()
		incomingTrace := "4bf92f3577b34da6a3ce929d0e0e4736"
		incomingSpan := "00f067aa0ba902b7"
		ctx := observability.WithIncomingTraceparent(context.Background(), "00-"+incomingTrace+"-"+incomingSpan+"-01")
		ctx, span := tracer.Start(ctx, "http.request")
		defer span.End()

		if got := observability.TraceIDFromContext(ctx); got != incomingTrace {
			t.Fatalf("traceID = %q, want %q", got, incomingTrace)
		}
		if got := observability.SpanIDFromContext(ctx); got == "" || got == incomingSpan {
			t.Fatalf("expected new child span ID, got %q", got)
		}
	})

	t.Run("Rejects invalid or zero traceparent headers", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{
			"",
			"invalid",
			"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
			"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
			"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		} {
			if _, ok := observability.ParseTraceparent(bad); ok {
				t.Fatalf("expected invalid traceparent %q to fail", bad)
			}
		}
	})
}
