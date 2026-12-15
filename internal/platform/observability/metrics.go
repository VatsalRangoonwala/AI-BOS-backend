package observability

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var defaultDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.3, 0.5, 1.0, 2.5, 5.0, 10.0,
}

// PoolStats describes database connection pool utilization at scrape time.
type PoolStats struct {
	TotalConns    int32
	AcquiredConns int32
	IdleConns     int32
	MaxConns      int32
}

// InFlightObserver tracks active concurrent HTTP requests.
type InFlightObserver interface {
	IncHTTPInFlight()
	DecHTTPInFlight()
}

type metricLabels [3]string

type histogramSeries struct {
	buckets []uint64
	count   uint64
	sum     float64
}

// Registry implements concurrency-safe Prometheus v0.0.4 metrics collection.
type Registry struct {
	startedAt time.Time
	inFlight  atomic.Int64

	mu             sync.RWMutex
	httpRequests   map[metricLabels]uint64
	httpDurations  map[metricLabels]*histogramSeries
	depChecks      map[metricLabels]uint64
	depDurations   map[metricLabels]*histogramSeries
	depUp          map[string]float64
	outboxEvents   map[metricLabels]uint64
	outboxDuration map[string]*histogramSeries
	maintRuns      map[metricLabels]uint64
	maintDurations map[string]*histogramSeries
	cleanupDeleted map[string]uint64

	outboxPending      int64
	outboxProcessing   int64
	outboxDeadLetter   int64
	outboxOldestAgeSec float64
	poolStatsFn        func() PoolStats
}

// NewRegistry creates an initialized Prometheus metrics registry.
func NewRegistry() *Registry {
	return &Registry{
		startedAt:      time.Now().UTC(),
		httpRequests:   make(map[metricLabels]uint64),
		httpDurations:  make(map[metricLabels]*histogramSeries),
		depChecks:      make(map[metricLabels]uint64),
		depDurations:   make(map[metricLabels]*histogramSeries),
		depUp:          make(map[string]float64),
		outboxEvents:   make(map[metricLabels]uint64),
		outboxDuration: make(map[string]*histogramSeries),
		maintRuns:      make(map[metricLabels]uint64),
		maintDurations: make(map[string]*histogramSeries),
		cleanupDeleted: make(map[string]uint64),
	}
}

// RegisterPoolStats registers a callback to sample database pool utilization during /metrics scrapes.
func (r *Registry) RegisterPoolStats(fn func() PoolStats) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.poolStatsFn = fn
}

// IncHTTPInFlight increments the active HTTP request gauge.
func (r *Registry) IncHTTPInFlight() {
	r.inFlight.Add(1)
}

// DecHTTPInFlight decrements the active HTTP request gauge.
func (r *Registry) DecHTTPInFlight() {
	r.inFlight.Add(-1)
}

// ObserveHTTPRequest records HTTP request count and duration histogram observations.
func (r *Registry) ObserveHTTPRequest(_ context.Context, method, route string, status int, duration time.Duration) {
	statusStr := strconv.Itoa(status)
	sec := duration.Seconds()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.httpRequests[metricLabels{method, route, statusStr}]++
	observeHistLocked(r.httpDurations, metricLabels{method, route, ""}, sec)
}

// ObserveDependencyCheck records dependency readiness probe counts, latency, and up state.
func (r *Registry) ObserveDependencyCheck(_ context.Context, dependency string, healthy bool, duration time.Duration) {
	healthyStr := "false"
	upVal := 0.0
	if healthy {
		healthyStr = "true"
		upVal = 1.0
	}
	sec := duration.Seconds()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.depChecks[metricLabels{dependency, healthyStr, ""}]++
	r.depUp[dependency] = upVal
	observeHistLocked(r.depDurations, metricLabels{dependency, "", ""}, sec)
}

// ObserveOutboxEvent records an outbox event processing attempt and duration.
func (r *Registry) ObserveOutboxEvent(eventType, outcome string, duration time.Duration) {
	sec := duration.Seconds()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.outboxEvents[metricLabels{eventType, outcome, ""}]++
	observeHistStringLocked(r.outboxDuration, eventType, sec)
}

// SetOutboxQueueStats updates current outbox backlog gauges.
func (r *Registry) SetOutboxQueueStats(pending, processing, deadLetter int64, oldestPendingAgeSeconds float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outboxPending = pending
	r.outboxProcessing = processing
	r.outboxDeadLetter = deadLetter
	if oldestPendingAgeSeconds < 0 {
		oldestPendingAgeSeconds = 0
	}
	r.outboxOldestAgeSec = oldestPendingAgeSeconds
}

// ObserveMaintenanceJob records periodic worker job runs and durations.
func (r *Registry) ObserveMaintenanceJob(job, outcome string, duration time.Duration) {
	sec := duration.Seconds()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.maintRuns[metricLabels{job, outcome, ""}]++
	observeHistStringLocked(r.maintDurations, job, sec)
}

// AddCleanupDeleted increments deleted/expired row totals per cleanup target.
func (r *Registry) AddCleanupDeleted(target string, count int64) {
	if count <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupDeleted[target] += uint64(count)
}

// HTTPHandler returns an http.Handler serving Prometheus v0.0.4 text exposition format.
func (r *Registry) HTTPHandler(serviceName string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body := r.Render(serviceName)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})
}

// Render formats all registered metrics in Prometheus exposition text format.
func (r *Registry) Render(serviceName string) string {
	var b strings.Builder

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	r.mu.RLock()
	inFlight := r.inFlight.Load()
	uptime := time.Since(r.startedAt).Seconds()
	poolFn := r.poolStatsFn

	writeHeader(&b, "aibos_process_uptime_seconds", "gauge", "Process uptime in seconds.")
	fmt.Fprintf(&b, "aibos_process_uptime_seconds{service=%q} %.6f\n", escapeLabelValue(serviceName), uptime)

	writeHeader(&b, "aibos_go_goroutines", "gauge", "Number of active goroutines.")
	fmt.Fprintf(&b, "aibos_go_goroutines{service=%q} %d\n", escapeLabelValue(serviceName), runtime.NumGoroutine())

	writeHeader(&b, "aibos_go_memstats_heap_alloc_bytes", "gauge", "Allocated heap bytes.")
	fmt.Fprintf(&b, "aibos_go_memstats_heap_alloc_bytes{service=%q} %d\n", escapeLabelValue(serviceName), mem.HeapAlloc)

	writeHeader(&b, "aibos_http_requests_in_flight", "gauge", "Number of HTTP requests currently in flight.")
	fmt.Fprintf(&b, "aibos_http_requests_in_flight %d\n", inFlight)

	if len(r.httpRequests) > 0 {
		writeHeader(&b, "aibos_http_requests_total", "counter", "Total number of completed HTTP requests.")
		for _, k := range sortedMetricKeys(r.httpRequests) {
			fmt.Fprintf(&b, "aibos_http_requests_total{method=%q,route=%q,status=%q} %d\n",
				escapeLabelValue(k[0]), escapeLabelValue(k[1]), escapeLabelValue(k[2]), r.httpRequests[k])
		}
	}

	if len(r.httpDurations) > 0 {
		writeHeader(&b, "aibos_http_request_duration_seconds", "histogram", "HTTP request latency in seconds.")
		for _, k := range sortedHistKeys(r.httpDurations) {
			renderHistogram(&b, "aibos_http_request_duration_seconds",
				fmt.Sprintf("method=%q,route=%q", escapeLabelValue(k[0]), escapeLabelValue(k[1])),
				r.httpDurations[k])
		}
	}

	if len(r.depChecks) > 0 {
		writeHeader(&b, "aibos_dependency_checks_total", "counter", "Total number of dependency readiness checks.")
		for _, k := range sortedMetricKeys(r.depChecks) {
			fmt.Fprintf(&b, "aibos_dependency_checks_total{dependency=%q,healthy=%q} %d\n",
				escapeLabelValue(k[0]), escapeLabelValue(k[1]), r.depChecks[k])
		}
	}

	if len(r.depUp) > 0 {
		writeHeader(&b, "aibos_dependency_up", "gauge", "Latest dependency health status (1=up, 0=down).")
		depNames := make([]string, 0, len(r.depUp))
		for name := range r.depUp {
			depNames = append(depNames, name)
		}
		sort.Strings(depNames)
		for _, name := range depNames {
			fmt.Fprintf(&b, "aibos_dependency_up{dependency=%q} %.0f\n", escapeLabelValue(name), r.depUp[name])
		}
	}

	if len(r.depDurations) > 0 {
		writeHeader(&b, "aibos_dependency_check_duration_seconds", "histogram", "Dependency health check duration in seconds.")
		for _, k := range sortedHistKeys(r.depDurations) {
			renderHistogram(&b, "aibos_dependency_check_duration_seconds",
				fmt.Sprintf("dependency=%q", escapeLabelValue(k[0])),
				r.depDurations[k])
		}
	}

	if len(r.outboxEvents) > 0 {
		writeHeader(&b, "aibos_outbox_events_total", "counter", "Total outbox events processed by outcome.")
		for _, k := range sortedMetricKeys(r.outboxEvents) {
			fmt.Fprintf(&b, "aibos_outbox_events_total{event_type=%q,outcome=%q} %d\n",
				escapeLabelValue(k[0]), escapeLabelValue(k[1]), r.outboxEvents[k])
		}
	}

	if len(r.outboxDuration) > 0 {
		writeHeader(&b, "aibos_outbox_event_duration_seconds", "histogram", "Outbox event handler execution duration in seconds.")
		keys := make([]string, 0, len(r.outboxDuration))
		for k := range r.outboxDuration {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			renderHistogram(&b, "aibos_outbox_event_duration_seconds",
				fmt.Sprintf("event_type=%q", escapeLabelValue(k)),
				r.outboxDuration[k])
		}
	}

	writeHeader(&b, "aibos_outbox_pending_events", "gauge", "Current pending outbox events.")
	fmt.Fprintf(&b, "aibos_outbox_pending_events %d\n", r.outboxPending)
	writeHeader(&b, "aibos_outbox_processing_events", "gauge", "Current in-flight processing outbox events.")
	fmt.Fprintf(&b, "aibos_outbox_processing_events %d\n", r.outboxProcessing)
	writeHeader(&b, "aibos_outbox_dead_letter_events", "gauge", "Current dead-letter outbox events.")
	fmt.Fprintf(&b, "aibos_outbox_dead_letter_events %d\n", r.outboxDeadLetter)
	writeHeader(&b, "aibos_outbox_oldest_pending_age_seconds", "gauge", "Age in seconds of the oldest pending outbox event.")
	fmt.Fprintf(&b, "aibos_outbox_oldest_pending_age_seconds %.3f\n", r.outboxOldestAgeSec)

	if len(r.maintRuns) > 0 {
		writeHeader(&b, "aibos_worker_maintenance_runs_total", "counter", "Total periodic worker maintenance job runs.")
		for _, k := range sortedMetricKeys(r.maintRuns) {
			fmt.Fprintf(&b, "aibos_worker_maintenance_runs_total{job=%q,outcome=%q} %d\n",
				escapeLabelValue(k[0]), escapeLabelValue(k[1]), r.maintRuns[k])
		}
	}

	if len(r.maintDurations) > 0 {
		writeHeader(&b, "aibos_worker_maintenance_duration_seconds", "histogram", "Worker maintenance job execution duration in seconds.")
		keys := make([]string, 0, len(r.maintDurations))
		for k := range r.maintDurations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			renderHistogram(&b, "aibos_worker_maintenance_duration_seconds",
				fmt.Sprintf("job=%q", escapeLabelValue(k)),
				r.maintDurations[k])
		}
	}

	if len(r.cleanupDeleted) > 0 {
		writeHeader(&b, "aibos_worker_cleanup_rows_deleted_total", "counter", "Total expired or stale records cleaned by target.")
		keys := make([]string, 0, len(r.cleanupDeleted))
		for k := range r.cleanupDeleted {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "aibos_worker_cleanup_rows_deleted_total{target=%q} %d\n", escapeLabelValue(k), r.cleanupDeleted[k])
		}
	}
	r.mu.RUnlock()

	if poolFn != nil {
		ps := poolFn()
		writeHeader(&b, "aibos_db_pool_total_conns", "gauge", "Total PostgreSQL pool connections.")
		fmt.Fprintf(&b, "aibos_db_pool_total_conns %d\n", ps.TotalConns)
		writeHeader(&b, "aibos_db_pool_acquired_conns", "gauge", "Currently acquired PostgreSQL pool connections.")
		fmt.Fprintf(&b, "aibos_db_pool_acquired_conns %d\n", ps.AcquiredConns)
		writeHeader(&b, "aibos_db_pool_idle_conns", "gauge", "Currently idle PostgreSQL pool connections.")
		fmt.Fprintf(&b, "aibos_db_pool_idle_conns %d\n", ps.IdleConns)
		writeHeader(&b, "aibos_db_pool_max_conns", "gauge", "Configured maximum PostgreSQL pool connections.")
		fmt.Fprintf(&b, "aibos_db_pool_max_conns %d\n", ps.MaxConns)
	}

	return b.String()
}

func observeHistLocked(m map[metricLabels]*histogramSeries, key metricLabels, value float64) {
	s, ok := m[key]
	if !ok {
		s = &histogramSeries{buckets: make([]uint64, len(defaultDurationBuckets))}
		m[key] = s
	}
	addToSeries(s, value)
}

func observeHistStringLocked(m map[string]*histogramSeries, key string, value float64) {
	s, ok := m[key]
	if !ok {
		s = &histogramSeries{buckets: make([]uint64, len(defaultDurationBuckets))}
		m[key] = s
	}
	addToSeries(s, value)
}

func addToSeries(s *histogramSeries, value float64) {
	if value < 0 {
		value = 0
	}
	s.count++
	s.sum += value
	for idx, bound := range defaultDurationBuckets {
		if value <= bound {
			s.buckets[idx]++
		}
	}
}

func renderHistogram(b *strings.Builder, name, labelSet string, s *histogramSeries) {
	prefix := ""
	if labelSet != "" {
		prefix = labelSet + ","
	}
	for idx, bound := range defaultDurationBuckets {
		fmt.Fprintf(b, "%s_bucket{%sle=%q} %d\n", name, prefix, strconv.FormatFloat(bound, 'g', -1, 64), s.buckets[idx])
	}
	fmt.Fprintf(b, "%s_bucket{%sle=\"+Inf\"} %d\n", name, prefix, s.count)
	if labelSet != "" {
		fmt.Fprintf(b, "%s_sum{%s} %.6f\n", name, labelSet, s.sum)
		fmt.Fprintf(b, "%s_count{%s} %d\n", name, labelSet, s.count)
	} else {
		fmt.Fprintf(b, "%s_sum %.6f\n", name, s.sum)
		fmt.Fprintf(b, "%s_count %d\n", name, s.count)
	}
}

func writeHeader(b *strings.Builder, name, metricType, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s %s\n", name, metricType)
}

func escapeLabelValue(v string) string {
	v = strings.ReplaceAll(v, "\\", "\\\\")
	v = strings.ReplaceAll(v, "\n", "\\n")
	v = strings.ReplaceAll(v, "\"", "\\\"")
	return v
}

func sortedMetricKeys(m map[metricLabels]uint64) []metricLabels {
	keys := make([]metricLabels, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		if keys[i][1] != keys[j][1] {
			return keys[i][1] < keys[j][1]
		}
		return keys[i][2] < keys[j][2]
	})
	return keys
}

func sortedHistKeys(m map[metricLabels]*histogramSeries) []metricLabels {
	keys := make([]metricLabels, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		if keys[i][1] != keys[j][1] {
			return keys[i][1] < keys[j][1]
		}
		return keys[i][2] < keys[j][2]
	})
	return keys
}
