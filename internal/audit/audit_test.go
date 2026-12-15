package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/jackc/pgx/v5/pgconn"
)

type stubQuerier struct {
	sql     string
	args    []any
	execErr error
}

func (s *stubQuerier) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	s.sql = sql
	s.args = arguments
	if s.execErr != nil {
		return pgconn.CommandTag{}, s.execErr
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestLogWith(t *testing.T) {
	t.Parallel()

	t.Run("Writes audit entry with marshaled metadata", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		bizID := "biz-1"
		userID := "user-1"
		aggID := "inv-1"

		err := audit.LogWith(context.Background(), q, audit.Entry{
			BusinessID:    &bizID,
			UserID:        &userID,
			Action:        "invoice.issued",
			AggregateType: "invoice",
			AggregateID:   &aggID,
			Metadata:      map[string]any{"invoiceNumber": "INV-1001"},
			RequestID:     "req-123",
			IPAddress:     "127.0.0.1",
			UserAgent:     "test-agent",
		})
		if err != nil {
			t.Fatalf("LogWith error: %v", err)
		}
		if !strings.Contains(q.sql, "INSERT INTO audit_logs") {
			t.Fatalf("unexpected sql: %s", q.sql)
		}
		if len(q.args) != 10 {
			t.Fatalf("args len = %d, want 10", len(q.args))
		}
		if q.args[2] != "invoice.issued" || q.args[3] != "invoice" || q.args[6] != "req-123" {
			t.Fatalf("unexpected args: %#v", q.args)
		}
		metaBytes, ok := q.args[5].([]byte)
		if !ok {
			t.Fatalf("metadata arg type = %T, want []byte", q.args[5])
		}
		var decoded map[string]any
		if err := json.Unmarshal(metaBytes, &decoded); err != nil || decoded["invoiceNumber"] != "INV-1001" {
			t.Fatalf("unexpected metadata json: %s (%v)", string(metaBytes), err)
		}
		if _, ok := q.args[9].(time.Time); !ok {
			t.Fatalf("created_at arg type = %T, want time.Time", q.args[9])
		}
	})

	t.Run("Falls back to empty object on unmarshalable metadata", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		err := audit.LogWith(context.Background(), q, audit.Entry{
			Action:        "test.action",
			AggregateType: "test",
			Metadata:      map[string]any{"bad": make(chan int)},
		})
		if err != nil {
			t.Fatalf("LogWith error: %v", err)
		}
		metaBytes, _ := q.args[5].([]byte)
		if string(metaBytes) != "{}" {
			t.Fatalf("metadata = %q, want {}", string(metaBytes))
		}
	})

	t.Run("Propagates database execution error", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{execErr: errors.New("connection refused")}
		err := audit.LogWith(context.Background(), q, audit.Entry{
			Action:        "test.action",
			AggregateType: "test",
		})
		if err == nil || !strings.Contains(err.Error(), "insert audit log") {
			t.Fatalf("expected wrapped insert audit log error, got %v", err)
		}
	})
}
