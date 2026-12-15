package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/go-chi/chi/v5"
)

type fakeChecker func(context.Context) error

func (check fakeChecker) Check(ctx context.Context) error {
	return check(ctx)
}

func TestHealthEndpoint(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	requestID := response.Header().Get(requestIDHeader)
	if requestID == "" {
		t.Fatal("response did not include X-Request-Id")
	}
	var body struct {
		Data healthData   `json:"data"`
		Meta responseMeta `json:"meta"`
	}
	decodeResponse(t, response, &body)
	if body.Data.Status != "ok" || body.Meta.RequestID != requestID {
		t.Fatalf("body = %+v, request ID = %q", body, requestID)
	}
}

func TestReadinessEndpoint(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	var body struct {
		Data readinessData `json:"data"`
	}
	decodeResponse(t, response, &body)
	if body.Data.Status != "ready" || body.Data.Dependencies.Postgres != "ok" || body.Data.Dependencies.Redis != "ok" {
		t.Fatalf("body = %+v", body)
	}
}

func TestReadinessEndpointReportsDependencyFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		postgresErr error
		redisErr    error
		postgres    string
		redis       string
	}{
		{name: "PostgreSQL failure", postgresErr: errors.New("database offline"), postgres: "unavailable", redis: "ok"},
		{name: "Redis failure", redisErr: errors.New("cache offline"), postgres: "ok", redis: "unavailable"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			response := httptest.NewRecorder()
			testServer(test.postgresErr, test.redisErr).Handler().ServeHTTP(response, request)

			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", response.Code)
			}
			var body errorResponse
			decodeResponse(t, response, &body)
			if body.Error.Code != "dependency_unavailable" {
				t.Fatalf("error code = %q", body.Error.Code)
			}
			details, ok := body.Error.Details.(map[string]any)
			if !ok {
				t.Fatalf("details type = %T", body.Error.Details)
			}
			dependencies, ok := details["dependencies"].(map[string]any)
			if !ok {
				t.Fatalf("dependencies type = %T", details["dependencies"])
			}
			if dependencies["postgres"] != test.postgres || dependencies["redis"] != test.redis {
				t.Fatalf("dependencies = %v, want postgres=%s redis=%s", dependencies, test.postgres, test.redis)
			}
			if body.Error.Message == "database offline" || body.Error.Message == "cache offline" {
				t.Fatal("response exposed an internal dependency error")
			}
		})
	}
}

func TestRequestIDMiddlewarePreservesValidID(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set(requestIDHeader, "client-request_123")
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if got := response.Header().Get(requestIDHeader); got != "client-request_123" {
		t.Fatalf("X-Request-Id = %q, want client-request_123", got)
	}
}

func TestRequestIDMiddlewareReplacesInvalidID(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set(requestIDHeader, "invalid request id")
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if got := response.Header().Get(requestIDHeader); got == "invalid request id" || !validRequestID(got) {
		t.Fatalf("X-Request-Id = %q, want a generated valid ID", got)
	}
}

func TestBodyLimitRejectsKnownOversizedRequest(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodPost, "/healthz", io.NopCloser(&fixedReader{remaining: 2048}))
	request.ContentLength = 2048
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
	var body errorResponse
	decodeResponse(t, response, &body)
	if body.Error.Code != "payload_too_large" {
		t.Fatalf("error code = %q, want payload_too_large", body.Error.Code)
	}
}

func TestCORSMiddlewareAllowsConfiguredOrigin(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodOptions, "/healthz", nil)
	request.Header.Set("Origin", "http://localhost:3000")
	request.Header.Set("Access-Control-Request-Method", http.MethodGet)
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
}

func TestCORSMiddlewareAllowsCSRFHeader(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest(http.MethodOptions, "/api/v1/me", nil)
	request.Header.Set("Origin", "http://localhost:3000")
	request.Header.Set("Access-Control-Request-Method", http.MethodPatch)
	request.Header.Set("Access-Control-Request-Headers", "Content-Type, "+CSRFHeaderName)
	response := httptest.NewRecorder()
	testServer(nil, nil).Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK && response.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", response.Code)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
}

func TestMetricsEndpointAndTraceparentMiddleware(t *testing.T) {
	t.Parallel()

	reg := observability.NewRegistry()
	tracer := observability.NewW3CTracer()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	srv := New(Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024,
	}, logger, Dependencies{
		Postgres:     fakeChecker(func(context.Context) error { return nil }),
		Redis:        fakeChecker(func(context.Context) error { return nil }),
		Metrics:      reg.HTTPHandler("api"),
		MetricsToken: "scrape-secret-123",
	}, observability.Hooks{
		Metrics: reg,
		Tracer:  tracer,
	})

	incomingTrace := "4bf92f3577b34da6a3ce929d0e0e4736"
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthReq.Header.Set("traceparent", "00-"+incomingTrace+"-00f067aa0ba902b7-01")
	healthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d", healthRec.Code)
	}
	if tp := healthRec.Header().Get("traceparent"); !strings.HasPrefix(tp, "00-"+incomingTrace+"-") {
		t.Fatalf("traceparent header = %q, expected trace ID %s", tp, incomingTrace)
	}

	// Unauthenticated /metrics rejected when token is configured
	unauthReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /metrics status = %d, want 401", unauthRec.Code)
	}

	// Authenticated /metrics returns Prometheus text metrics including observed /healthz request
	authReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	authReq.Header.Set("Authorization", "Bearer scrape-secret-123")
	authRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("auth /metrics status = %d, want 200", authRec.Code)
	}
	body := authRec.Body.String()
	if !strings.Contains(body, `aibos_http_requests_total{method="GET",route="/healthz",status="200"} 1`) {
		t.Fatalf("expected /healthz request metric in:\n%s", body)
	}
}

func TestCSRFMiddlewareForCookieAuthenticatedRequests(t *testing.T) {
	t.Parallel()

	jwtSecret := []byte("httpserver-csrf-test-secret-32-bytes!!")
	token, err := security.GenerateAccessToken("user-1", "alice@example.com", jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("generate jwt: %v", err)
	}

	router := chi.NewRouter()
	router.Use(Authenticate(jwtSecret))
	router.Use(RequireAuth)
	router.Use(RequireCSRFForCookies)
	router.Get("/item", func(w http.ResponseWriter, r *http.Request) {
		src, _ := authctx.AuthSourceFromContext(r.Context())
		writeSuccess(w, r, http.StatusOK, map[string]string{"source": string(src)})
	})
	router.Post("/item", func(w http.ResponseWriter, r *http.Request) {
		src, _ := authctx.AuthSourceFromContext(r.Context())
		writeSuccess(w, r, http.StatusOK, map[string]string{"source": string(src)})
	})

	csrfVal := "valid-csrf-token-value-123456"

	// 1. Cookie GET does not require CSRF header
	reqGet := httptest.NewRequest(http.MethodGet, "/item", nil)
	reqGet.AddCookie(&http.Cookie{Name: AccessCookieName, Value: token})
	recGet := httptest.NewRecorder()
	router.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("cookie GET status = %d, want 200", recGet.Code)
	}

	// 2. Cookie POST without CSRF header fails 403 csrf_invalid
	reqNoHeader := httptest.NewRequest(http.MethodPost, "/item", nil)
	reqNoHeader.AddCookie(&http.Cookie{Name: AccessCookieName, Value: token})
	reqNoHeader.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrfVal})
	recNoHeader := httptest.NewRecorder()
	router.ServeHTTP(recNoHeader, reqNoHeader)
	if recNoHeader.Code != http.StatusForbidden {
		t.Fatalf("cookie POST without header status = %d, want 403", recNoHeader.Code)
	}
	var errResp errorResponse
	decodeResponse(t, recNoHeader, &errResp)
	if errResp.Error.Code != "csrf_invalid" {
		t.Fatalf("error code = %q, want csrf_invalid", errResp.Error.Code)
	}

	// 3. Cookie POST with mismatched CSRF header fails 403
	reqMismatch := httptest.NewRequest(http.MethodPost, "/item", nil)
	reqMismatch.AddCookie(&http.Cookie{Name: AccessCookieName, Value: token})
	reqMismatch.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrfVal})
	reqMismatch.Header.Set(CSRFHeaderName, "wrong-csrf-token-value-123456")
	recMismatch := httptest.NewRecorder()
	router.ServeHTTP(recMismatch, reqMismatch)
	if recMismatch.Code != http.StatusForbidden {
		t.Fatalf("cookie POST mismatched header status = %d, want 403", recMismatch.Code)
	}

	// 4. Cookie POST with matching CSRF cookie and header succeeds
	reqMatch := httptest.NewRequest(http.MethodPost, "/item", nil)
	reqMatch.AddCookie(&http.Cookie{Name: AccessCookieName, Value: token})
	reqMatch.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrfVal})
	reqMatch.Header.Set(CSRFHeaderName, csrfVal)
	recMatch := httptest.NewRecorder()
	router.ServeHTTP(recMatch, reqMatch)
	if recMatch.Code != http.StatusOK {
		t.Fatalf("cookie POST matching CSRF status = %d, want 200; body=%s", recMatch.Code, recMatch.Body.String())
	}

	// 5. Bearer POST bypasses CSRF even when cookies are attached
	reqBearer := httptest.NewRequest(http.MethodPost, "/item", nil)
	reqBearer.Header.Set("Authorization", "Bearer "+token)
	reqBearer.AddCookie(&http.Cookie{Name: AccessCookieName, Value: token})
	recBearer := httptest.NewRecorder()
	router.ServeHTTP(recBearer, reqBearer)
	if recBearer.Code != http.StatusOK {
		t.Fatalf("bearer POST status = %d, want 200", recBearer.Code)
	}
}

func TestServerGracefullyDrainsActiveRequest(t *testing.T) {
	serverConnection, clientConnection := net.Pipe()
	listener := newSingleConnectionListener(serverConnection)
	defer func() {
		if err := clientConnection.Close(); err != nil {
			t.Errorf("close client connection: %v", err)
		}
	}()

	server := testServer(nil, nil)
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	server.httpServer.Handler = http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		close(requestStarted)
		<-releaseRequest
		response.WriteHeader(http.StatusNoContent)
	})

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(ctx, listener) }()

	requestDone := make(chan error, 1)
	go func() {
		if _, requestErr := fmt.Fprint(clientConnection, "GET / HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n"); requestErr != nil {
			requestDone <- requestErr
			return
		}
		response, requestErr := http.ReadResponse(bufio.NewReader(clientConnection), &http.Request{Method: http.MethodGet})
		if requestErr == nil {
			_ = response.Body.Close()
		}
		requestDone <- requestErr
	}()

	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach server")
	}

	cancel()
	select {
	case err := <-serveDone:
		t.Fatalf("Serve() returned before active request drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRequest)
	if err := <-requestDone; err != nil {
		t.Fatalf("active request error = %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve() did not return after active request completed")
	}
}

type singleConnectionListener struct {
	connection net.Conn
	closed     chan struct{}
	acceptOnce sync.Once
	closeOnce  sync.Once
}

type fixedReader struct {
	remaining int
}

func (reader *fixedReader) Read(buffer []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	count := min(len(buffer), reader.remaining)
	for index := range count {
		buffer[index] = 'x'
	}
	reader.remaining -= count
	return count, nil
}

func newSingleConnectionListener(connection net.Conn) *singleConnectionListener {
	return &singleConnectionListener{connection: connection, closed: make(chan struct{})}
}

func (listener *singleConnectionListener) Accept() (net.Conn, error) {
	var connection net.Conn
	listener.acceptOnce.Do(func() { connection = listener.connection })
	if connection != nil {
		return connection, nil
	}
	<-listener.closed
	return nil, net.ErrClosed
}

func (listener *singleConnectionListener) Close() error {
	listener.closeOnce.Do(func() { close(listener.closed) })
	return nil
}

func (listener *singleConnectionListener) Addr() net.Addr {
	return listener.connection.LocalAddr()
}

func testServer(postgresErr, redisErr error) *Server {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return New(Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024,
	}, logger, Dependencies{
		Postgres: fakeChecker(func(context.Context) error { return postgresErr }),
		Redis:    fakeChecker(func(context.Context) error { return redisErr }),
	}, observability.NoopHooks())
}

func decodeResponse(t *testing.T, response *httptest.ResponseRecorder, destination any) {
	t.Helper()
	if err := json.NewDecoder(response.Body).Decode(destination); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}
