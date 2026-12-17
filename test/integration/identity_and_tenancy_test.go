//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/assistant"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/identity"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/observability"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/postgres"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/ratelimit"
	redisstore "github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/redis"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/support"
)

type integrationEmailCapture struct {
	mu           sync.Mutex
	verifyTokens map[string]string
	resetTokens  map[string]string
}

func newIntegrationEmailCapture() *integrationEmailCapture {
	return &integrationEmailCapture{
		verifyTokens: make(map[string]string),
		resetTokens:  make(map[string]string),
	}
}

func (c *integrationEmailCapture) SendVerificationEmail(_ context.Context, toEmail, _, verifyURL string) error {
	parsed, _ := url.Parse(verifyURL)
	c.mu.Lock()
	c.verifyTokens[strings.ToLower(strings.TrimSpace(toEmail))] = parsed.Query().Get("token")
	c.mu.Unlock()
	return nil
}

func (c *integrationEmailCapture) SendPasswordResetEmail(_ context.Context, toEmail, _, resetURL string) error {
	parsed, _ := url.Parse(resetURL)
	c.mu.Lock()
	c.resetTokens[strings.ToLower(strings.TrimSpace(toEmail))] = parsed.Query().Get("token")
	c.mu.Unlock()
	return nil
}

func (c *integrationEmailCapture) LatestVerificationToken(email string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.verifyTokens[strings.ToLower(strings.TrimSpace(email))]
}

var capturedAuthEmails = newIntegrationEmailCapture()

func registerVerifyAndLogin(t *testing.T, handler http.Handler, email, password, fullName, businessName string) (authResponseEnvelope, []*http.Cookie) {
	t.Helper()
	payload := map[string]string{
		"email":    email,
		"password": password,
		"fullName": fullName,
	}
	if businessName != "" {
		payload["businessName"] = businessName
	}
	regRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", payload)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register %s = %d; body = %s", email, regRec.Code, regRec.Body.String())
	}
	token := capturedAuthEmails.LatestVerificationToken(email)
	if token == "" {
		t.Fatalf("missing captured verification token for %s", email)
	}
	verifyRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/verify-email", "", map[string]string{
		"token": token,
	})
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("verify-email %s = %d; body = %s", email, verifyRec.Code, verifyRec.Body.String())
	}
	loginRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"email":    email,
		"password": password,
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login %s = %d; body = %s", email, loginRec.Code, loginRec.Body.String())
	}
	var env authResponseEnvelope
	if err := json.Unmarshal(loginRec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal login %s: %v", email, err)
	}
	return env, loginRec.Result().Cookies()
}

type testAssistantQuotaAdapter struct {
	sub *subscriptions.Service
}

func (a testAssistantQuotaAdapter) ResolveQuota(ctx context.Context, businessID string) assistant.PlanQuota {
	planKey, limit, capMicros := a.sub.ResolveAIQuota(ctx, businessID)
	return assistant.PlanQuota{
		PlanKey:       planKey,
		ActionLimit:   limit,
		CostCapMicros: capMicros,
	}
}

func setupTestApp(t *testing.T) (http.Handler, *postgres.Client, *redisstore.Client, []byte) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dbURL := environmentOrDefault("TEST_DATABASE_URL", "postgres://aibos:aibos_local@localhost:5433/aibos?sslmode=disable")
	database, err := postgres.Open(ctx, postgres.Config{
		URL:             dbURL,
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

	redisURL := environmentOrDefault("TEST_REDIS_URL", "redis://localhost:6380/0")
	cache, err := redisstore.Open(redisstore.Config{
		URL:           redisURL,
		DialTimeout:   3 * time.Second,
		ReadTimeout:   3 * time.Second,
		WriteTimeout:  3 * time.Second,
		HealthTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("open Redis client: %v", err)
	}

	jwtSecret := []byte("test-suite-jwt-secret-key-at-least-32-chars-long")
	auditRepo := audit.NewRepository(database.RawPool())
	rateLimiter := ratelimit.New(cache.RawClient())

	subRepo := subscriptions.NewRepository(database.RawPool())
	subService := subscriptions.NewService(subRepo, config.RazorpayConfig{
		WebhookSecret:     "whsec_integration_test_secret",
		HTTPTimeout:       2 * time.Second,
		ReconcileInterval: time.Minute,
	}, config.AIConfig{
		MonthlyActionLimit:    25,
		ProMonthlyActionLimit: 200,
		PremiumMonthlyLimit:   1000,
	}, true)
	subHandler := subscriptions.NewHandler(subService)

	customerRepo := customers.NewRepository(database.RawPool())
	customerService := customers.NewService(customerRepo, auditRepo)
	customerHandler := customers.NewHandler(customerService)

	catalogRepo := catalog.NewRepository(database.RawPool())
	catalogService := catalog.NewService(catalogRepo, auditRepo)
	catalogHandler := catalog.NewHandler(catalogService)

	orderRepo := orders.NewRepository(database.RawPool())
	orderService := orders.NewService(orderRepo)
	orderHandler := orders.NewHandler(orderService)

	invoiceRepo := invoices.NewRepository(database.RawPool(), subService)
	invoiceService := invoices.NewService(invoiceRepo)
	invoiceHandler := invoices.NewHandler(invoiceService)

	paymentRepo := payments.NewRepository(database.RawPool(), subService)
	paymentService := payments.NewService(paymentRepo)
	paymentHandler := payments.NewHandler(paymentService)

	analyticsCache := analytics.NewRedisCache(cache.RawClient(), 15*time.Second)
	analyticsRepo := analytics.NewRepository(database.RawPool())
	analyticsService := analytics.NewService(analyticsRepo, analyticsCache)
	analyticsHandler := analytics.NewHandler(analyticsService)

	notifRepo := notifications.NewRepository(database.RawPool())
	notifProviders := notifications.NewProviderBundle(config.NotificationConfig{HTTPTimeout: 2 * time.Second}, true)
	notifService := notifications.NewService(notifRepo, notifProviders, subService)
	notifHandler := notifications.NewHandler(notifService)

	bizRepo := businesses.NewRepository(database.RawPool())
	bizService := businesses.NewService(bizRepo, auditRepo, subService)

	assistantRepo := assistant.NewRepository(database.RawPool())
	assistantService := assistant.NewService(assistantRepo, assistant.DomainDependencies{
		Businesses:    bizService,
		Customers:     customerService,
		Catalog:       catalogService,
		Orders:        orderService,
		Invoices:      invoiceService,
		Payments:      paymentService,
		Analytics:     analyticsService,
		Notifications: notifService,
	}, config.AIConfig{
		Provider:                "gemini",
		GeminiModel:             "gemini-2.5-flash",
		OpenAIModel:             "gpt-4.1-mini",
		RequestTimeout:          5 * time.Second,
		StreamTimeout:           30 * time.Second,
		MaxToolLoops:            6,
		ConfirmationTTL:         15 * time.Minute,
		MonthlyActionLimit:      25,
		ProMonthlyActionLimit:   200,
		PremiumMonthlyLimit:     1000,
		CircuitBreakerThreshold: 5,
		CircuitBreakerCooldown:  60 * time.Second,
		RateLimitPerMinute:      20,
	}, true, cache.RawClient(), assistant.ServiceOptions{
		QuotaResolver:        testAssistantQuotaAdapter{sub: subService},
		RateLimiter:          rateLimiter,
		AnalyticsInvalidator: analyticsCache,
	})
	assistantHandler := assistant.NewHandler(assistantService)

	supportRepo := support.NewRepository(database.RawPool())
	supportService := support.NewService(supportRepo)
	supportHandler := support.NewHandler(supportService, rateLimiter)

	bizHandler := businesses.NewHandler(bizService, businesses.SubRouters{
		Customers:               customerHandler.Routes(),
		Products:                catalogHandler.ProductRoutes(),
		Inventory:               catalogHandler.InventoryRoutes(),
		Orders:                  orderHandler.Routes(),
		Invoices:                invoiceHandler.Routes(),
		Payments:                paymentHandler.Routes(),
		PaymentReminders:        paymentHandler.ReminderRoutes(),
		Dashboard:               analyticsHandler.Routes(),
		Notifications:           notifHandler.NotificationRoutes(),
		NotificationPreferences: notifHandler.PreferenceRoutes(),
		NotificationDeliveries:  notifHandler.DeliveryRoutes(),
		OutboxEvents:            notifHandler.OutboxRoutes(),
		Conversations:           assistantHandler.ConversationRoutes(),
		Assistant:               assistantHandler.AssistantRoutes(),
		Subscription:            subHandler.TenantRoutes(),
		SupportTickets:          supportHandler.TicketRoutes(),
		AnalyticsInvalidator:    analyticsCache,
	})

	userRepo := identity.NewRepository(database.RawPool())
	identityService := identity.NewService(
		userRepo,
		bizRepo,
		auditRepo,
		jwtSecret,
		15*time.Minute,
		7*24*time.Hour,
		identity.ServiceOptions{
			EmailSender: capturedAuthEmails,
			FrontendURL: "http://localhost:3000",
		},
	)
	identityHandler := identity.NewHandler(identityService, bizService, rateLimiter, false)

	metricsReg := observability.NewRegistry()
	server := httpserver.New(httpserver.Config{
		Addr:              "127.0.0.1:0",
		FrontendOrigins:   []string{"http://localhost:3000"},
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       time.Second,
		RequestTimeout:    10 * time.Second,
		StreamTimeout:     30 * time.Second,
		ShutdownTimeout:   time.Second,
		MaxBodyBytes:      1024 * 1024,
		Production:        false,
		JWTSecret:         jwtSecret,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)), httpserver.Dependencies{
		Postgres:   database,
		Redis:      cache,
		Metrics:    metricsReg.HTTPHandler("api"),
		Identity:   identityHandler.Routes(jwtSecret),
		Businesses: bizHandler.Routes(jwtSecret),
		Plans:      subHandler.PublicPlanRoutes(),
		Webhooks:   subHandler.WebhookRoutes(),
		Contact:    supportHandler.ContactRoutes(),
		Me:         http.HandlerFunc(identityHandler.GetMe),
		MeRouter:   identityHandler.MeRoutes(),
	}, observability.Hooks{
		Metrics: metricsReg,
		Tracer:  observability.NewW3CTracer(),
	})

	return server.Handler(), database, cache, jwtSecret
}

var testIPCounter uint64

func doRequest(t *testing.T, handler http.Handler, method, path string, token string, body any) *httptest.ResponseRecorder {
	t.Helper()

	var reqBody io.Reader
	if body != nil {
		jsonBytes, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reqBody = bytes.NewReader(jsonBytes)
	}

	req := httptest.NewRequest(method, path, reqBody)
	n := atomic.AddUint64(&testIPCounter, 1)
	req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", n%250+1)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

type authResponseEnvelope struct {
	Data identity.AuthTokens `json:"data"`
}

type registerResponseEnvelope struct {
	Data identity.RegisterResult `json:"data"`
}

type businessResponseEnvelope struct {
	Data businesses.Business `json:"data"`
}

type meResponseEnvelope struct {
	Data struct {
		User        identity.User                    `json:"user"`
		Memberships []businesses.UserBusinessSummary `json:"memberships"`
	} `json:"data"`
}

func TestIdentityAndTenancyLifecycle(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	uniqueSuffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("alice_%s@example.com", uniqueSuffix)
	bobEmail := fmt.Sprintf("bob_%s@example.com", uniqueSuffix)
	carolEmail := fmt.Sprintf("carol_%s@example.com", uniqueSuffix)

	// 1. User A (Alice) Registration + Email Verification Enforcement
	t.Run("Register Alice as unverified, block unverified login/workspace, and verify email", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
			"email":        aliceEmail,
			"password":     "SuperPassword123!",
			"fullName":     "Alice Baker",
			"businessName": "Alice's Artisan Bakery",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("register status = %d, want 201; body = %s", rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if (c.Name == httpserver.AccessCookieName || c.Name == httpserver.RefreshCookieName) && c.Value != "" {
				t.Fatalf("register issued session cookie for unverified user: %+v", c)
			}
		}

		var regResp registerResponseEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil {
			t.Fatalf("unmarshal register response: %v", err)
		}
		if !regResp.Data.VerificationRequired || regResp.Data.User == nil {
			t.Fatalf("expected verificationRequired=true and user, got %+v", regResp.Data)
		}
		if regResp.Data.User.Email != aliceEmail || regResp.Data.User.Status != "unverified" || regResp.Data.User.VerifiedAt != nil {
			t.Fatalf("unexpected registered user: %+v", regResp.Data.User)
		}
		if regResp.Data.User.FullName != "Alice Baker" {
			t.Fatalf("user fullName = %q, want Alice Baker", regResp.Data.User.FullName)
		}

		// Login must be blocked with 403 email_not_verified before email verification
		blockedLogin := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"email":    aliceEmail,
			"password": "SuperPassword123!",
		})
		if blockedLogin.Code != http.StatusForbidden || !strings.Contains(blockedLogin.Body.String(), "email_not_verified") {
			t.Fatalf("expected 403 email_not_verified before verify, got %d (%s)", blockedLogin.Code, blockedLogin.Body.String())
		}

		// Even with a minted JWT, unverified user cannot access /businesses
		// Verify via token captured from email
		verifyTok := capturedAuthEmails.LatestVerificationToken(aliceEmail)
		if verifyTok == "" {
			t.Fatal("expected verification token to be dispatched on register")
		}
		verifyRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/verify-email", "", map[string]string{
			"token": verifyTok,
		})
		if verifyRec.Code != http.StatusOK {
			t.Fatalf("verify-email status = %d, want 200; body = %s", verifyRec.Code, verifyRec.Body.String())
		}
	})

	// 2. Prevent Duplicate Registration
	t.Run("Reject Duplicate Email Registration", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
			"email":    aliceEmail,
			"password": "AnotherPassword123!",
			"fullName": "Alice Clone",
		})
		if rec.Code != http.StatusConflict {
			t.Fatalf("duplicate register status = %d, want 409", rec.Code)
		}
	})

	// 3. User Login
	var aliceToken, aliceRefreshToken string
	t.Run("Login Alice with valid credentials", func(t *testing.T) {
		// Wrong password fails
		failRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"email":    aliceEmail,
			"password": "WrongPassword!",
		})
		if failRec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password status = %d, want 401", failRec.Code)
		}

		// Correct password succeeds
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"email":    aliceEmail,
			"password": "SuperPassword123!",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("login status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		var resp authResponseEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		aliceToken = resp.Data.AccessToken
		aliceRefreshToken = resp.Data.RefreshToken
	})

	// 4. Token Rotation / Refresh
	t.Run("Token Refresh and Rotation", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{
			"refreshToken": aliceRefreshToken,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		var resp authResponseEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		newRefreshToken := resp.Data.RefreshToken
		aliceToken = resp.Data.AccessToken // update active token

		// Attempting to reuse old refresh token MUST fail
		reuseRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{
			"refreshToken": aliceRefreshToken,
		})
		if reuseRec.Code != http.StatusUnauthorized {
			t.Fatalf("reused token status = %d, want 401", reuseRec.Code)
		}
		aliceRefreshToken = newRefreshToken
	})

	// 5. Get Current User (/api/v1/me)
	var aliceBusinessID string
	t.Run("Get Alice Profile and Businesses", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodGet, "/api/v1/me", aliceToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("me status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		var resp meResponseEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal me response: %v", err)
		}
		if len(resp.Data.Memberships) == 0 {
			t.Fatal("expected Alice to have at least 1 membership")
		}
		aliceBusinessID = resp.Data.Memberships[0].BusinessID
		if resp.Data.Memberships[0].Role != "owner" {
			t.Fatalf("expected role owner, got %s", resp.Data.Memberships[0].Role)
		}
	})

	// 6. Register & Verify User B (Bob) with separate business
	var bobToken, bobBusinessID string
	t.Run("Register Bob with separate Business", func(t *testing.T) {
		bobAuth, _ := registerVerifyAndLogin(t, handler, bobEmail, "BobsPassword123!", "Bob Builder", "Bob's Auto Garage")
		bobToken = bobAuth.Data.AccessToken

		meRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", bobToken, nil)
		var meResp meResponseEnvelope
		_ = json.Unmarshal(meRec.Body.Bytes(), &meResp)
		bobBusinessID = meResp.Data.Memberships[0].BusinessID
	})

	// 7. Multi-Tenant Isolation Verification
	t.Run("Cross-Tenant IDOR Protection", func(t *testing.T) {
		// Bob attempts to read Alice's business
		rec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID, bobToken, nil)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant read status = %d, want 403 or 404; body = %s", rec.Code, rec.Body.String())
		}

		// Bob attempts to update Alice's business settings
		patchRec := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBusinessID, bobToken, map[string]string{
			"name": "Hacked Bakery",
		})
		if patchRec.Code != http.StatusForbidden && patchRec.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant update status = %d, want 403 or 404", patchRec.Code)
		}

		// Bob attempts to list members of Alice's business
		membersRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID+"/members", bobToken, nil)
		if membersRec.Code != http.StatusForbidden && membersRec.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant list members status = %d, want 403 or 404", membersRec.Code)
		}

		// Alice successfully accesses her own business
		aliceRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID, aliceToken, nil)
		if aliceRec.Code != http.StatusOK {
			t.Fatalf("alice read own business status = %d, want 200", aliceRec.Code)
		}
		var bizResp businessResponseEnvelope
		_ = json.Unmarshal(aliceRec.Body.Bytes(), &bizResp)
		if bizResp.Data.Name != "Alice's Artisan Bakery" {
			t.Fatalf("business name = %q, want Alice's Artisan Bakery", bizResp.Data.Name)
		}
	})

	// 8. Role-Based Access Control (Owner vs Staff)
	t.Run("Role Authorization in Tenant", func(t *testing.T) {
		// Register & verify Carol first
		carolResp, _ := registerVerifyAndLogin(t, handler, carolEmail, "CarolsPassword123!", "Carol Cashier", "")
		carolToken := carolResp.Data.AccessToken

		// Alice (Owner) invites Carol to Alice's Bakery as 'staff'
		inviteRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBusinessID+"/invitations", aliceToken, map[string]string{
			"email": carolEmail,
			"role":  "staff",
		})
		if inviteRec.Code != http.StatusCreated {
			t.Fatalf("invite member status = %d, want 201; body = %s", inviteRec.Code, inviteRec.Body.String())
		}
		var inviteResp struct {
			Data struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"data"`
		}
		_ = json.Unmarshal(inviteRec.Body.Bytes(), &inviteResp)
		if inviteResp.Data.Status != "invited" {
			t.Fatalf("expected invited status, got %q", inviteResp.Data.Status)
		}

		// Carol cannot access Alice's business before accepting the invitation
		beforeAccept := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID, carolToken, nil)
		if beforeAccept.Code != http.StatusForbidden {
			t.Fatalf("invited user accessed business before accepting: %d, want 403", beforeAccept.Code)
		}

		// Carol sees her pending invitation on GET /api/v1/me/invitations
		listInvRec := doRequest(t, handler, http.MethodGet, "/api/v1/me/invitations", carolToken, nil)
		if listInvRec.Code != http.StatusOK {
			t.Fatalf("list my invitations = %d: %s", listInvRec.Code, listInvRec.Body.String())
		}
		var listInvResp struct {
			Data struct {
				Invitations []struct {
					ID           string `json:"id"`
					BusinessID   string `json:"businessId"`
					BusinessName string `json:"businessName"`
					Role         string `json:"role"`
					Status       string `json:"status"`
				} `json:"invitations"`
			} `json:"data"`
		}
		_ = json.Unmarshal(listInvRec.Body.Bytes(), &listInvResp)
		if len(listInvResp.Data.Invitations) != 1 || listInvResp.Data.Invitations[0].ID != inviteResp.Data.ID || listInvResp.Data.Invitations[0].BusinessID != aliceBusinessID {
			t.Fatalf("unexpected pending invitations for Carol: %+v", listInvResp.Data.Invitations)
		}

		// Cross-user isolation: Bob cannot accept Carol's invitation
		bobAccept := doRequest(t, handler, http.MethodPost, "/api/v1/me/invitations/"+inviteResp.Data.ID+"/accept", bobToken, nil)
		if bobAccept.Code != http.StatusNotFound {
			t.Fatalf("bob accepting carol invitation = %d, want 404; body=%s", bobAccept.Code, bobAccept.Body.String())
		}

		// Carol accepts her invitation with Idempotency-Key
		acceptRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/me/invitations/"+inviteResp.Data.ID+"/accept", carolToken, nil, map[string]string{
			"Idempotency-Key": "accept-carol-" + uniqueSuffix,
		})
		if acceptRec.Code != http.StatusOK {
			t.Fatalf("carol accept invitation = %d, want 200; body = %s", acceptRec.Code, acceptRec.Body.String())
		}
		var acceptResp struct {
			Data struct {
				ID         string `json:"id"`
				BusinessID string `json:"businessId"`
				Role       string `json:"role"`
				Status     string `json:"status"`
			} `json:"data"`
		}
		_ = json.Unmarshal(acceptRec.Body.Bytes(), &acceptResp)
		if acceptResp.Data.Status != "active" || acceptResp.Data.Role != "staff" || acceptResp.Data.BusinessID != aliceBusinessID {
			t.Fatalf("unexpected accept response: %+v", acceptResp.Data)
		}

		// Idempotent replay succeeds 200; duplicate accept without Idempotency-Key fails 409
		replayRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/me/invitations/"+inviteResp.Data.ID+"/accept", carolToken, nil, map[string]string{
			"Idempotency-Key": "accept-carol-" + uniqueSuffix,
		})
		if replayRec.Code != http.StatusOK {
			t.Fatalf("idempotent replay accept = %d, want 200; body=%s", replayRec.Code, replayRec.Body.String())
		}
		dupAccept := doRequest(t, handler, http.MethodPost, "/api/v1/me/invitations/"+inviteResp.Data.ID+"/accept", carolToken, nil)
		if dupAccept.Code != http.StatusConflict {
			t.Fatalf("duplicate accept without idempotency key = %d, want 409; body=%s", dupAccept.Code, dupAccept.Body.String())
		}

		// Pending invitations list is now empty and Carol can read Alice's business
		listAfterRec := doRequest(t, handler, http.MethodGet, "/api/v1/me/invitations", carolToken, nil)
		if listAfterRec.Code != http.StatusOK {
			t.Fatalf("list invitations after accept = %d", listAfterRec.Code)
		}
		var listAfterResp struct {
			Data struct {
				Invitations []any `json:"invitations"`
			} `json:"data"`
		}
		_ = json.Unmarshal(listAfterRec.Body.Bytes(), &listAfterResp)
		if len(listAfterResp.Data.Invitations) != 0 {
			t.Fatalf("expected 0 pending invitations after accept, got %d", len(listAfterResp.Data.Invitations))
		}
		afterAccept := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID, carolToken, nil)
		if afterAccept.Code != http.StatusOK {
			t.Fatalf("carol read accepted business = %d, want 200; body=%s", afterAccept.Code, afterAccept.Body.String())
		}

		// Carol attempts owner-only update
		staffPatch := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBusinessID, carolToken, map[string]string{
			"name": "Staff Changed Name",
		})
		if staffPatch.Code != http.StatusForbidden {
			t.Fatalf("staff update business status = %d, want 403; body = %s", staffPatch.Code, staffPatch.Body.String())
		}
	})

	// 9. Unauthenticated Access Rejection
	t.Run("Reject Unauthenticated Requests", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodGet, "/api/v1/me", "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
		}

		recBiz := doRequest(t, handler, http.MethodGet, "/api/v1/businesses", "invalid-token", nil)
		if recBiz.Code != http.StatusUnauthorized {
			t.Fatalf("invalid token status = %d, want 401", recBiz.Code)
		}
	})

	// 10. Rate Limiting Verification
	t.Run("Rate Limiting on Auth Endpoints", func(t *testing.T) {
		spamIP := fmt.Sprintf("192.0.2.%d:54321", time.Now().UnixNano()%200+1)
		for i := 0; i < 10; i++ {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"email":"nonexistent@example.com","password":"bad"}`)))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = spamIP
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
		}

		// 11th attempt from same IP must return 429 Too Many Requests
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"email":"nonexistent@example.com","password":"bad"}`)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = spamIP
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 rate limit exceeded, got %d; body = %s", rec.Code, rec.Body.String())
		}
	})

	_ = bobBusinessID
}

func doRequestWithCookies(t *testing.T, handler http.Handler, method, path, token string, body any, cookies []*http.Cookie, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()

	var reqBody io.Reader
	if body != nil {
		jsonBytes, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reqBody = bytes.NewReader(jsonBytes)
	}

	req := httptest.NewRequest(method, path, reqBody)
	req.Header.Set("Content-Type", "application/json")
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	} else {
		n := atomic.AddUint64(&testIPCounter, 1)
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", n%250+1)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestProfileSecuritySessionsSupportAndContact(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	uniqueSuffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("settings_alice_%s@example.com", uniqueSuffix)
	bobEmail := fmt.Sprintf("settings_bob_%s@example.com", uniqueSuffix)
	initialPass := "StrongPass!123"
	updatedPass := "NewStrongPass!456"

	// Register, verify, and log in Alice and Bob (creates default businesses too).
	aliceAuth, _ := registerVerifyAndLogin(t, handler, aliceEmail, initialPass, "Alice Account", "Alice Workspace")

	// Second login for Alice creates a second active refresh session.
	loginAlice2 := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"email":    aliceEmail,
		"password": initialPass,
	})
	if loginAlice2.Code != http.StatusOK {
		t.Fatalf("second alice login failed: %d (%s)", loginAlice2.Code, loginAlice2.Body.String())
	}
	var aliceAuth2 authResponseEnvelope
	if err := json.NewDecoder(loginAlice2.Body).Decode(&aliceAuth2); err != nil {
		t.Fatalf("decode alice second login: %v", err)
	}
	aliceSession2Cookies := loginAlice2.Result().Cookies()
	if len(aliceSession2Cookies) == 0 {
		t.Fatalf("expected refresh cookie on login")
	}
	_ = aliceAuth

	bobAuth, _ := registerVerifyAndLogin(t, handler, bobEmail, initialPass, "Bob Account", "Bob Workspace")

	// Fetch Alice and Bob memberships (/api/v1/me) to obtain their business IDs.
	meAliceRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", aliceAuth2.Data.AccessToken, nil)
	if meAliceRec.Code != http.StatusOK {
		t.Fatalf("GET /me alice failed: %d", meAliceRec.Code)
	}
	var meAlice meResponseEnvelope
	if err := json.NewDecoder(meAliceRec.Body).Decode(&meAlice); err != nil {
		t.Fatalf("decode me alice: %v", err)
	}
	if len(meAlice.Data.Memberships) == 0 {
		t.Fatalf("expected alice business membership")
	}
	aliceBusinessID := meAlice.Data.Memberships[0].BusinessID

	meBobRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", bobAuth.Data.AccessToken, nil)
	if meBobRec.Code != http.StatusOK {
		t.Fatalf("GET /me bob failed: %d", meBobRec.Code)
	}
	var meBob meResponseEnvelope
	if err := json.NewDecoder(meBobRec.Body).Decode(&meBob); err != nil {
		t.Fatalf("decode me bob: %v", err)
	}
	bobBusinessID := meBob.Data.Memberships[0].BusinessID

	// 1. PATCH /api/v1/me profile update & validation.
	patchBad := doRequest(t, handler, http.MethodPatch, "/api/v1/me", aliceAuth2.Data.AccessToken, map[string]any{
		"fullName": "   ",
	})
	if patchBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on blank fullName, got %d (%s)", patchBad.Code, patchBad.Body.String())
	}

	patchOK := doRequest(t, handler, http.MethodPatch, "/api/v1/me", aliceAuth2.Data.AccessToken, map[string]any{
		"fullName": "Alice Updated Name",
		"mobile":   "+91 9876543210",
	})
	if patchOK.Code != http.StatusOK {
		t.Fatalf("PATCH /me failed: %d (%s)", patchOK.Code, patchOK.Body.String())
	}
	var patchedUser struct {
		Data identity.User `json:"data"`
	}
	if err := json.NewDecoder(patchOK.Body).Decode(&patchedUser); err != nil {
		t.Fatalf("decode patched user: %v", err)
	}
	if patchedUser.Data.FullName != "Alice Updated Name" || patchedUser.Data.Mobile == nil || *patchedUser.Data.Mobile != "+91 9876543210" {
		t.Fatalf("unexpected patched user: %+v", patchedUser.Data)
	}

	// 2. Sessions list + cross-user revocation isolation + revoke-others.
	sessionsRec := doRequestWithCookies(t, handler, http.MethodGet, "/api/v1/me/sessions", aliceAuth2.Data.AccessToken, nil, aliceSession2Cookies, "")
	if sessionsRec.Code != http.StatusOK {
		t.Fatalf("GET /me/sessions failed: %d (%s)", sessionsRec.Code, sessionsRec.Body.String())
	}
	var sessionsPayload struct {
		Data struct {
			Sessions []identity.SessionSummary `json:"sessions"`
		} `json:"data"`
	}
	if err := json.NewDecoder(sessionsRec.Body).Decode(&sessionsPayload); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(sessionsPayload.Data.Sessions) < 2 {
		t.Fatalf("expected at least 2 sessions, got %d", len(sessionsPayload.Data.Sessions))
	}
	var currentCount int
	var otherAliceSessionID string
	for _, s := range sessionsPayload.Data.Sessions {
		if s.IsCurrent {
			currentCount++
		} else {
			otherAliceSessionID = s.ID
		}
	}
	if currentCount != 1 || otherAliceSessionID == "" {
		t.Fatalf("expected 1 current session and 1 other session, got currentCount=%d other=%q", currentCount, otherAliceSessionID)
	}

	// Bob must not be able to revoke Alice's session (should yield 404).
	bobDeleteAliceSession := doRequest(t, handler, http.MethodDelete, "/api/v1/me/sessions/"+otherAliceSessionID, bobAuth.Data.AccessToken, nil)
	if bobDeleteAliceSession.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when Bob tries to revoke Alice session, got %d", bobDeleteAliceSession.Code)
	}

	revokeOthersRec := doRequestWithCookies(t, handler, http.MethodPost, "/api/v1/me/sessions/revoke-others", aliceAuth2.Data.AccessToken, nil, aliceSession2Cookies, "")
	if revokeOthersRec.Code != http.StatusOK {
		t.Fatalf("POST /me/sessions/revoke-others failed: %d (%s)", revokeOthersRec.Code, revokeOthersRec.Body.String())
	}
	var revokeOthersResp struct {
		Data struct {
			RevokedCount int64 `json:"revokedCount"`
		} `json:"data"`
	}
	if err := json.NewDecoder(revokeOthersRec.Body).Decode(&revokeOthersResp); err != nil {
		t.Fatalf("decode revoke others: %v", err)
	}
	if revokeOthersResp.Data.RevokedCount != 1 {
		t.Fatalf("expected revokedCount=1, got %d", revokeOthersResp.Data.RevokedCount)
	}

	// 3. Change password preserves current session & enforces new password.
	badPassRec := doRequestWithCookies(t, handler, http.MethodPost, "/api/v1/auth/change-password", aliceAuth2.Data.AccessToken, map[string]any{
		"currentPassword": "WrongPassword!1",
		"newPassword":     updatedPass,
	}, aliceSession2Cookies, "")
	if badPassRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong current password, got %d (%s)", badPassRec.Code, badPassRec.Body.String())
	}

	okPassRec := doRequestWithCookies(t, handler, http.MethodPost, "/api/v1/auth/change-password", aliceAuth2.Data.AccessToken, map[string]any{
		"currentPassword": initialPass,
		"newPassword":     updatedPass,
	}, aliceSession2Cookies, "")
	if okPassRec.Code != http.StatusOK {
		t.Fatalf("change password failed: %d (%s)", okPassRec.Code, okPassRec.Body.String())
	}

	// Old password must now fail login; new password must succeed.
	oldLogin := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"email":    aliceEmail,
		"password": initialPass,
	})
	if oldLogin.Code != http.StatusUnauthorized {
		t.Fatalf("expected old password login to fail, got %d", oldLogin.Code)
	}
	newLogin := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"email":    aliceEmail,
		"password": updatedPass,
	})
	if newLogin.Code != http.StatusOK {
		t.Fatalf("expected new password login to succeed, got %d (%s)", newLogin.Code, newLogin.Body.String())
	}

	// 4. Tenant-scoped support tickets & cross-tenant isolation.
	createTicketRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBusinessID+"/support-tickets", aliceAuth2.Data.AccessToken, map[string]any{
		"subject":     "Invoice numbering check",
		"category":    "invoices",
		"priority":    "normal",
		"email":       aliceEmail,
		"reference":   "INV-2026-01",
		"description": "Need confirmation about FY prefix reset for April invoices in Mumbai branch.",
	})
	if createTicketRec.Code != http.StatusCreated {
		t.Fatalf("POST support-tickets failed: %d (%s)", createTicketRec.Code, createTicketRec.Body.String())
	}
	var createdTicketResp struct {
		Data support.SupportTicket `json:"data"`
	}
	if err := json.NewDecoder(createTicketRec.Body).Decode(&createdTicketResp); err != nil {
		t.Fatalf("decode created ticket: %v", err)
	}
	if createdTicketResp.Data.BusinessID != aliceBusinessID || !strings.HasPrefix(createdTicketResp.Data.TicketNumber, "SUP-") {
		t.Fatalf("unexpected created ticket: %+v", createdTicketResp.Data)
	}

	listAliceTickets := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBusinessID+"/support-tickets", aliceAuth2.Data.AccessToken, nil)
	if listAliceTickets.Code != http.StatusOK {
		t.Fatalf("GET alice support-tickets failed: %d", listAliceTickets.Code)
	}
	var aliceTicketsResp struct {
		Data struct {
			Tickets []support.SupportTicket `json:"tickets"`
		} `json:"data"`
	}
	if err := json.NewDecoder(listAliceTickets.Body).Decode(&aliceTicketsResp); err != nil {
		t.Fatalf("decode alice tickets: %v", err)
	}
	if len(aliceTicketsResp.Data.Tickets) != 1 || aliceTicketsResp.Data.Tickets[0].ID != createdTicketResp.Data.ID {
		t.Fatalf("expected 1 ticket for Alice, got %+v", aliceTicketsResp.Data.Tickets)
	}

	// Cross-tenant isolation: Alice cannot read Bob's support tickets, and Bob does not see Alice's.
	aliceCrossTickets := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bobBusinessID+"/support-tickets", aliceAuth2.Data.AccessToken, nil)
	if aliceCrossTickets.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant support-tickets access, got %d", aliceCrossTickets.Code)
	}
	bobTickets := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bobBusinessID+"/support-tickets", bobAuth.Data.AccessToken, nil)
	if bobTickets.Code != http.StatusOK {
		t.Fatalf("GET bob support-tickets failed: %d", bobTickets.Code)
	}
	var bobTicketsResp struct {
		Data struct {
			Tickets []support.SupportTicket `json:"tickets"`
		} `json:"data"`
	}
	if err := json.NewDecoder(bobTickets.Body).Decode(&bobTicketsResp); err != nil {
		t.Fatalf("decode bob tickets: %v", err)
	}
	if len(bobTicketsResp.Data.Tickets) != 0 {
		t.Fatalf("expected 0 support tickets for Bob, got %d", len(bobTicketsResp.Data.Tickets))
	}

	// 5. Public contact inquiry validation & persistence.
	badContact := doRequest(t, handler, http.MethodPost, "/api/v1/contact", "", map[string]any{
		"name":         "A",
		"email":        "bad",
		"businessName": "X",
		"subject":      "",
		"message":      "short",
	})
	if badContact.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on invalid contact payload, got %d (%s)", badContact.Code, badContact.Body.String())
	}

	okContact := doRequest(t, handler, http.MethodPost, "/api/v1/contact", "", map[string]any{
		"name":         "Rohan Mehta",
		"email":        "rohan@mehtaexports.in",
		"businessName": "Mehta Exports",
		"subject":      "Custom GST onboarding",
		"message":      "We process 400 wholesale invoices monthly and want multi-staff setup details.",
	})
	if okContact.Code != http.StatusCreated {
		t.Fatalf("POST /contact failed: %d (%s)", okContact.Code, okContact.Body.String())
	}
	var contactResp struct {
		Data support.ContactInquiryResult `json:"data"`
	}
	if err := json.NewDecoder(okContact.Body).Decode(&contactResp); err != nil {
		t.Fatalf("decode contact response: %v", err)
	}
	if !strings.HasPrefix(contactResp.Data.ReferenceCode, "AIB-") || contactResp.Data.ID == "" {
		t.Fatalf("unexpected contact inquiry response: %+v", contactResp.Data)
	}
}

func TestCookieCSRFAndAuthEmailTokens(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	uniqueSuffix := fmt.Sprintf("%d", time.Now().UnixNano())
	email := fmt.Sprintf("csrf_user_%s@example.com", uniqueSuffix)

	// 1. Bootstrap CSRF token endpoint
	csrfReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/csrf", nil)
	csrfRec := httptest.NewRecorder()
	handler.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/csrf status = %d, want 200; body=%s", csrfRec.Code, csrfRec.Body.String())
	}
	if csrfRec.Header().Get(httpserver.CSRFHeaderName) == "" {
		t.Fatal("expected X-CSRF-Token response header on /auth/csrf")
	}

	// 2. Register user as unverified without issuing auth cookies, and persist email_verification token row
	regRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        email,
		"password":     "StrongPass!123",
		"fullName":     "CSRF User",
		"businessName": "CSRF Bakery",
	})
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, want 201; body=%s", regRec.Code, regRec.Body.String())
	}
	for _, c := range regRec.Result().Cookies() {
		if (c.Name == httpserver.AccessCookieName || c.Name == httpserver.RefreshCookieName) && c.Value != "" {
			t.Fatalf("expected no session cookie on unverified register, got %+v", c)
		}
	}
	var regResp registerResponseEnvelope
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("unmarshal register response: %v", err)
	}

	var verifyTokenCount int
	if err := db.RawPool().QueryRow(
		context.Background(),
		`SELECT COUNT(*) FROM auth_tokens WHERE user_id = $1 AND token_type = 'email_verification' AND consumed_at IS NULL`,
		regResp.Data.User.ID,
	).Scan(&verifyTokenCount); err != nil || verifyTokenCount < 1 {
		t.Fatalf("expected persisted email_verification token on register, count=%d err=%v", verifyTokenCount, err)
	}

	// 2b. Unauthenticated resend-verification persists another token & blocked unverified business access
	resendUnauthRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/resend-verification", "", map[string]string{
		"email": email,
	})
	if resendUnauthRec.Code != http.StatusOK {
		t.Fatalf("unauth resend-verification status = %d, want 200; body=%s", resendUnauthRec.Code, resendUnauthRec.Body.String())
	}

	// Mint a JWT for the unverified user to verify backend /businesses protection
	unverifiedJWT, err := security.GenerateAccessToken(regResp.Data.User.ID, email, []byte("test-suite-jwt-secret-key-at-least-32-chars-long"), 15*time.Minute)
	if err != nil {
		t.Fatalf("mint unverified test JWT: %v", err)
	}
	blockedBizList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses", unverifiedJWT, nil)
	if blockedBizList.Code != http.StatusForbidden || !strings.Contains(blockedBizList.Body.String(), "email_not_verified") {
		t.Fatalf("expected 403 email_not_verified on GET /businesses for unverified user, got %d (%s)", blockedBizList.Code, blockedBizList.Body.String())
	}

	// 2c. Verify email and login to receive auth + CSRF cookies
	latestTok := capturedAuthEmails.LatestVerificationToken(email)
	verifyRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/verify-email", "", map[string]string{
		"token": latestTok,
	})
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("verify-email status = %d, want 200; body=%s", verifyRec.Code, verifyRec.Body.String())
	}
	loginRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"email":    email,
		"password": "StrongPass!123",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200; body=%s", loginRec.Code, loginRec.Body.String())
	}
	var regAuth authResponseEnvelope
	if err := json.Unmarshal(loginRec.Body.Bytes(), &regAuth); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}

	cookies := loginRec.Result().Cookies()
	var csrfToken string
	for _, c := range cookies {
		if c.Name == httpserver.CSRFCookieName {
			csrfToken = c.Value
		}
	}
	if csrfToken == "" {
		t.Fatal("expected aibos_csrf_token cookie on login")
	}

	// 3. Cookie-only mutation on /me without X-CSRF-Token must fail 403 csrf_invalid
	noCSRFRec := doRequestWithCookies(t, handler, http.MethodPatch, "/api/v1/me", "", map[string]string{
		"fullName": "Blocked Update",
	}, cookies, "")
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("cookie PATCH /me without CSRF status = %d, want 403; body=%s", noCSRFRec.Code, noCSRFRec.Body.String())
	}

	// 4. Cookie-only mutation on /me with matching X-CSRF-Token succeeds
	reqWithCSRF := httptest.NewRequest(http.MethodPatch, "/api/v1/me", bytes.NewReader([]byte(`{"fullName":"Cookie Verified User"}`)))
	reqWithCSRF.Header.Set("Content-Type", "application/json")
	reqWithCSRF.Header.Set(httpserver.CSRFHeaderName, csrfToken)
	for _, c := range cookies {
		reqWithCSRF.AddCookie(c)
	}
	recWithCSRF := httptest.NewRecorder()
	handler.ServeHTTP(recWithCSRF, reqWithCSRF)
	if recWithCSRF.Code != http.StatusOK {
		t.Fatalf("cookie PATCH /me with CSRF status = %d, want 200; body=%s", recWithCSRF.Code, recWithCSRF.Body.String())
	}

	// 5. Cookie-based refresh requires CSRF token and rotates cookies on success
	refreshNoCSRF := doRequestWithCookies(t, handler, http.MethodPost, "/api/v1/auth/refresh", "", nil, cookies, "")
	if refreshNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie refresh without CSRF status = %d, want 403; body=%s", refreshNoCSRF.Code, refreshNoCSRF.Body.String())
	}

	refreshReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	refreshReq.Header.Set(httpserver.CSRFHeaderName, csrfToken)
	for _, c := range cookies {
		refreshReq.AddCookie(c)
	}
	refreshRec := httptest.NewRecorder()
	handler.ServeHTTP(refreshRec, refreshReq)
	if refreshRec.Code != http.StatusOK {
		t.Fatalf("cookie refresh with CSRF status = %d, want 200; body=%s", refreshRec.Code, refreshRec.Body.String())
	}

	// 6. Resend verification & forgot-password persist new auth_tokens rows
	resendRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/resend-verification", regAuth.Data.AccessToken, nil)
	if resendRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/resend-verification status = %d, want 200; body=%s", resendRec.Code, resendRec.Body.String())
	}
	forgotRec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/forgot-password", "", map[string]string{
		"email": email,
	})
	if forgotRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/forgot-password status = %d, want 200; body=%s", forgotRec.Code, forgotRec.Body.String())
	}
	var resetTokenCount int
	if err := db.RawPool().QueryRow(
		context.Background(),
		`SELECT COUNT(*) FROM auth_tokens WHERE user_id = $1 AND token_type = 'password_reset' AND consumed_at IS NULL`,
		regAuth.Data.User.ID,
	).Scan(&resetTokenCount); err != nil || resetTokenCount < 1 {
		t.Fatalf("expected persisted password_reset token, count=%d err=%v", resetTokenCount, err)
	}
}
