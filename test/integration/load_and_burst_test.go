//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
)

func TestConcurrentAPILatencyAndOutboxBurst(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	regRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        fmt.Sprintf("burst_%s@example.com", suffix),
		"password":     "BurstTestPass!123",
		"fullName":     "Burst Owner",
		"businessName": "Burst Warehouse",
	})
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register = %d: %s", regRec.Code, regRec.Body.String())
	}
	var regAuth authResponseEnvelope
	_ = json.Unmarshal(regRec.Body.Bytes(), &regAuth)
	token := regAuth.Data.AccessToken

	meRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", token, nil)
	var meResp meResponseEnvelope
	_ = json.Unmarshal(meRec.Body.Bytes(), &meResp)
	bizID := meResp.Data.Memberships[0].BusinessID

	// Upgrade test workspace subscription to premium so burst can issue >25 invoices without hitting free-plan cap
	if _, err := db.RawPool().Exec(ctx, `
		UPDATE subscriptions s
		SET plan_id = p.id, plan_key = p.plan_key
		FROM plans p
		WHERE s.business_id = $1 AND p.plan_key = 'premium'
	`, bizID); err != nil {
		t.Fatalf("upgrade test workspace to premium: %v", err)
	}

	custRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/customers", token, map[string]any{
		"name":  "Burst Wholesale Buyer",
		"email": fmt.Sprintf("buyer_%s@example.com", suffix),
	})
	if custRec.Code != http.StatusCreated {
		t.Fatalf("create burst customer = %d: %s", custRec.Code, custRec.Body.String())
	}
	var custEnv customerEnvelope
	_ = json.Unmarshal(custRec.Body.Bytes(), &custEnv)

	prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/products", token, map[string]any{
		"name":           "Burst SKU",
		"sku":            "BURST-" + suffix,
		"salePriceMinor": 10000,
		"initialStock":   5000,
	})
	if prodRec.Code != http.StatusCreated {
		t.Fatalf("create burst product = %d: %s", prodRec.Code, prodRec.Body.String())
	}
	var prodEnv productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prodEnv)

	const burstInvoices = 30
	const readWorkers = 20
	const readsPerWorker = 8

	reg := observability.NewRegistry()
	outboxStore := outbox.NewPostgresStore(db.RawPool())
	invRepo := invoices.NewRepository(db.RawPool())
	notifSvc := notifications.NewService(
		notifications.NewRepository(db.RawPool()),
		notifications.NewProviderBundle(config.NotificationConfig{HTTPTimeout: 2 * time.Second}, true),
	)
	worker := outbox.NewWorker(
		outboxStore,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		outbox.WithBatchSize(25),
		outbox.WithMetrics(reg),
		outbox.WithTracer(observability.NewW3CTracer()),
	)
	notifSvc.RegisterOutboxHandlers(worker)
	worker.Register("invoice.issued", func(ctx context.Context, ev outbox.Event) error {
		_, err := invRepo.EnsureInvoicePDFFile(ctx, ev.BusinessID, ev.AggregateID)
		if errors.Is(err, invoices.ErrInvoiceNotFound) {
			return nil
		}
		return err
	})

	workerCtx, stopWorker := context.WithCancel(ctx)
	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		worker.Run(workerCtx, 50*time.Millisecond)
	}()

	var (
		writeErrs  atomic.Int64
		readErrs   atomic.Int64
		sampleOnce sync.Once
		sampleMsg  string
		mu         sync.Mutex
		latencies  = make([]time.Duration, 0, readWorkers*readsPerWorker)
	)

	var wg sync.WaitGroup
	// Concurrent write burst: create + issue 30 invoices (emitting 30 invoice.issued outbox events)
	for i := range burstInvoices {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			draft := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/invoices", token, map[string]any{
				"customerId": custEnv.Data.ID,
				"items":      []map[string]any{{"productId": prodEnv.Data.ID, "quantity": 1}},
			}, map[string]string{
				"Idempotency-Key": fmt.Sprintf("burst-draft-%s-%d", suffix, idx),
			})
			if draft.Code != http.StatusCreated {
				sampleOnce.Do(func() { sampleMsg = fmt.Sprintf("draft status=%d body=%s", draft.Code, draft.Body.String()) })
				writeErrs.Add(1)
				return
			}
			var inv invoiceEnvelope
			if err := json.Unmarshal(draft.Body.Bytes(), &inv); err != nil {
				writeErrs.Add(1)
				return
			}
			issue := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/invoices/"+inv.Data.ID+"/issue", token, nil, map[string]string{
				"If-Match":        `"1"`,
				"Idempotency-Key": fmt.Sprintf("burst-issue-%s-%d", suffix, idx),
			})
			if issue.Code != http.StatusOK {
				sampleOnce.Do(func() { sampleMsg = fmt.Sprintf("issue status=%d body=%s", issue.Code, issue.Body.String()) })
				writeErrs.Add(1)
			}
		}(i)
	}

	// Concurrent normal API reads running simultaneously during the outbox burst
	readPaths := []string{
		"/api/v1/businesses/" + bizID + "/dashboard/summary",
		"/api/v1/businesses/" + bizID + "/customers",
		"/api/v1/businesses/" + bizID + "/products",
		"/api/v1/businesses/" + bizID + "/invoices",
	}
	for w := range readWorkers {
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			for r := range readsPerWorker {
				path := readPaths[(workerIdx+r)%len(readPaths)]
				started := time.Now()
				rec := doRequest(t, handler, http.MethodGet, path, token, nil)
				elapsed := time.Since(started)
				if rec.Code != http.StatusOK {
					sampleOnce.Do(func() { sampleMsg = fmt.Sprintf("read %s status=%d body=%s", path, rec.Code, rec.Body.String()) })
					readErrs.Add(1)
					continue
				}
				mu.Lock()
				latencies = append(latencies, elapsed)
				mu.Unlock()
			}
		}(w)
	}

	wg.Wait()

	// Wait for outbox worker to finish draining the burst for this business
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var remaining int
		if err := db.RawPool().QueryRow(ctx, `
			SELECT COUNT(*) FROM outbox_events WHERE business_id = $1 AND status IN ('pending', 'processing')
		`, bizID).Scan(&remaining); err == nil && remaining == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	stopWorker()
	workerWG.Wait()

	if writeErrs.Load() != 0 || readErrs.Load() != 0 {
		t.Fatalf("burst errors: writeErrs=%d readErrs=%d sample=%s", writeErrs.Load(), readErrs.Load(), sampleMsg)
	}

	var processedPDFs, deadLetters int
	if err := db.RawPool().QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE event_type = 'invoice.issued' AND status = 'processed'),
			COUNT(*) FILTER (WHERE status = 'dead_letter')
		FROM outbox_events
		WHERE business_id = $1
	`, bizID).Scan(&processedPDFs, &deadLetters); err != nil {
		t.Fatalf("query burst outbox results: %v", err)
	}
	if processedPDFs != burstInvoices || deadLetters != 0 {
		t.Fatalf("processedPDFs=%d (want %d), deadLetters=%d", processedPDFs, burstInvoices, deadLetters)
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	p99 := latencies[(len(latencies)*99)/100]
	t.Logf("concurrent API read latency under -race during %d-invoice outbox burst (%d reads): p50=%s p95=%s p99=%s",
		burstInvoices, len(latencies), p50, p95, p99)

	// Under -race detector overhead, enforce bounded sanity while logging exact latencies;
	// strict 300ms p95 production target is enforced by k6 against compiled bin/api.
	if p95 > 2*time.Second {
		t.Fatalf("unexpectedly high read latency p95=%s under concurrency", p95)
	}
}
