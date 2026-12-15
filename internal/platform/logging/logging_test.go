package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

func TestNewRedactsSensitiveAttributes(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer
	logger := New(&output, "info")
	logger.Info("configuration", slog.String("database_password", "top-secret"), slog.String("component", "api"))

	logged := output.String()
	if strings.Contains(logged, "top-secret") {
		t.Fatalf("log output leaked secret: %s", logged)
	}
	if !strings.Contains(logged, "[REDACTED]") {
		t.Fatalf("log output did not contain redaction marker: %s", logged)
	}
}

func TestNewEmitsTraceAndSpanIDsFromContext(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer
	logger := New(&output, "info")
	tracer := observability.NewW3CTracer()
	ctx, span := tracer.Start(context.Background(), "test.op")
	defer span.End()

	logger.InfoContext(ctx, "traced log", slog.String("component", "worker"))

	var parsed map[string]any
	if err := json.Unmarshal(output.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal json log: %v", err)
	}
	if parsed["trace_id"] != observability.TraceIDFromContext(ctx) {
		t.Fatalf("trace_id = %v, want %q", parsed["trace_id"], observability.TraceIDFromContext(ctx))
	}
	if parsed["span_id"] != observability.SpanIDFromContext(ctx) {
		t.Fatalf("span_id = %v, want %q", parsed["span_id"], observability.SpanIDFromContext(ctx))
	}
}
