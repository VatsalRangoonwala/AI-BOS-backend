package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

func New(output io.Writer, level string) *slog.Logger {
	options := &slog.HandlerOptions{
		Level:       parseLevel(level),
		ReplaceAttr: redactSensitiveAttributes,
	}
	return slog.New(&contextHandler{next: slog.NewJSONHandler(output, options)})
}

type contextHandler struct {
	next slog.Handler
}

func (h *contextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *contextHandler) Handle(ctx context.Context, record slog.Record) error {
	if tc, ok := observability.TraceFromContext(ctx); ok {
		hasTrace := false
		hasSpan := false
		record.Attrs(func(a slog.Attr) bool {
			if a.Key == "trace_id" {
				hasTrace = true
			}
			if a.Key == "span_id" {
				hasSpan = true
			}
			return !hasTrace || !hasSpan
		})
		if !hasTrace && tc.TraceID != "" {
			record.AddAttrs(slog.String("trace_id", tc.TraceID))
		}
		if !hasSpan && tc.SpanID != "" {
			record.AddAttrs(slog.String("span_id", tc.SpanID))
		}
	}
	return h.next.Handle(ctx, record)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &contextHandler{next: h.next.WithAttrs(attrs)}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{next: h.next.WithGroup(name)}
}

func parseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func redactSensitiveAttributes(_ []string, attribute slog.Attr) slog.Attr {
	key := strings.ToLower(attribute.Key)
	for _, sensitive := range []string{"authorization", "cookie", "password", "secret", "token", "credential"} {
		if strings.Contains(key, sensitive) {
			attribute.Value = slog.StringValue("[REDACTED]")
			break
		}
	}
	return attribute
}
