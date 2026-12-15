package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

type traceContextKey struct{}

// TraceContext holds W3C traceparent correlation identifiers for requests and background jobs.
type TraceContext struct {
	TraceID string
	SpanID  string
	Sampled bool
}

var fallbackIDSeq atomic.Uint64

// W3CTracer creates W3C Trace Context trace/span IDs and preserves incoming trace IDs.
type W3CTracer struct{}

// NewW3CTracer creates a Tracer propagating W3C traceparent identifiers in context.
func NewW3CTracer() W3CTracer {
	return W3CTracer{}
}

// Start creates a child span in ctx, preserving an existing trace ID or generating a new 128-bit trace ID.
func (W3CTracer) Start(ctx context.Context, _ string) (context.Context, Span) {
	tc, ok := TraceFromContext(ctx)
	traceID := tc.TraceID
	sampled := true
	if ok {
		sampled = tc.Sampled
	}
	if !isValidTraceID(traceID) {
		traceID = newRandomHex(16)
	}
	spanID := newRandomHex(8)
	nextTC := TraceContext{
		TraceID: traceID,
		SpanID:  spanID,
		Sampled: sampled,
	}
	return context.WithValue(ctx, traceContextKey{}, nextTC), &w3cSpan{startedAt: time.Now()}
}

type w3cSpan struct {
	startedAt time.Time
	hasError  atomic.Bool
}

func (s *w3cSpan) RecordError(err error) {
	if err != nil {
		s.hasError.Store(true)
	}
}

func (s *w3cSpan) End() {}

// WithIncomingTraceparent parses a W3C traceparent header and attaches its trace ID to ctx when valid.
func WithIncomingTraceparent(ctx context.Context, header string) context.Context {
	tc, ok := ParseTraceparent(header)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, traceContextKey{}, tc)
}

// TraceFromContext extracts W3C TraceContext from ctx.
func TraceFromContext(ctx context.Context) (TraceContext, bool) {
	if ctx == nil {
		return TraceContext{}, false
	}
	tc, ok := ctx.Value(traceContextKey{}).(TraceContext)
	return tc, ok
}

// TraceIDFromContext returns the active 32-hex trace ID if present.
func TraceIDFromContext(ctx context.Context) string {
	tc, ok := TraceFromContext(ctx)
	if !ok {
		return ""
	}
	return tc.TraceID
}

// SpanIDFromContext returns the active 16-hex span ID if present.
func SpanIDFromContext(ctx context.Context) string {
	tc, ok := TraceFromContext(ctx)
	if !ok {
		return ""
	}
	return tc.SpanID
}

// TraceparentFromContext formats the active trace/span as a W3C traceparent header value.
func TraceparentFromContext(ctx context.Context) string {
	tc, ok := TraceFromContext(ctx)
	if !ok || !isValidTraceID(tc.TraceID) || !isValidSpanID(tc.SpanID) {
		return ""
	}
	flags := "00"
	if tc.Sampled {
		flags = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", tc.TraceID, tc.SpanID, flags)
}

// ParseTraceparent parses a W3C traceparent header (`00-<32hex>-<16hex>-<2hex>`).
func ParseTraceparent(raw string) (TraceContext, bool) {
	parts := strings.Split(strings.TrimSpace(strings.ToLower(raw)), "-")
	if len(parts) != 4 {
		return TraceContext{}, false
	}
	version, traceID, spanID, flags := parts[0], parts[1], parts[2], parts[3]
	if version != "00" || !isValidTraceID(traceID) || !isValidSpanID(spanID) || !isLowerHex(flags, 2) {
		return TraceContext{}, false
	}
	return TraceContext{
		TraceID: traceID,
		SpanID:  spanID,
		Sampled: flags == "01",
	}, true
}

func isValidTraceID(id string) bool {
	return isLowerHex(id, 32) && id != strings.Repeat("0", 32)
}

func isValidSpanID(id string) bool {
	return isLowerHex(id, 16) && id != strings.Repeat("0", 16)
}

func isLowerHex(s string, expectedLen int) bool {
	if len(s) != expectedLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func newRandomHex(byteLen int) string {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err == nil {
		// Ensure non-zero W3C trace/span identifier.
		buf[byteLen-1] |= 1
		return hex.EncodeToString(buf)
	}
	seq := fallbackIDSeq.Add(1)
	if byteLen == 16 {
		return fmt.Sprintf("%016x%016x", time.Now().UnixNano(), seq)
	}
	return fmt.Sprintf("%016x", seq)
}
