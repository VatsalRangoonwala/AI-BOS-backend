package assistant

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// SSEBroker writes formatted Server-Sent Events and records them for idempotent replay.
type SSEBroker struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	requestID string
	mu        sync.Mutex
	seq       int
	recorded  []SSEEvent
}

func NewSSEBroker(w http.ResponseWriter, requestID string) *SSEBroker {
	var flusher http.Flusher
	if f, ok := w.(http.Flusher); ok {
		flusher = f
	}
	return &SSEBroker{
		w:         w,
		flusher:   flusher,
		requestID: requestID,
	}
}

func (b *SSEBroker) Send(event SSEEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.seq++
	if event.ID == "" {
		if b.requestID != "" {
			event.ID = fmt.Sprintf("%s:%d", b.requestID, b.seq)
		} else {
			event.ID = fmt.Sprintf("evt:%d", b.seq)
		}
	}
	b.recorded = append(b.recorded, event)

	if b.w == nil {
		return nil
	}

	payload, err := json.Marshal(event.Data)
	if err != nil {
		return fmt.Errorf("marshal sse event %s: %w", event.Type, err)
	}
	if _, err := fmt.Fprintf(b.w, "id: %s\nevent: %s\ndata: %s\n\n", event.ID, event.Type, payload); err != nil {
		return fmt.Errorf("write sse event %s: %w", event.Type, err)
	}
	if b.flusher != nil {
		b.flusher.Flush()
	} else {
		_ = http.NewResponseController(b.w).Flush()
	}
	return nil
}

func (b *SSEBroker) Recorded() []SSEEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]SSEEvent, len(b.recorded))
	copy(cp, b.recorded)
	return cp
}

// RecordingSink collects SSE events in memory for tests or idempotency recording.
type RecordingSink struct {
	mu     sync.Mutex
	Events []SSEEvent
}

func (s *RecordingSink) Send(event SSEEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Events = append(s.Events, event)
	return nil
}

func PrepareSSEHeaders(w http.ResponseWriter, streamTimeout time.Duration) {
	if streamTimeout > 0 {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(streamTimeout + 5*time.Second))
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).Flush()
}
