//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

type openAPISpec struct {
	OpenAPI string `yaml:"openapi"`
	Info    struct {
		Title   string `yaml:"title"`
		Version string `yaml:"version"`
	} `yaml:"info"`
	Paths      map[string]map[string]yaml.Node `yaml:"paths"`
	Components struct {
		Schemas map[string]yaml.Node `yaml:"schemas"`
	} `yaml:"components"`
}

type openAPIOperation struct {
	OperationID string         `yaml:"operationId"`
	Summary     string         `yaml:"summary"`
	Responses   map[string]any `yaml:"responses"`
}

func loadOpenAPISpec(t *testing.T) openAPISpec {
	t.Helper()
	specPath := filepath.Join("..", "..", "api", "openapi.yaml")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read %s: %v", specPath, err)
	}
	var spec openAPISpec
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse %s: %v", specPath, err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.1") {
		t.Fatalf("openapi version = %q, want 3.1.x", spec.OpenAPI)
	}
	return spec
}

func normalizeChiPath(raw string) string {
	cleaned := strings.ReplaceAll(raw, "/*", "")
	if len(cleaned) > 1 {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

func TestOpenAPIRouteAndSchemaParity(t *testing.T) {
	spec := loadOpenAPISpec(t)

	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	chiRoutes, ok := handler.(chi.Routes)
	if !ok {
		t.Fatalf("expected chi.Routes handler, got %T", handler)
	}

	registered := make(map[string]struct{})
	err := chi.Walk(chiRoutes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodOptions || method == http.MethodHead {
			return nil
		}
		key := strings.ToUpper(method) + " " + normalizeChiPath(route)
		registered[key] = struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk error: %v", err)
	}

	documented := make(map[string]struct{})
	for path, methods := range spec.Paths {
		for method, opNode := range methods {
			m := strings.ToUpper(method)
			switch m {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			default:
				continue
			}
			var op openAPIOperation
			if err := opNode.Decode(&op); err != nil {
				t.Errorf("decode OpenAPI operation %s %s: %v", m, path, err)
				continue
			}
			if op.OperationID == "" || op.Summary == "" {
				t.Errorf("OpenAPI operation %s %s missing operationId or summary", m, path)
			}
			has2xx := false
			for code := range op.Responses {
				if strings.HasPrefix(code, "2") {
					has2xx = true
					break
				}
			}
			if !has2xx {
				t.Errorf("OpenAPI operation %s %s missing 2xx response", m, path)
			}
			documented[m+" "+normalizeChiPath(path)] = struct{}{}
		}
	}

	var missingInRouter []string
	for k := range documented {
		if _, exists := registered[k]; !exists {
			missingInRouter = append(missingInRouter, k)
		}
	}
	var undocumented []string
	for k := range registered {
		if _, exists := documented[k]; !exists {
			undocumented = append(undocumented, k)
		}
	}
	sort.Strings(missingInRouter)
	sort.Strings(undocumented)

	if len(missingInRouter) > 0 {
		t.Errorf("routes documented in api/openapi.yaml but missing in router:\n  %s", strings.Join(missingInRouter, "\n  "))
	}
	if len(undocumented) > 0 {
		t.Errorf("routes registered in router but undocumented in api/openapi.yaml:\n  %s", strings.Join(undocumented, "\n  "))
	}
}

func TestOpenAPIEnvelopeErrorAndSchemaContract(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("contract_alice_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("contract_bob_%s@example.com", suffix)

	assertSuccessEnvelope := func(t *testing.T, rec *httptest.ResponseRecorder, wantCode int, clientReqID string) map[string]any {
		t.Helper()
		if rec.Code != wantCode {
			t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantCode, rec.Body.String())
		}
		reqIDHeader := rec.Header().Get("X-Request-Id")
		if reqIDHeader == "" {
			t.Fatalf("missing X-Request-Id header")
		}
		if clientReqID != "" && reqIDHeader != clientReqID {
			t.Fatalf("X-Request-Id = %q, want %q", reqIDHeader, clientReqID)
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode JSON envelope: %v; body=%s", err, rec.Body.String())
		}
		if len(env) != 2 {
			t.Fatalf("expected top-level keys [data, meta], got %v", env)
		}
		meta, ok := env["meta"].(map[string]any)
		if !ok || meta["requestId"] != reqIDHeader {
			t.Fatalf("unexpected meta envelope: %v (header=%q)", env["meta"], reqIDHeader)
		}
		data, ok := env["data"].(map[string]any)
		if !ok {
			return nil
		}
		return data
	}

	assertErrorEnvelope := func(t *testing.T, rec *httptest.ResponseRecorder, wantCode int, wantErrCode string) map[string]any {
		t.Helper()
		if rec.Code != wantCode {
			t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantCode, rec.Body.String())
		}
		reqIDHeader := rec.Header().Get("X-Request-Id")
		if reqIDHeader == "" {
			t.Fatalf("missing X-Request-Id header on error")
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode error envelope: %v; body=%s", err, rec.Body.String())
		}
		if len(env) != 1 {
			t.Fatalf("expected single top-level key [error], got %v", env)
		}
		errObj, ok := env["error"].(map[string]any)
		if !ok {
			t.Fatalf("expected error object, got %T", env["error"])
		}
		if errObj["code"] != wantErrCode || errObj["requestId"] != reqIDHeader || errObj["message"] == "" {
			t.Fatalf("unexpected error object: %+v (header=%q)", errObj, reqIDHeader)
		}
		return errObj
	}

	// 1. Operational endpoints (/healthz, /readyz, /metrics) + request ID preservation
	reqHealth := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqHealth.Header.Set("X-Request-Id", "contract-req-01")
	recHealth := httptest.NewRecorder()
	handler.ServeHTTP(recHealth, reqHealth)
	healthData := assertSuccessEnvelope(t, recHealth, http.StatusOK, "contract-req-01")
	if healthData["status"] != "ok" {
		t.Fatalf("unexpected /healthz data: %+v", healthData)
	}

	recReady := doRequest(t, handler, http.MethodGet, "/readyz", "", nil)
	readyData := assertSuccessEnvelope(t, recReady, http.StatusOK, "")
	if readyData["status"] != "ready" {
		t.Fatalf("unexpected /readyz data: %+v", readyData)
	}

	recMetrics := doRequest(t, handler, http.MethodGet, "/metrics", "", nil)
	if recMetrics.Code != http.StatusOK || !strings.Contains(recMetrics.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("unexpected /metrics response: code=%d ct=%q", recMetrics.Code, recMetrics.Header().Get("Content-Type"))
	}

	// 2. 503 Dependency Unavailable contract on /readyz
	degradedSrv := httpserver.New(httpserver.Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), httpserver.Dependencies{
		Postgres: contractFailingChecker(func(context.Context) error { return errors.New("postgres down") }),
		Redis:    contractFailingChecker(func(context.Context) error { return nil }),
	}, observability.NoopHooks())
	rec503 := httptest.NewRecorder()
	degradedSrv.Handler().ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assertErrorEnvelope(t, rec503, http.StatusServiceUnavailable, "dependency_unavailable")

	// 3. Register Alice & Bob -> verify email -> login -> validate AuthResponse contract
	regAlice := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"email":        aliceEmail,
		"password":     "ContractPass!123",
		"fullName":     "Contract Alice",
		"businessName": "Contract Store A",
	})
	aliceRegData := assertSuccessEnvelope(t, regAlice, http.StatusCreated, "")
	if aliceRegData["verificationRequired"] != true {
		t.Fatalf("expected verificationRequired=true on register, got %+v", aliceRegData)
	}
	aliceVerifyRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/verify-email", "", map[string]any{
		"token": capturedAuthEmails.LatestVerificationToken(aliceEmail),
	})
	assertSuccessEnvelope(t, aliceVerifyRec, http.StatusOK, "")

	loginAlice := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"email":    aliceEmail,
		"password": "ContractPass!123",
	})
	aliceAuthData := assertSuccessEnvelope(t, loginAlice, http.StatusOK, "")
	aliceToken, _ := aliceAuthData["accessToken"].(string)
	if aliceToken == "" || aliceAuthData["tokenType"] != "Bearer" {
		t.Fatalf("unexpected AuthTokensData: %+v", aliceAuthData)
	}

	bobAuth, _ := registerVerifyAndLogin(t, handler, bobEmail, "ContractPass!123", "Contract Bob", "Contract Store B")
	bobToken := bobAuth.Data.AccessToken

	meAlice := doRequest(t, handler, http.MethodGet, "/api/v1/me", aliceToken, nil)
	meData := assertSuccessEnvelope(t, meAlice, http.StatusOK, "")
	memberships := meData["memberships"].([]any)
	aliceBizID := memberships[0].(map[string]any)["businessId"].(string)

	meBob := doRequest(t, handler, http.MethodGet, "/api/v1/me", bobToken, nil)
	bobMeData := assertSuccessEnvelope(t, meBob, http.StatusOK, "")
	bobBizID := bobMeData["memberships"].([]any)[0].(map[string]any)["businessId"].(string)

	// 4. Error code matrix: 400, 401, 403 cross-tenant, 404, 405, 409, 413, 422
	badJSONReq := httptest.NewRequest(http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", strings.NewReader("{bad-json"))
	badJSONReq.Header.Set("Authorization", "Bearer "+aliceToken)
	badJSONReq.Header.Set("Content-Type", "application/json")
	badJSONRec := httptest.NewRecorder()
	handler.ServeHTTP(badJSONRec, badJSONReq)
	assertErrorEnvelope(t, badJSONRec, http.StatusBadRequest, "invalid_request")

	unauthRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/customers", "", nil)
	assertErrorEnvelope(t, unauthRec, http.StatusUnauthorized, "unauthorized")

	crossTenantRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bobBizID+"/customers", aliceToken, nil)
	assertErrorEnvelope(t, crossTenantRec, http.StatusForbidden, "forbidden")

	notFoundRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/customers/00000000-0000-0000-0000-000000000000", aliceToken, nil)
	assertErrorEnvelope(t, notFoundRec, http.StatusNotFound, "not_found")

	unknownRouteRec := doRequest(t, handler, http.MethodGet, "/api/v1/nonexistent-contract-route", aliceToken, nil)
	assertErrorEnvelope(t, unknownRouteRec, http.StatusNotFound, "not_found")

	methodNotAllowedRec := doRequest(t, handler, http.MethodPut, "/healthz", "", nil)
	assertErrorEnvelope(t, methodNotAllowedRec, http.StatusMethodNotAllowed, "method_not_allowed")

	dupRegisterRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"email":    aliceEmail,
		"password": "ContractPass!123",
		"fullName": "Duplicate Alice",
	})
	assertErrorEnvelope(t, dupRegisterRec, http.StatusConflict, "user_already_exists")

	oversizedBody := bytes.Repeat([]byte("a"), 2*1024*1024)
	oversizedReq := httptest.NewRequest(http.MethodPost, "/api/v1/contact", bytes.NewReader(oversizedBody))
	oversizedReq.Header.Set("Content-Type", "application/json")
	oversizedRec := httptest.NewRecorder()
	handler.ServeHTTP(oversizedRec, oversizedReq)
	assertErrorEnvelope(t, oversizedRec, http.StatusRequestEntityTooLarge, "payload_too_large")

	validationRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name": "",
	})
	valErrObj := assertErrorEnvelope(t, validationRec, http.StatusUnprocessableEntity, "validation_failed")
	if _, hasFieldErrors := valErrObj["fieldErrors"].(map[string]any); !hasFieldErrors {
		t.Fatalf("expected fieldErrors on 422 validation error, got %+v", valErrObj)
	}

	// 5. Public plans & tenant dashboard summary envelope verification
	plansRec := doRequest(t, handler, http.MethodGet, "/api/v1/plans", "", nil)
	plansData := assertSuccessEnvelope(t, plansRec, http.StatusOK, "")
	if plansList, ok := plansData["plans"].([]any); !ok || len(plansList) < 3 {
		t.Fatalf("unexpected plans response data: %+v", plansData)
	}

	dashRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/summary", aliceToken, nil)
	dashData := assertSuccessEnvelope(t, dashRec, http.StatusOK, "")
	for _, key := range []string{"businessId", "currency", "grossSalesMinor", "totalOrders", "totalInvoices", "totalCustomers", "revenueTrend"} {
		if _, exists := dashData[key]; !exists {
			t.Fatalf("dashboard/summary missing required key %q in %+v", key, dashData)
		}
	}
}

type contractFailingChecker func(context.Context) error

func (f contractFailingChecker) Check(ctx context.Context) error {
	if f == nil {
		return nil
	}
	return f(ctx)
}
