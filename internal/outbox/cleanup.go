package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultCleanupBatchSize      = 500
	defaultSessionRetentionGrace = 7 * 24 * time.Hour
	defaultTokenRetentionGrace   = 24 * time.Hour
	defaultPendingFileMaxAge     = 24 * time.Hour
	defaultDeletedFileMaxAge     = 30 * 24 * time.Hour
)

// CleanupReport summarizes the rows pruned or expired during one cleanup cycle.
type CleanupReport struct {
	RefreshSessionsDeleted int64
	AuthTokensDeleted      int64
	IdempotencyKeysDeleted int64
	ConfirmationsExpired   int64
	FilesDeleted           int64
}

// Total returns the total count of rows pruned or expired across all targets.
func (r CleanupReport) Total() int64 {
	return r.RefreshSessionsDeleted + r.AuthTokensDeleted + r.IdempotencyKeysDeleted + r.ConfirmationsExpired + r.FilesDeleted
}

// CleanupMetrics receives periodic cleanup and maintenance observations.
type CleanupMetrics interface {
	ObserveMaintenanceJob(job, outcome string, duration time.Duration)
	AddCleanupDeleted(target string, count int64)
}

// CleanupStore executes bounded expiration and deletion operations against PostgreSQL.
type CleanupStore interface {
	PruneExpiredSessions(ctx context.Context, cutoff time.Time, limit int) (int64, error)
	PruneAuthTokens(ctx context.Context, cutoff time.Time, limit int) (int64, error)
	PruneIdempotencyKeys(ctx context.Context, limit int) (int64, error)
	ExpireAssistantConfirmations(ctx context.Context, limit int) (int64, error)
	PruneStaleFiles(ctx context.Context, pendingCutoff, deletedCutoff time.Time, limit int) (int64, error)
}

// PostgresCleanupStore implements CleanupStore using bounded batched SQL statements.
type PostgresCleanupStore struct {
	pool *pgxpool.Pool
}

// NewPostgresCleanupStore constructs a PostgreSQL-backed CleanupStore.
func NewPostgresCleanupStore(pool *pgxpool.Pool) *PostgresCleanupStore {
	return &PostgresCleanupStore{pool: pool}
}

func (s *PostgresCleanupStore) PruneExpiredSessions(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH doomed AS (
			SELECT id
			FROM refresh_sessions
			WHERE expires_at < $1
			   OR (revoked_at IS NOT NULL AND revoked_at < $1)
			LIMIT $2
		)
		DELETE FROM refresh_sessions
		WHERE id IN (SELECT id FROM doomed)
	`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("prune expired refresh sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *PostgresCleanupStore) PruneAuthTokens(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH doomed AS (
			SELECT id
			FROM auth_tokens
			WHERE expires_at < $1
			   OR (consumed_at IS NOT NULL AND consumed_at < $1)
			LIMIT $2
		)
		DELETE FROM auth_tokens
		WHERE id IN (SELECT id FROM doomed)
	`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("prune expired auth tokens: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *PostgresCleanupStore) PruneIdempotencyKeys(ctx context.Context, limit int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH doomed AS (
			SELECT id
			FROM idempotency_keys
			WHERE expires_at <= NOW()
			LIMIT $1
		)
		DELETE FROM idempotency_keys
		WHERE id IN (SELECT id FROM doomed)
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("prune expired idempotency keys: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *PostgresCleanupStore) ExpireAssistantConfirmations(ctx context.Context, limit int) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin expire confirmations tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	now := time.Now().UTC()
	rows, err := tx.Query(ctx, `
		WITH target AS (
			SELECT id
			FROM assistant_confirmations
			WHERE status = 'pending' AND expires_at <= $1
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE assistant_confirmations AS c
		SET status = 'expired',
		    failure_reason = COALESCE(c.failure_reason, 'Confirmation expired'),
		    updated_at = $1
		FROM target t
		WHERE c.id = t.id
		RETURNING c.tool_call_id
	`, now, limit)
	if err != nil {
		return 0, fmt.Errorf("expire stale assistant confirmations: %w", err)
	}

	toolCallIDs := make([]string, 0)
	for rows.Next() {
		var toolCallID string
		if scanErr := rows.Scan(&toolCallID); scanErr != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired confirmation tool call id: %w", scanErr)
		}
		toolCallIDs = append(toolCallIDs, toolCallID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired confirmation tool call ids: %w", err)
	}
	rows.Close()

	if len(toolCallIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE assistant_tool_calls
			SET confirmation_status = 'expired',
			    execution_status = 'failed',
			    updated_at = $1
			WHERE id = ANY($2::uuid[]) AND confirmation_status = 'pending'
		`, now, toolCallIDs); err != nil {
			return 0, fmt.Errorf("expire assistant tool calls: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit expire confirmations tx: %w", err)
	}
	return int64(len(toolCallIDs)), nil
}

func (s *PostgresCleanupStore) PruneStaleFiles(ctx context.Context, pendingCutoff, deletedCutoff time.Time, limit int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH doomed AS (
			SELECT id
			FROM files
			WHERE (lifecycle_status = 'pending' AND created_at < $1)
			   OR (lifecycle_status = 'deleted' AND created_at < $2)
			LIMIT $3
		)
		DELETE FROM files
		WHERE id IN (SELECT id FROM doomed)
	`, pendingCutoff, deletedCutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("prune stale files: %w", err)
	}
	return tag.RowsAffected(), nil
}

// CleanupRunner coordinates periodic expiration and deletion of stale operational records.
type CleanupRunner struct {
	store     CleanupStore
	logger    *slog.Logger
	metrics   CleanupMetrics
	batchSize int
	nowFn     func() time.Time
}

// NewCleanupRunner builds a CleanupRunner with safe default batch size and logger.
func NewCleanupRunner(store CleanupStore, logger *slog.Logger, metrics CleanupMetrics, batchSize int) *CleanupRunner {
	if logger == nil {
		logger = slog.Default()
	}
	if batchSize <= 0 {
		batchSize = defaultCleanupBatchSize
	}
	return &CleanupRunner{
		store:     store,
		logger:    logger,
		metrics:   metrics,
		batchSize: batchSize,
		nowFn:     func() time.Time { return time.Now().UTC() },
	}
}

// RunOnce executes a single bounded pass across all cleanup targets.
func (r *CleanupRunner) RunOnce(ctx context.Context) (CleanupReport, error) {
	started := time.Now()
	now := r.nowFn()
	var report CleanupReport

	sessions, err := r.store.PruneExpiredSessions(ctx, now.Add(-defaultSessionRetentionGrace), r.batchSize)
	if err != nil {
		r.observeJob("error", time.Since(started))
		return report, err
	}
	report.RefreshSessionsDeleted = sessions

	tokens, err := r.store.PruneAuthTokens(ctx, now.Add(-defaultTokenRetentionGrace), r.batchSize)
	if err != nil {
		r.observeJob("error", time.Since(started))
		return report, err
	}
	report.AuthTokensDeleted = tokens

	idemKeys, err := r.store.PruneIdempotencyKeys(ctx, r.batchSize)
	if err != nil {
		r.observeJob("error", time.Since(started))
		return report, err
	}
	report.IdempotencyKeysDeleted = idemKeys

	confirmations, err := r.store.ExpireAssistantConfirmations(ctx, r.batchSize)
	if err != nil {
		r.observeJob("error", time.Since(started))
		return report, err
	}
	report.ConfirmationsExpired = confirmations

	files, err := r.store.PruneStaleFiles(ctx, now.Add(-defaultPendingFileMaxAge), now.Add(-defaultDeletedFileMaxAge), r.batchSize)
	if err != nil {
		r.observeJob("error", time.Since(started))
		return report, err
	}
	report.FilesDeleted = files

	if r.metrics != nil {
		r.metrics.AddCleanupDeleted("refresh_sessions", sessions)
		r.metrics.AddCleanupDeleted("auth_tokens", tokens)
		r.metrics.AddCleanupDeleted("idempotency_keys", idemKeys)
		r.metrics.AddCleanupDeleted("assistant_confirmations_expired", confirmations)
		r.metrics.AddCleanupDeleted("files", files)
	}
	r.observeJob("ok", time.Since(started))

	if report.Total() > 0 {
		r.logger.InfoContext(ctx, "worker cleanup completed",
			"refresh_sessions_deleted", report.RefreshSessionsDeleted,
			"auth_tokens_deleted", report.AuthTokensDeleted,
			"idempotency_keys_deleted", report.IdempotencyKeysDeleted,
			"confirmations_expired", report.ConfirmationsExpired,
			"files_deleted", report.FilesDeleted,
		)
	}
	return report, nil
}

func (r *CleanupRunner) observeJob(outcome string, duration time.Duration) {
	if r.metrics != nil {
		r.metrics.ObserveMaintenanceJob("cleanup", outcome, duration)
	}
}
