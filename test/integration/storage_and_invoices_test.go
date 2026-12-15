//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/identity"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/ratelimit"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/storage"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
)

type s3StoredObject struct {
	contentType string
	data        []byte
}

func TestS3ObjectStorageInvoicePDFEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		mu       sync.RWMutex
		objects  = make(map[string]s3StoredObject)
		putCount int
		getCount int
	)

	s3Mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "Credential=test-b2-key/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(body)
			if r.Header.Get("x-amz-content-sha256") != hex.EncodeToString(sum[:]) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			objects[r.URL.Path] = s3StoredObject{
				contentType: r.Header.Get("Content-Type"),
				data:        body,
			}
			putCount++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			q := r.URL.Query()
			if q.Get("X-Amz-Algorithm") != "" {
				if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
					q.Get("X-Amz-Signature") == "" ||
					!strings.HasPrefix(q.Get("X-Amz-Credential"), "test-b2-key/") {
					w.WriteHeader(http.StatusForbidden)
					return
				}
			} else if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
				w.WriteHeader(http.StatusForbidden)
				return
			}

			mu.RLock()
			obj, ok := objects[r.URL.Path]
			mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			mu.Lock()
			getCount++
			mu.Unlock()

			if disp := q.Get("response-content-disposition"); disp != "" {
				w.Header().Set("Content-Disposition", disp)
			}
			if obj.contentType != "" {
				w.Header().Set("Content-Type", obj.contentType)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(obj.data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Mock.Close()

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

	s3Store, err := storage.New(config.StorageConfig{
		Provider:    "s3",
		Endpoint:    s3Mock.URL,
		Region:      "eu-central-003",
		Bucket:      "aibos-integration-bucket",
		AccessKey:   "test-b2-key",
		SecretKey:   "test-b2-secret",
		HTTPTimeout: 5 * time.Second,
		PresignTTL:  15 * time.Minute,
	}, s3Mock.Client())
	if err != nil {
		t.Fatalf("storage.New error: %v", err)
	}
	if !s3Store.Enabled() {
		t.Fatal("expected S3Store to be enabled")
	}

	jwtSecret := []byte("storage-integration-jwt-secret-32-bytes!")
	auditRepo := audit.NewRepository(db.RawPool())
	rateLimiter := ratelimit.New(cache.RawClient())
	subRepo := subscriptions.NewRepository(db.RawPool())
	subService := subscriptions.NewService(subRepo, config.RazorpayConfig{HTTPTimeout: 2 * time.Second}, config.AIConfig{MonthlyActionLimit: 25}, true)

	custSvc := customers.NewService(customers.NewRepository(db.RawPool()), auditRepo)
	catSvc := catalog.NewService(catalog.NewRepository(db.RawPool()), auditRepo)
	invRepo := invoices.NewRepository(db.RawPool(), subService)
	invRepo.SetObjectStore(s3Store)
	invSvc := invoices.NewService(invRepo)
	invSvc.SetObjectStore(s3Store, 15*time.Minute)

	bizRepo := businesses.NewRepository(db.RawPool())
	bizSvc := businesses.NewService(bizRepo, auditRepo, subService)
	bizHandler := businesses.NewHandler(bizSvc, businesses.SubRouters{
		Customers: customers.NewHandler(custSvc).Routes(),
		Products:  catalog.NewHandler(catSvc).ProductRoutes(),
		Invoices:  invoices.NewHandler(invSvc).Routes(),
	})

	idSvc := identity.NewService(identity.NewRepository(db.RawPool()), bizRepo, auditRepo, jwtSecret, 15*time.Minute, 24*time.Hour)
	idHandler := identity.NewHandler(idSvc, bizSvc, rateLimiter, false)

	srv := httpserver.New(httpserver.Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    10 * time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024 * 1024,
		JWTSecret:         jwtSecret,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), httpserver.Dependencies{
		Postgres:   db,
		Redis:      cache,
		Identity:   idHandler.Routes(jwtSecret),
		Businesses: bizHandler.Routes(jwtSecret),
		MeRouter:   idHandler.MeRoutes(),
	}, observability.NoopHooks())
	handler := srv.Handler()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        fmt.Sprintf("s3_alice_%s@example.com", suffix),
		"password":     "StoragePass!123",
		"fullName":     "Alice Storage",
		"businessName": "Alice Storage Co",
	})
	if aliceReg.Code != http.StatusCreated {
		t.Fatalf("alice register = %d: %s", aliceReg.Code, aliceReg.Body.String())
	}
	var aliceAuth authResponseEnvelope
	_ = json.Unmarshal(aliceReg.Body.Bytes(), &aliceAuth)
	aliceToken := aliceAuth.Data.AccessToken

	aliceMe := doRequest(t, handler, http.MethodGet, "/api/v1/me", aliceToken, nil)
	var aliceMeResp meResponseEnvelope
	_ = json.Unmarshal(aliceMe.Body.Bytes(), &aliceMeResp)
	aliceBizID := aliceMeResp.Data.Memberships[0].BusinessID

	bobReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        fmt.Sprintf("s3_bob_%s@example.com", suffix),
		"password":     "StoragePass!123",
		"fullName":     "Bob Storage",
		"businessName": "Bob Storage Co",
	})
	var bobAuth authResponseEnvelope
	_ = json.Unmarshal(bobReg.Body.Bytes(), &bobAuth)
	bobToken := bobAuth.Data.AccessToken

	custRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name": "S3 Buyer",
	})
	var custEnv customerEnvelope
	_ = json.Unmarshal(custRec.Body.Bytes(), &custEnv)

	prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "Laser Printer",
		"sku":            "PRT-" + suffix,
		"salePriceMinor": 250000,
		"initialStock":   10,
	})
	var prodEnv productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prodEnv)

	draftRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": custEnv.Data.ID,
		"items":      []map[string]any{{"productId": prodEnv.Data.ID, "quantity": 1}},
	})
	if draftRec.Code != http.StatusCreated {
		t.Fatalf("create draft invoice = %d: %s", draftRec.Code, draftRec.Body.String())
	}
	var invEnv invoiceEnvelope
	_ = json.Unmarshal(draftRec.Body.Bytes(), &invEnv)
	invoiceID := invEnv.Data.ID

	issueRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+invoiceID+"/issue", aliceToken, nil)
	if issueRec.Code != http.StatusOK {
		t.Fatalf("issue invoice = %d: %s", issueRec.Code, issueRec.Body.String())
	}

	// Process invoice.issued outbox event -> uploads PDF to S3 mock and registers signed file in PostgreSQL
	w := outbox.NewWorker(outbox.NewPostgresStore(db.RawPool()), slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.Register("invoice.issued", func(ctx context.Context, ev outbox.Event) error {
		_, err := invRepo.EnsureInvoicePDFFile(ctx, ev.BusinessID, ev.AggregateID)
		if errors.Is(err, invoices.ErrInvoiceNotFound) {
			return nil
		}
		return err
	})
	for range 10 {
		processed, procErr := w.ProcessOnce(ctx)
		if procErr != nil {
			t.Fatalf("worker ProcessOnce: %v", procErr)
		}
		if processed == 0 {
			break
		}
	}

	mu.RLock()
	puts := putCount
	mu.RUnlock()
	if puts < 1 {
		t.Fatalf("expected >=1 S3 PUT upload from invoice.issued outbox handler, got %d", puts)
	}

	// Verify ?format=url returns signed download URL and downloading it yields exact PDF matching DB checksum
	urlRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+invoiceID+"/pdf?format=url", aliceToken, nil)
	if urlRec.Code != http.StatusOK {
		t.Fatalf("GET pdf?format=url = %d: %s", urlRec.Code, urlRec.Body.String())
	}
	var urlEnv struct {
		Data invoices.PDFURLResult `json:"data"`
	}
	if err := json.Unmarshal(urlRec.Body.Bytes(), &urlEnv); err != nil {
		t.Fatalf("decode pdf url response: %v", err)
	}
	if urlEnv.Data.URL == "" || urlEnv.Data.FileID == "" || !strings.HasPrefix(urlEnv.Data.ObjectKey, "businesses/"+aliceBizID+"/invoices/"+invoiceID+"/") {
		t.Fatalf("unexpected pdf url payload: %+v", urlEnv.Data)
	}

	var dbVisibility, dbStatus, dbChecksum string
	var dbSize int64
	if err := db.RawPool().QueryRow(ctx, `
		SELECT visibility, lifecycle_status, checksum_sha256, size_bytes
		FROM files
		WHERE id = $1 AND business_id = $2
	`, urlEnv.Data.FileID, aliceBizID).Scan(&dbVisibility, &dbStatus, &dbChecksum, &dbSize); err != nil {
		t.Fatalf("query files metadata: %v", err)
	}
	if dbVisibility != "signed" || dbStatus != "ready" || dbSize <= 0 {
		t.Fatalf("unexpected files row: visibility=%q status=%q size=%d", dbVisibility, dbStatus, dbSize)
	}

	dlResp, err := s3Mock.Client().Get(urlEnv.Data.URL)
	if err != nil {
		t.Fatalf("GET presigned S3 URL: %v", err)
	}
	defer func() { _ = dlResp.Body.Close() }()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("presigned S3 download status = %d", dlResp.StatusCode)
	}
	pdfBytes, _ := io.ReadAll(dlResp.Body)
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-1.4")) {
		t.Fatalf("downloaded object is not PDF: %q", string(pdfBytes[:min(len(pdfBytes), 16)]))
	}
	dlSum := sha256.Sum256(pdfBytes)
	if hex.EncodeToString(dlSum[:]) != dbChecksum {
		t.Fatalf("downloaded checksum %s != files.checksum_sha256 %s", hex.EncodeToString(dlSum[:]), dbChecksum)
	}

	// Verify direct binary download uses stored object from S3Store.GetObject
	binRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+invoiceID+"/pdf", aliceToken, nil)
	if binRec.Code != http.StatusOK || !bytes.Equal(binRec.Body.Bytes(), pdfBytes) {
		t.Fatalf("direct pdf binary download mismatch: code=%d len=%d", binRec.Code, binRec.Body.Len())
	}
	mu.RLock()
	gets := getCount
	mu.RUnlock()
	if gets < 2 {
		t.Fatalf("expected >=2 S3 GETs (presigned download + API proxy), got %d", gets)
	}

	// Verify POST /share link returns signed URL
	shareRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+invoiceID+"/share", aliceToken, map[string]string{
		"channel": "link",
	})
	if shareRec.Code != http.StatusOK {
		t.Fatalf("POST share = %d: %s", shareRec.Code, shareRec.Body.String())
	}
	var shareEnv invoiceShareEnvelope
	_ = json.Unmarshal(shareRec.Body.Bytes(), &shareEnv)
	if !strings.Contains(shareEnv.Data.ShareURL, "X-Amz-Signature=") {
		t.Fatalf("expected signed shareUrl, got %q", shareEnv.Data.ShareURL)
	}

	// Cross-tenant access to Alice's signed PDF URL must fail 403
	bobURLRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+invoiceID+"/pdf?format=url", bobToken, nil)
	if bobURLRec.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant pdf?format=url status = %d, want 403", bobURLRec.Code)
	}
}
