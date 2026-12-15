//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
	"github.com/google/uuid"
)

func TestObservabilityMetricsAndWorkerCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	db, err := postgres.Open(ctx, postgres.Config{
		URL:             environmentOrDefault("TEST_DATABASE_URL", "postgres://aibos:aibos_local@localhost:5433/aibos?sslmode=disable"),
		PoolMax:         5,
		PoolMin:         1,
		ConnectTimeout:  3 * time.Second,
		HealthTimeout:   3 * time.Second,
		MaxConnLifetime: 5 * time.Minute,
		MaxConnIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open PostgreSQL pool: %v", err)
	}
	defer db.Close()

	cache, err := redisstore.Open(redisstore.Config{
		URL:           environmentOrDefault("TEST_REDIS_URL", "redis://localhost:6380/0"),
		DialTimeout:   3 * time.Second,
		ReadTimeout:   3 * time.Second,
		WriteTimeout:  3 * time.Second,
		HealthTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("open Redis client: %v", err)
	}
	defer func() {
		if closeErr := cache.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	pool := db.RawPool()
	userID := uuid.NewString()
	bizID := uuid.NewString()
	convID := uuid.NewString()
	msgID := uuid.NewString()
	expiredToolCallID := uuid.NewString()
	activeToolCallID := uuid.NewString()
	expiredConfID := uuid.NewString()
	activeConfID := uuid.NewString()
	expiredSessionID := uuid.NewString()
	activeSessionID := uuid.NewString()
	expiredTokenID := uuid.NewString()
	activeTokenID := uuid.NewString()
	expiredIdemID := uuid.NewString()
	activeIdemID := uuid.NewString()
	staleFileID := uuid.NewString()
	readyFileID := uuid.NewString()
	outboxID := uuid.NewString()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, email, password_hash, full_name, status)
		VALUES ($1, $2, 'hash', 'Cleanup Test User', 'active')
	`, userID, "cleanup_"+suffix+"@example.com"); err != nil {
		t.Fatalf("insert test user: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM businesses WHERE id = $1`, bizID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO businesses (id, name) VALUES ($1, 'Cleanup Test Biz')
	`, bizID); err != nil {
		t.Fatalf("insert test business: %v", err)
	}

	now := time.Now().UTC()
	// Seed expired + active sessions
	if _, err := pool.Exec(ctx, `
		INSERT INTO refresh_sessions (id, user_id, token_hash, expires_at)
		VALUES
			($1, $3, $4, $5),
			($2, $3, $6, $7)
	`, expiredSessionID, activeSessionID, userID,
		"expired_sess_"+suffix, now.Add(-10*24*time.Hour),
		"active_sess_"+suffix, now.Add(24*time.Hour),
	); err != nil {
		t.Fatalf("insert test sessions: %v", err)
	}

	// Seed expired + active auth tokens
	if _, err := pool.Exec(ctx, `
		INSERT INTO auth_tokens (id, user_id, token_hash, token_type, expires_at)
		VALUES
			($1, $3, $4, 'password_reset', $5),
			($2, $3, $6, 'email_verification', $7)
	`, expiredTokenID, activeTokenID, userID,
		"expired_tok_"+suffix, now.Add(-48*time.Hour),
		"active_tok_"+suffix, now.Add(12*time.Hour),
	); err != nil {
		t.Fatalf("insert test auth tokens: %v", err)
	}

	// Seed expired + active idempotency keys
	if _, err := pool.Exec(ctx, `
		INSERT INTO idempotency_keys (id, business_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at)
		VALUES
			($1, $3, 'idem-exp-' || $4, 'POST /orders', 'h1', 201, '{}', $5),
			($2, $3, 'idem-act-' || $4, 'POST /orders', 'h2', 201, '{}', $6)
	`, expiredIdemID, activeIdemID, bizID, suffix, now.Add(-time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatalf("insert test idempotency keys: %v", err)
	}

	// Seed conversation, tool calls, and expired/active assistant confirmations
	if _, err := pool.Exec(ctx, `
		INSERT INTO conversations (id, business_id, user_id, title, model)
		VALUES ($1, $2, $3, 'Cleanup Conv', 'gemini-2.5-flash')
	`, convID, bizID, userID); err != nil {
		t.Fatalf("insert test conversation: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO messages (id, business_id, conversation_id, role, content, status)
		VALUES ($1, $2, $3, 'assistant', 'preview', 'confirmation_required')
	`, msgID, bizID, convID); err != nil {
		t.Fatalf("insert test message: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO assistant_tool_calls (id, business_id, conversation_id, message_id, provider_call_id, tool_name, mode, authorization_status, confirmation_status, execution_status)
		VALUES
			($1, $3, $4, $5, 'call-exp', 'adjust_stock', 'write', 'allowed', 'pending', 'previewed'),
			($2, $3, $4, $5, 'call-act', 'adjust_stock', 'write', 'allowed', 'pending', 'previewed')
	`, expiredToolCallID, activeToolCallID, bizID, convID, msgID); err != nil {
		t.Fatalf("insert test tool calls: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO assistant_confirmations (id, business_id, user_id, conversation_id, message_id, tool_call_id, tool_name, arguments_json, arguments_hash, summary, preview_card, status, expires_at)
		VALUES
			($1, $3, $4, $5, $6, $7, 'adjust_stock', '{}', 'ah1', 'expired preview', '{}', 'pending', $9),
			($2, $3, $4, $5, $6, $8, 'adjust_stock', '{}', 'ah2', 'active preview', '{}', 'pending', $10)
	`, expiredConfID, activeConfID, bizID, userID, convID, msgID, expiredToolCallID, activeToolCallID, now.Add(-time.Minute), now.Add(10*time.Minute)); err != nil {
		t.Fatalf("insert test confirmations: %v", err)
	}

	// Seed stale pending file + ready file
	if _, err := pool.Exec(ctx, `
		INSERT INTO files (id, business_id, object_key, media_type, size_bytes, checksum_sha256, visibility, lifecycle_status, created_at)
		VALUES
			($1, $3, $4, 'application/pdf', 0, 'abc', 'private', 'pending', $6),
			($2, $3, $5, 'application/pdf', 120, 'def', 'signed', 'ready', $6)
	`, staleFileID, readyFileID, bizID, "tmp/"+staleFileID+".pdf", "invoices/"+readyFileID+".pdf", now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("insert test files: %v", err)
	}

	// Seed pending outbox event
	if _, err := pool.Exec(ctx, `
		INSERT INTO outbox_events (id, business_id, aggregate_type, aggregate_id, event_type, payload, status, created_at)
		VALUES ($1, $2, 'invoice', $3, 'invoice.issued', '{}', 'pending', $4)
	`, outboxID, bizID, uuid.NewString(), now.Add(-15*time.Second)); err != nil {
		t.Fatalf("insert test outbox event: %v", err)
	}

	reg := observability.NewRegistry()
	reg.RegisterPoolStats(func() observability.PoolStats {
		st := pool.Stat()
		return observability.PoolStats{
			TotalConns:    st.TotalConns(),
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			MaxConns:      st.MaxConns(),
		}
	})

	runner := outbox.NewCleanupRunner(outbox.NewPostgresCleanupStore(pool), slog.New(slog.NewTextHandler(io.Discard, nil)), reg, 500)
	report, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("CleanupRunner.RunOnce error: %v", err)
	}
	if report.RefreshSessionsDeleted < 1 || report.AuthTokensDeleted < 1 || report.IdempotencyKeysDeleted < 1 || report.ConfirmationsExpired < 1 || report.FilesDeleted < 1 {
		t.Fatalf("expected all cleanup targets >= 1, got %+v", report)
	}

	// Verify active records remain untouched while expired confirmation & tool call transitioned to expired
	var activeCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_sessions WHERE id IN ($1, $2)`, expiredSessionID, activeSessionID).Scan(&activeCount); err != nil || activeCount != 1 {
		t.Fatalf("expected only active session remaining (1), got %d (err=%v)", activeCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM files WHERE id IN ($1, $2)`, staleFileID, readyFileID).Scan(&activeCount); err != nil || activeCount != 1 {
		t.Fatalf("expected only ready file remaining (1), got %d (err=%v)", activeCount, err)
	}

	var expConfStatus, expToolStatus, actConfStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM assistant_confirmations WHERE id = $1`, expiredConfID).Scan(&expConfStatus); err != nil || expConfStatus != "expired" {
		t.Fatalf("expired confirmation status = %q (err=%v)", expConfStatus, err)
	}
	if err := pool.QueryRow(ctx, `SELECT confirmation_status FROM assistant_tool_calls WHERE id = $1`, expiredToolCallID).Scan(&expToolStatus); err != nil || expToolStatus != "expired" {
		t.Fatalf("expired tool call status = %q (err=%v)", expToolStatus, err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM assistant_confirmations WHERE id = $1`, activeConfID).Scan(&actConfStatus); err != nil || actConfStatus != "pending" {
		t.Fatalf("active confirmation status = %q, want pending (err=%v)", actConfStatus, err)
	}

	// Verify queue stats query & /metrics exposition
	outboxStore := outbox.NewPostgresStore(pool)
	qStats, err := outboxStore.GetQueueStats(ctx)
	if err != nil {
		t.Fatalf("GetQueueStats error: %v", err)
	}
	if qStats.Pending < 1 || qStats.OldestPendingAgeSec <= 0 {
		t.Fatalf("unexpected queue stats: %+v", qStats)
	}
	reg.SetOutboxQueueStats(qStats.Pending, qStats.Processing, qStats.DeadLetter, qStats.OldestPendingAgeSec)

	srv := httpserver.New(httpserver.Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    5 * time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024 * 1024,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), httpserver.Dependencies{
		Postgres: db,
		Redis:    cache,
		Metrics:  reg.HTTPHandler("api"),
	}, observability.Hooks{
		Metrics: reg,
		Tracer:  observability.NewW3CTracer(),
	})

	readyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(readyRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if readyRec.Code != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200", readyRec.Code)
	}

	metricsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", metricsRec.Code)
	}
	body := metricsRec.Body.String()
	for _, want := range []string{
		`aibos_dependency_up{dependency="postgres"} 1`,
		`aibos_dependency_up{dependency="redis"} 1`,
		`aibos_worker_cleanup_rows_deleted_total{target="refresh_sessions"}`,
		`aibos_outbox_pending_events`,
		`aibos_db_pool_total_conns`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing metric %q in:\n%s", want, body)
		}
	}
}
