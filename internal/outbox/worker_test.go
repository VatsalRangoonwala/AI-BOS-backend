package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

type fakeStore struct {
	events       []outbox.Event
	processedIDs []string
	failures     []failureRecord
}

type failureRecord struct {
	eventID         string
	attempts        int
	lastError       string
	nextAvailableAt time.Time
	deadLetter      bool
}

func (f *fakeStore) ClaimNextBatch(_ context.Context, _ int, _ time.Duration) ([]outbox.Event, error) {
	out := make([]outbox.Event, len(f.events))
	copy(out, f.events)
	f.events = nil
	return out, nil
}

func (f *fakeStore) MarkProcessed(_ context.Context, eventID string) error {
	f.processedIDs = append(f.processedIDs, eventID)
	return nil
}

func (f *fakeStore) MarkFailed(_ context.Context, eventID string, attempts int, lastError string, nextAvailableAt time.Time, deadLetter bool) error {
	f.failures = append(f.failures, failureRecord{
		eventID:         eventID,
		attempts:        attempts,
		lastError:       lastError,
		nextAvailableAt: nextAvailableAt,
		deadLetter:      deadLetter,
	})
	return nil
}

func TestWorkerProcessOnce(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("Processes registered event and acknowledges unregistered event", func(t *testing.T) {
		t.Parallel()
		store := &fakeStore{
			events: []outbox.Event{
				{ID: "ev-1", BusinessID: "b1", AggregateID: "inv-1", EventType: "invoice.issued", Payload: json.RawMessage(`{}`), Attempts: 1},
				{ID: "ev-2", BusinessID: "b1", AggregateID: "ord-1", EventType: "order.confirmed", Payload: json.RawMessage(`{}`), Attempts: 1},
			},
		}
		w := outbox.NewWorker(store, logger)
		handled := ""
		w.Register("invoice.issued", func(_ context.Context, ev outbox.Event) error {
			handled = ev.AggregateID
			return nil
		})

		count, err := w.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("ProcessOnce error: %v", err)
		}
		if count != 2 || handled != "inv-1" {
			t.Fatalf("count=%d handled=%q, want 2 and inv-1", count, handled)
		}
		if len(store.processedIDs) != 2 || len(store.failures) != 0 {
			t.Fatalf("unexpected processed=%v failures=%+v", store.processedIDs, store.failures)
		}
	})

	t.Run("Retries below maxAttempts and dead-letters at maxAttempts", func(t *testing.T) {
		t.Parallel()
		store := &fakeStore{
			events: []outbox.Event{
				{ID: "ev-retry", BusinessID: "b1", AggregateID: "inv-2", EventType: "invoice.issued", Attempts: 2},
				{ID: "ev-dead", BusinessID: "b1", AggregateID: "inv-3", EventType: "invoice.issued", Attempts: 3},
			},
		}
		w := outbox.NewWorker(store, logger, outbox.WithMaxAttempts(3), outbox.WithBaseBackoff(5*time.Second))
		w.Register("invoice.issued", func(_ context.Context, _ outbox.Event) error {
			return errors.New("temporary failure")
		})

		count, err := w.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("ProcessOnce error: %v", err)
		}
		if count != 0 {
			t.Fatalf("count=%d, want 0", count)
		}
		if len(store.failures) != 2 {
			t.Fatalf("failures = %d, want 2", len(store.failures))
		}
		if store.failures[0].deadLetter {
			t.Fatal("expected attempt 2 of 3 to retry instead of dead-lettering")
		}
		if !store.failures[1].deadLetter {
			t.Fatal("expected attempt 3 of 3 to be marked dead_letter")
		}
	})
}

func TestBackoffDuration(t *testing.T) {
	t.Parallel()
	base := 5 * time.Second
	if got := outbox.BackoffDuration(1, base); got != 5*time.Second {
		t.Fatalf("attempt 1 = %v, want 5s", got)
	}
	if got := outbox.BackoffDuration(2, base); got != 10*time.Second {
		t.Fatalf("attempt 2 = %v, want 10s", got)
	}
	if got := outbox.BackoffDuration(20, base); got != 15*time.Minute {
		t.Fatalf("attempt 20 = %v, want 15m cap", got)
	}
}

func TestWorkerWithMetricsAndTracer(t *testing.T) {
	t.Parallel()

	reg := observability.NewRegistry()
	tracer := observability.NewW3CTracer()
	store := &fakeStore{
		events: []outbox.Event{
			{ID: "ev-ok", BusinessID: "b1", AggregateID: "inv-1", EventType: "invoice.issued", Attempts: 1},
			{ID: "ev-fail", BusinessID: "b1", AggregateID: "inv-2", EventType: "payment_reminder.requested", Attempts: 1},
			{ID: "ev-unhandled", BusinessID: "b1", AggregateID: "ord-1", EventType: "order.confirmed", Attempts: 1},
		},
	}

	var handlerTraceID string
	w := outbox.NewWorker(
		store,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		outbox.WithMaxAttempts(3),
		outbox.WithMetrics(reg),
		outbox.WithTracer(tracer),
	)
	w.Register("invoice.issued", func(ctx context.Context, _ outbox.Event) error {
		handlerTraceID = observability.TraceIDFromContext(ctx)
		return nil
	})
	w.Register("payment_reminder.requested", func(_ context.Context, _ outbox.Event) error {
		return errors.New("provider timeout")
	})

	processed, err := w.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce error: %v", err)
	}
	if processed != 2 {
		t.Fatalf("processed = %d, want 2", processed)
	}
	if len(handlerTraceID) != 32 {
		t.Fatalf("expected 32-hex trace ID inside outbox handler, got %q", handlerTraceID)
	}

	rendered := reg.Render("worker")
	for _, want := range []string{
		`aibos_outbox_events_total{event_type="invoice.issued",outcome="processed"} 1`,
		`aibos_outbox_events_total{event_type="payment_reminder.requested",outcome="retried"} 1`,
		`aibos_outbox_events_total{event_type="order.confirmed",outcome="unhandled"} 1`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("missing outbox metric %q in:\n%s", want, rendered)
		}
	}
}
