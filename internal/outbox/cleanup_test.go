package outbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

type stubCleanupStore struct {
	sessionsDeleted int64
	tokensDeleted   int64
	idemDeleted     int64
	confirmExpired  int64
	filesDeleted    int64
	lastBatch       int
	errTarget       string
}

func (s *stubCleanupStore) PruneExpiredSessions(_ context.Context, _ time.Time, limit int) (int64, error) {
	s.lastBatch = limit
	if s.errTarget == "sessions" {
		return 0, errors.New("sessions error")
	}
	return s.sessionsDeleted, nil
}

func (s *stubCleanupStore) PruneAuthTokens(_ context.Context, _ time.Time, _ int) (int64, error) {
	if s.errTarget == "tokens" {
		return 0, errors.New("tokens error")
	}
	return s.tokensDeleted, nil
}

func (s *stubCleanupStore) PruneIdempotencyKeys(_ context.Context, _ int) (int64, error) {
	if s.errTarget == "idempotency" {
		return 0, errors.New("idem error")
	}
	return s.idemDeleted, nil
}

func (s *stubCleanupStore) ExpireAssistantConfirmations(_ context.Context, _ int) (int64, error) {
	if s.errTarget == "confirmations" {
		return 0, errors.New("confirm error")
	}
	return s.confirmExpired, nil
}

func (s *stubCleanupStore) PruneStaleFiles(_ context.Context, _, _ time.Time, _ int) (int64, error) {
	if s.errTarget == "files" {
		return 0, errors.New("files error")
	}
	return s.filesDeleted, nil
}

func TestCleanupRunnerRunOnce(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("Runs all cleanup targets and records Prometheus metrics", func(t *testing.T) {
		t.Parallel()
		reg := observability.NewRegistry()
		store := &stubCleanupStore{
			sessionsDeleted: 4,
			tokensDeleted:   3,
			idemDeleted:     2,
			confirmExpired:  1,
			filesDeleted:    5,
		}
		runner := outbox.NewCleanupRunner(store, logger, reg, 250)

		report, err := runner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce error: %v", err)
		}
		if store.lastBatch != 250 || report.Total() != 15 {
			t.Fatalf("unexpected report=%+v batch=%d", report, store.lastBatch)
		}
		rendered := reg.Render("worker")
		if len(rendered) == 0 {
			t.Fatal("expected rendered metrics")
		}
	})

	t.Run("Records error outcome when a cleanup target fails", func(t *testing.T) {
		t.Parallel()
		reg := observability.NewRegistry()
		store := &stubCleanupStore{errTarget: "confirmations"}
		runner := outbox.NewCleanupRunner(store, logger, reg, 0)

		if _, err := runner.RunOnce(context.Background()); err == nil {
			t.Fatal("expected error from failing cleanup target")
		}
	})
}
