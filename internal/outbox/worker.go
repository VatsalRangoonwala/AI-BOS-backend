package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultBatchSize        = 20
	defaultMaxAttempts      = 5
	defaultBaseBackoff      = 5 * time.Second
	maxBackoff              = 15 * time.Minute
	defaultStaleLockTimeout = 2 * time.Minute
	maxErrorLen             = 1000
)

type Event struct {
	ID            string
	BusinessID    string
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       json.RawMessage
	Attempts      int
}

type HandlerFunc func(ctx context.Context, ev Event) error

type Store interface {
	ClaimNextBatch(ctx context.Context, limit int, staleLockTimeout time.Duration) ([]Event, error)
	MarkProcessed(ctx context.Context, eventID string) error
	MarkFailed(ctx context.Context, eventID string, attempts int, lastError string, nextAvailableAt time.Time, deadLetter bool) error
}

type PostgresStore struct {
	pool *pgxpool.Pool
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

func (s *PostgresStore) ClaimNextBatch(ctx context.Context, limit int, staleLockTimeout time.Duration) ([]Event, error) {
	if limit <= 0 {
		limit = defaultBatchSize
	}
	now := time.Now().UTC()
	staleCutoff := now.Add(-staleLockTimeout)

	rows, err := s.pool.Query(ctx, `
		WITH next_events AS (
			SELECT id
			FROM outbox_events
			WHERE (status = 'pending' AND available_at <= $1)
			   OR (status = 'processing' AND locked_at <= $2)
			ORDER BY created_at ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events AS o
		SET status = 'processing',
		    locked_at = $1,
		    attempts = o.attempts + 1
		FROM next_events AS n
		WHERE o.id = n.id
		RETURNING o.id, o.business_id, o.aggregate_type, o.aggregate_id, o.event_type, o.payload, o.attempts
	`, now, staleCutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("claim outbox batch: %w", err)
	}
	defer rows.Close()

	events := make([]Event, 0, limit)
	for rows.Next() {
		var ev Event
		if err := rows.Scan(
			&ev.ID,
			&ev.BusinessID,
			&ev.AggregateType,
			&ev.AggregateID,
			&ev.EventType,
			&ev.Payload,
			&ev.Attempts,
		); err != nil {
			return nil, fmt.Errorf("scan claimed outbox event: %w", err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimed outbox events: %w", err)
	}
	return events, nil
}

func (s *PostgresStore) MarkProcessed(ctx context.Context, eventID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		SET status = 'processed',
		    processed_at = NOW(),
		    locked_at = NULL,
		    last_error = NULL
		WHERE id = $1
	`, eventID)
	if err != nil {
		return fmt.Errorf("mark outbox event processed: %w", err)
	}
	return nil
}

func (s *PostgresStore) MarkFailed(ctx context.Context, eventID string, _ int, lastError string, nextAvailableAt time.Time, deadLetter bool) error {
	if len(lastError) > maxErrorLen {
		lastError = lastError[:maxErrorLen]
	}
	nextStatus := "pending"
	if deadLetter {
		nextStatus = "dead_letter"
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE outbox_events
		SET status = $1,
		    available_at = $2,
		    locked_at = NULL,
		    last_error = $3
		WHERE id = $4
	`, nextStatus, nextAvailableAt, lastError, eventID)
	if err != nil {
		return fmt.Errorf("mark outbox event failed: %w", err)
	}
	return nil
}

// Metrics receives outbox processing counts and duration observations.
type Metrics interface {
	ObserveOutboxEvent(eventType, outcome string, duration time.Duration)
}

// QueueStats captures point-in-time outbox queue depth and age.
type QueueStats struct {
	Pending             int64
	Processing          int64
	DeadLetter          int64
	OldestPendingAgeSec float64
}

// GetQueueStats returns current pending, processing, dead-letter counts and oldest pending event age.
func (s *PostgresStore) GetQueueStats(ctx context.Context) (QueueStats, error) {
	var stats QueueStats
	if err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status = 'pending') AS pending_count,
			COUNT(*) FILTER (WHERE status = 'processing') AS processing_count,
			COUNT(*) FILTER (WHERE status = 'dead_letter') AS dead_letter_count,
			COALESCE(EXTRACT(EPOCH FROM (NOW() - MIN(created_at) FILTER (WHERE status = 'pending'))), 0)::double precision
		FROM outbox_events
	`).Scan(&stats.Pending, &stats.Processing, &stats.DeadLetter, &stats.OldestPendingAgeSec); err != nil {
		return QueueStats{}, fmt.Errorf("query outbox queue stats: %w", err)
	}
	return stats, nil
}

type Worker struct {
	store            Store
	logger           *slog.Logger
	metrics          Metrics
	tracer           observability.Tracer
	mu               sync.RWMutex
	handlers         map[string]HandlerFunc
	batchSize        int
	maxAttempts      int
	baseBackoff      time.Duration
	staleLockTimeout time.Duration
	nowFn            func() time.Time
}

type Option func(*Worker)

func WithBatchSize(size int) Option {
	return func(w *Worker) {
		if size > 0 {
			w.batchSize = size
		}
	}
}

func WithMaxAttempts(attempts int) Option {
	return func(w *Worker) {
		if attempts > 0 {
			w.maxAttempts = attempts
		}
	}
}

func WithBaseBackoff(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.baseBackoff = d
		}
	}
}

func WithStaleLockTimeout(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.staleLockTimeout = d
		}
	}
}

func WithMetrics(m Metrics) Option {
	return func(w *Worker) {
		w.metrics = m
	}
}

func WithTracer(t observability.Tracer) Option {
	return func(w *Worker) {
		if t != nil {
			w.tracer = t
		}
	}
}

func NewWorker(store Store, logger *slog.Logger, opts ...Option) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{
		store:            store,
		logger:           logger,
		tracer:           observability.NoopTracer{},
		handlers:         make(map[string]HandlerFunc),
		batchSize:        defaultBatchSize,
		maxAttempts:      defaultMaxAttempts,
		baseBackoff:      defaultBaseBackoff,
		staleLockTimeout: defaultStaleLockTimeout,
		nowFn:            func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

func (w *Worker) Register(eventType string, handler HandlerFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handlers[eventType] = handler
}

func (w *Worker) handlerFor(eventType string) (HandlerFunc, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	h, ok := w.handlers[eventType]
	return h, ok
}

func (w *Worker) ProcessOnce(ctx context.Context) (int, error) {
	events, err := w.store.ClaimNextBatch(ctx, w.batchSize, w.staleLockTimeout)
	if err != nil {
		return 0, err
	}

	processed := 0
	for _, ev := range events {
		started := time.Now()
		evCtx, span := w.tracer.Start(ctx, "outbox.event")

		handler, ok := w.handlerFor(ev.EventType)
		if !ok {
			if err := w.store.MarkProcessed(evCtx, ev.ID); err != nil {
				span.RecordError(err)
				span.End()
				return processed, err
			}
			w.observeEvent(ev.EventType, "unhandled", time.Since(started))
			span.End()
			processed++
			continue
		}

		if err := handler(evCtx, ev); err != nil {
			span.RecordError(err)
			deadLetter := ev.Attempts >= w.maxAttempts
			nextAt := w.nowFn().Add(BackoffDuration(ev.Attempts, w.baseBackoff))
			if markErr := w.store.MarkFailed(evCtx, ev.ID, ev.Attempts, err.Error(), nextAt, deadLetter); markErr != nil {
				span.RecordError(markErr)
				span.End()
				return processed, markErr
			}
			outcome := "retried"
			if deadLetter {
				outcome = "dead_letter"
			}
			w.observeEvent(ev.EventType, outcome, time.Since(started))
			span.End()
			w.logger.WarnContext(evCtx, "outbox event handler failed",
				"eventId", ev.ID,
				"businessId", ev.BusinessID,
				"aggregateType", ev.AggregateType,
				"aggregateId", ev.AggregateID,
				"eventType", ev.EventType,
				"attempts", ev.Attempts,
				"deadLetter", deadLetter,
			)
			continue
		}

		if err := w.store.MarkProcessed(evCtx, ev.ID); err != nil {
			span.RecordError(err)
			span.End()
			return processed, err
		}
		w.observeEvent(ev.EventType, "processed", time.Since(started))
		span.End()
		processed++
	}
	return processed, nil
}

func (w *Worker) observeEvent(eventType, outcome string, duration time.Duration) {
	if w.metrics != nil {
		w.metrics.ObserveOutboxEvent(eventType, outcome, duration)
	}
}

func (w *Worker) Run(ctx context.Context, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if _, err := w.ProcessOnce(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("outbox poll failed", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func BackoffDuration(attempts int, base time.Duration) time.Duration {
	if attempts <= 1 {
		return base
	}
	shift := attempts - 1
	if shift > 10 {
		shift = 10
	}
	d := base << shift
	if d > maxBackoff || d <= 0 {
		return maxBackoff
	}
	return d
}
