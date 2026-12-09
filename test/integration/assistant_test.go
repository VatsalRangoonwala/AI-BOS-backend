//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
)

type conversationEnvelope struct {
	Data assistant.AIConversation `json:"data"`
}

type conversationListEnvelope struct {
	Data struct {
		Conversations []assistant.AIConversationSummary `json:"conversations"`
		NextCursor    *string                           `json:"nextCursor"`
	} `json:"data"`
}

type messageEnvelope struct {
	Data assistant.AIMessage `json:"data"`
}

type usageEnvelope struct {
	Data assistant.AssistantUsage `json:"data"`
}

type actionResultEnvelope struct {
	Data assistant.AssistantActionExecutionResult `json:"data"`
}

func setupAssistantAppWithProvider(t *testing.T, provider, baseURL string, monthlyLimit int) (http.Handler, *postgres.Client, *redisstore.Client) {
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

	customerRepo := customers.NewRepository(database.RawPool())
	customerService := customers.NewService(customerRepo, auditRepo)
	customerHandler := customers.NewHandler(customerService)

	catalogRepo := catalog.NewRepository(database.RawPool())
	catalogService := catalog.NewService(catalogRepo, auditRepo)
	catalogHandler := catalog.NewHandler(catalogService)

	orderRepo := orders.NewRepository(database.RawPool())
	orderService := orders.NewService(orderRepo)
	orderHandler := orders.NewHandler(orderService)

	invoiceRepo := invoices.NewRepository(database.RawPool())
	invoiceService := invoices.NewService(invoiceRepo)
	invoiceHandler := invoices.NewHandler(invoiceService)

	paymentRepo := payments.NewRepository(database.RawPool())
	paymentService := payments.NewService(paymentRepo)
	paymentHandler := payments.NewHandler(paymentService)

	analyticsCache := analytics.NewRedisCache(cache.RawClient(), 15*time.Second)
	analyticsRepo := analytics.NewRepository(database.RawPool())
	analyticsService := analytics.NewService(analyticsRepo, analyticsCache)
	analyticsHandler := analytics.NewHandler(analyticsService)

	notifRepo := notifications.NewRepository(database.RawPool())
	notifProviders := notifications.NewProviderBundle(config.NotificationConfig{HTTPTimeout: 2 * time.Second}, true)
	notifService := notifications.NewService(notifRepo, notifProviders)
	notifHandler := notifications.NewHandler(notifService)

	bizRepo := businesses.NewRepository(database.RawPool())
	bizService := businesses.NewService(bizRepo, auditRepo)

	aiCfg := config.AIConfig{
		Provider:                provider,
		RequestTimeout:          5 * time.Second,
		StreamTimeout:           30 * time.Second,
		MaxToolLoops:            6,
		ConfirmationTTL:         15 * time.Minute,
		MonthlyActionLimit:      monthlyLimit,
		ProMonthlyActionLimit:   200,
		PremiumMonthlyLimit:     1000,
		CircuitBreakerThreshold: 5,
		CircuitBreakerCooldown:  60 * time.Second,
		RateLimitPerMinute:      50,
	}
	if provider == "openai" {
		aiCfg.OpenAIAPIKey = "sk-integration-test"
		aiCfg.OpenAIBaseURL = baseURL
		aiCfg.OpenAIModel = "gpt-4.1-mini"
	} else {
		aiCfg.GeminiAPIKey = "AIza-integration-test"
		aiCfg.GeminiBaseURL = baseURL
		aiCfg.GeminiModel = "gemini-2.5-flash"
	}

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
	}, aiCfg, false, cache.RawClient(), assistant.ServiceOptions{
		RateLimiter:          rateLimiter,
		AnalyticsInvalidator: analyticsCache,
	})
	assistantHandler := assistant.NewHandler(assistantService)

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
	)
	identityHandler := identity.NewHandler(identityService, bizService, rateLimiter, false)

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
		Identity:   identityHandler.Routes(jwtSecret),
		Businesses: bizHandler.Routes(jwtSecret),
		Me:         http.HandlerFunc(identityHandler.GetMe),
	}, observability.NoopHooks())

	return server.Handler(), database, cache
}

func TestAIAssistantEndToEndPostgresAndRedis(t *testing.T) {
	// 1. First verify the default app stack using LocalAssistantProvider works against Postgres & Redis.
	defaultHandler, defaultDB, defaultRedis, _ := setupTestApp(t)
	defer defaultDB.Close()
	defer func() { _ = defaultRedis.Close() }()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	ownerEmail := fmt.Sprintf("alice_ai_%s@example.com", suffix)
	staffEmail := fmt.Sprintf("carol_ai_%s@example.com", suffix)
	outsiderEmail := fmt.Sprintf("bob_ai_%s@example.com", suffix)

	ownerReg := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        ownerEmail,
		"password":     "PasswordAlice123!",
		"fullName":     "Alice Owner",
		"businessName": "Alice AI Store",
	})
	if ownerReg.Code != http.StatusCreated {
		t.Fatalf("owner register = %d: %s", ownerReg.Code, ownerReg.Body.String())
	}
	var ownerAuth authResponseEnvelope
	_ = json.Unmarshal(ownerReg.Body.Bytes(), &ownerAuth)
	ownerToken := ownerAuth.Data.AccessToken

	ownerMe := doRequest(t, defaultHandler, http.MethodGet, "/api/v1/me", ownerToken, nil)
	var ownerMeEnv meResponseEnvelope
	_ = json.Unmarshal(ownerMe.Body.Bytes(), &ownerMeEnv)
	aliceBizID := ownerMeEnv.Data.Memberships[0].BusinessID

	// Register Carol (staff in Alice's business) & Bob (outsider business)
	staffReg := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        staffEmail,
		"password":     "PasswordCarol123!",
		"fullName":     "Carol Staff",
		"businessName": "Carol Side Biz",
	})
	var staffAuth authResponseEnvelope
	_ = json.Unmarshal(staffReg.Body.Bytes(), &staffAuth)
	staffToken := staffAuth.Data.AccessToken

	_ = doRequest(t, defaultHandler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", ownerToken, map[string]string{
		"email": staffEmail,
		"role":  "staff",
	})
	if _, err := defaultDB.RawPool().Exec(context.Background(),
		"UPDATE memberships SET status = 'active' WHERE business_id = $1 AND user_id = $2",
		aliceBizID, staffAuth.Data.User.ID,
	); err != nil {
		t.Fatalf("activate staff membership: %v", err)
	}

	outsiderReg := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        outsiderEmail,
		"password":     "PasswordBob123!",
		"fullName":     "Bob Outsider",
		"businessName": "Bob Store",
	})
	var outsiderAuth authResponseEnvelope
	_ = json.Unmarshal(outsiderReg.Body.Bytes(), &outsiderAuth)
	outsiderToken := outsiderAuth.Data.AccessToken

	// Seed customer, product, and confirmed order/invoice in Alice's business
	custRec := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", ownerToken, map[string]any{
		"name":  "Rahul Sharma",
		"phone": "+919876543210",
		"email": "rahul@example.com",
	})
	if custRec.Code != http.StatusCreated {
		t.Fatalf("create customer = %d: %s", custRec.Code, custRec.Body.String())
	}
	var custEnv customerEnvelope
	_ = json.Unmarshal(custRec.Body.Bytes(), &custEnv)
	customerID := custEnv.Data.ID

	prodRec := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", ownerToken, map[string]any{
		"name":           "boAt Rockerz Earphones",
		"sku":            "BOAT-" + suffix,
		"salePriceMinor": 149900,
		"costPriceMinor": 90000,
		"initialStock":   10,
		"reorderLevel":   3,
	})
	if prodRec.Code != http.StatusCreated {
		t.Fatalf("create product = %d: %s", prodRec.Code, prodRec.Body.String())
	}
	var prodEnv productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prodEnv)
	productID := prodEnv.Data.ID

	// Test LocalAssistantProvider via default app stack
	localConvRec := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations", ownerToken, map[string]string{
		"title": "Local mode check",
	})
	if localConvRec.Code != http.StatusCreated {
		t.Fatalf("local create conv = %d: %s", localConvRec.Code, localConvRec.Body.String())
	}
	var localConvEnv conversationEnvelope
	_ = json.Unmarshal(localConvRec.Body.Bytes(), &localConvEnv)

	localMsgRec := doRequest(t, defaultHandler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+localConvEnv.Data.ID+"/messages", ownerToken, map[string]any{
		"content": "Show my low stock items",
	})
	if localMsgRec.Code != http.StatusOK || !strings.Contains(localMsgRec.Body.String(), "event: message.completed") {
		t.Fatalf("local SSE turn = %d: %s", localMsgRec.Code, localMsgRec.Body.String())
	}

	// 2. Test full OpenAI Responses API flow (multi-step tools, confirmations, version conflicts, idempotency, quotas, errors)
	var (
		scenario    atomic.Value
		openAICalls atomic.Int32
	)
	scenario.Store("invoice_preview")

	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAICalls.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		var reqBody struct {
			Input []assistant.InputItem `json:"input"`
		}
		_ = json.Unmarshal(bodyBytes, &reqBody)

		hasToolOutput := false
		for _, item := range reqBody.Input {
			if item.Type == "function_call_output" {
				hasToolOutput = true
				break
			}
		}

		mode := scenario.Load().(string)
		if mode == "fail_500" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream overload"}}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		send := func(ev, data string) {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data)
			flusher.Flush()
		}

		if !hasToolOutput {
			switch mode {
			case "invoice_preview":
				argsJSON, _ := json.Marshal(map[string]any{
					"customerId":       customerID,
					"issueImmediately": true,
					"items": []map[string]any{
						{"productId": productID, "quantity": 2},
					},
				})
				itemPayload, _ := json.Marshal(map[string]any{
					"type": "response.output_item.done",
					"item": map[string]any{
						"type":      "function_call",
						"call_id":   "call_prep_inv",
						"name":      assistant.ToolPrepareInvoice,
						"arguments": string(argsJSON),
					},
				})
				send("response.created", `{"type":"response.created","response":{"id":"resp_step1","model":"gpt-4.1-mini"}}`)
				send("response.output_item.done", string(itemPayload))
				send("response.completed", `{"type":"response.completed","response":{"id":"resp_step1","model":"gpt-4.1-mini","usage":{"input_tokens":150,"output_tokens":40}}}`)
				return

			case "stock_preview":
				argsJSON, _ := json.Marshal(map[string]any{
					"productId":    productID,
					"quantity":     5,
					"movementType": "received",
					"notes":        "Restock shipment",
				})
				itemPayload, _ := json.Marshal(map[string]any{
					"type": "response.output_item.done",
					"item": map[string]any{
						"type":      "function_call",
						"call_id":   "call_adj_stock",
						"name":      assistant.ToolAdjustStock,
						"arguments": string(argsJSON),
					},
				})
				send("response.created", `{"type":"response.created","response":{"id":"resp_stock1","model":"gpt-4.1-mini"}}`)
				send("response.output_item.done", string(itemPayload))
				send("response.completed", `{"type":"response.completed","response":{"id":"resp_stock1","model":"gpt-4.1-mini","usage":{"input_tokens":110,"output_tokens":30}}}`)
				return

			case "sales_read":
				itemPayload, _ := json.Marshal(map[string]any{
					"type": "response.output_item.done",
					"item": map[string]any{
						"type":      "function_call",
						"call_id":   "call_sales",
						"name":      assistant.ToolGetSalesSummary,
						"arguments": `{"granularity":"day"}`,
					},
				})
				send("response.created", `{"type":"response.created","response":{"id":"resp_sales1","model":"gpt-4.1-mini"}}`)
				send("response.output_item.done", string(itemPayload))
				send("response.completed", `{"type":"response.completed","response":{"id":"resp_sales1","model":"gpt-4.1-mini","usage":{"input_tokens":100,"output_tokens":20}}}`)
				return
			}
		}

		send("response.created", `{"type":"response.created","response":{"id":"resp_final","model":"gpt-4.1-mini"}}`)
		send("response.output_text.delta", `{"type":"response.output_text.delta","delta":"Action prepared. Please review and confirm."}`)
		send("response.completed", `{"type":"response.completed","response":{"id":"resp_final","model":"gpt-4.1-mini","usage":{"input_tokens":160,"output_tokens":25}}}`)
	}))
	defer openAISrv.Close()

	// Monthly limit 4 so we can run 4 turns and test quota exhaustion on turn 5.
	handler, db, cache := setupAssistantAppWithProvider(t, "openai", openAISrv.URL, 4)
	defer db.Close()
	defer func() { _ = cache.Close() }()

	// Reset usage row for Alice's business so quota test starts clean at 0/4.
	_, _ = db.RawPool().Exec(context.Background(), "DELETE FROM assistant_usage_periods WHERE business_id = $1", aliceBizID)

	var convID string
	t.Run("Create and List Conversations", func(t *testing.T) {
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations", ownerToken, map[string]string{})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create conversation = %d: %s", rec.Code, rec.Body.String())
		}
		var env conversationEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		convID = env.Data.ID

		listRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations", ownerToken, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("list conversations = %d: %s", listRec.Code, listRec.Body.String())
		}
		var listEnv conversationListEnvelope
		_ = json.Unmarshal(listRec.Body.Bytes(), &listEnv)
		if len(listEnv.Data.Conversations) < 1 {
			t.Fatal("expected at least 1 conversation")
		}
	})

	var invoiceActionID string
	var assistantMsgID string
	t.Run("Write Preview Emits confirmation.required and Replays Idempotently", func(t *testing.T) {
		scenario.Store("invoice_preview")
		callsBefore := openAICalls.Load()

		rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Create and issue an invoice for Rahul Sharma for 2 boAt earphones",
		}, map[string]string{
			"Idempotency-Key": "msg-idem-1",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("send message = %d: %s", rec.Code, rec.Body.String())
		}
		sseBody := rec.Body.String()
		for _, ev := range []string{"event: message.started", "event: tool.preview", "event: confirmation.required", "event: message.completed"} {
			if !strings.Contains(sseBody, ev) {
				t.Fatalf("SSE missing %q:\n%s", ev, sseBody)
			}
		}

		// Reload conversation to recover persisted confirmation & message ID
		getRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, ownerToken, nil)
		if getRec.Code != http.StatusOK {
			t.Fatalf("get conversation = %d: %s", getRec.Code, getRec.Body.String())
		}
		var convEnv conversationEnvelope
		_ = json.Unmarshal(getRec.Body.Bytes(), &convEnv)
		if len(convEnv.Data.Confirmations) != 1 || convEnv.Data.Confirmations[0].Status != assistant.ConfirmPending {
			t.Fatalf("expected 1 pending confirmation, got %+v", convEnv.Data.Confirmations)
		}
		invoiceActionID = convEnv.Data.Confirmations[0].ID
		for _, m := range convEnv.Data.Messages {
			if m.Role == assistant.RoleAssistant {
				assistantMsgID = m.ID
				if m.Status != assistant.StatusConfirmationRequired {
					t.Fatalf("assistant message status = %s, want confirmation_required", m.Status)
				}
			}
		}

		// Conflicting Idempotency-Key payload must return 409
		conflictRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Different prompt with same key",
		}, map[string]string{
			"Idempotency-Key": "msg-idem-1",
		})
		if conflictRec.Code != http.StatusConflict {
			t.Fatalf("idempotency conflict status = %d, want 409", conflictRec.Code)
		}

		// Identical Idempotency-Key replay must NOT call OpenAI again
		callsAfterFirst := openAICalls.Load()
		if callsAfterFirst <= callsBefore {
			t.Fatal("expected OpenAI server to be called on first turn")
		}
		replayRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Create and issue an invoice for Rahul Sharma for 2 boAt earphones",
		}, map[string]string{
			"Idempotency-Key": "msg-idem-1",
		})
		if replayRec.Code != http.StatusOK || !strings.Contains(replayRec.Body.String(), "event: message.completed") {
			t.Fatalf("replay status = %d: %s", replayRec.Code, replayRec.Body.String())
		}
		if openAICalls.Load() != callsAfterFirst {
			t.Fatalf("expected OpenAI call count to stay %d on idempotent replay, got %d", callsAfterFirst, openAICalls.Load())
		}
	})

	t.Run("Cross-Tenant and Same-Tenant Cross-User Isolation", func(t *testing.T) {
		// Outsider Bob cannot read conversation or confirm action
		if rec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, outsiderToken, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("outsider get conv = %d, want 403", rec.Code)
		}
		if rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+invoiceActionID+"/confirm", outsiderToken, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("outsider confirm = %d, want 403", rec.Code)
		}

		// Staff Carol in same business cannot read Alice's private conversation or confirm Alice's action
		if rec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, staffToken, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("other user get conv = %d, want 404", rec.Code)
		}
		if rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+invoiceActionID+"/confirm", staffToken, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("other user confirm = %d, want 403", rec.Code)
		}
	})

	t.Run("Confirm Action Executes Domain Invoice Creation & Enforces Single-Use + Idempotency", func(t *testing.T) {
		confirmRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+invoiceActionID+"/confirm", ownerToken, nil, map[string]string{
			"Idempotency-Key": "confirm-idem-1",
		})
		if confirmRec.Code != http.StatusOK {
			t.Fatalf("confirm action = %d: %s", confirmRec.Code, confirmRec.Body.String())
		}
		var resEnv actionResultEnvelope
		_ = json.Unmarshal(confirmRec.Body.Bytes(), &resEnv)
		if resEnv.Data.EntityType == nil || *resEnv.Data.EntityType != "invoice" || resEnv.Data.EntityID == nil {
			t.Fatalf("expected created invoice entity, got %+v", resEnv.Data)
		}
		if resEnv.Data.Action.Status != assistant.ConfirmConfirmed {
			t.Fatalf("action status = %s, want confirmed", resEnv.Data.Action.Status)
		}

		// Verify product stock was deducted (10 -> 8) by InvoiceService.IssueInvoice
		prodCheck := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, ownerToken, nil)
		var pCheckEnv productEnvelope
		_ = json.Unmarshal(prodCheck.Body.Bytes(), &pCheckEnv)
		if pCheckEnv.Data.OnHand != 8 {
			t.Fatalf("product onHand after confirmed issued invoice = %d, want 8", pCheckEnv.Data.OnHand)
		}

		// Idempotent replay succeeds with same entity ID
		replayRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+invoiceActionID+"/confirm", ownerToken, nil, map[string]string{
			"Idempotency-Key": "confirm-idem-1",
		})
		if replayRec.Code != http.StatusOK {
			t.Fatalf("confirm replay = %d: %s", replayRec.Code, replayRec.Body.String())
		}

		// Single-use without matching idempotency key returns 409
		reuseRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+invoiceActionID+"/confirm", ownerToken, nil)
		if reuseRec.Code != http.StatusConflict {
			t.Fatalf("confirm reuse = %d, want 409", reuseRec.Code)
		}

		// Feedback update succeeds
		fbRec := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages/"+assistantMsgID+"/feedback", ownerToken, map[string]string{
			"feedback": "up",
		})
		if fbRec.Code != http.StatusOK {
			t.Fatalf("update feedback = %d: %s", fbRec.Code, fbRec.Body.String())
		}
	})

	t.Run("Version Conflict Rejects Stale Stock Preview and Cancel Action Works", func(t *testing.T) {
		scenario.Store("stock_preview")
		msgRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Add 5 units of boAt earphones",
		})
		if msgRec.Code != http.StatusOK {
			t.Fatalf("stock preview message = %d: %s", msgRec.Code, msgRec.Body.String())
		}

		getRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, ownerToken, nil)
		var convEnv conversationEnvelope
		_ = json.Unmarshal(getRec.Body.Bytes(), &convEnv)
		var stockActionID string
		for _, c := range convEnv.Data.Confirmations {
			if c.ToolName == assistant.ToolAdjustStock && c.Status == assistant.ConfirmPending {
				stockActionID = c.ID
				break
			}
		}
		if stockActionID == "" {
			t.Fatal("expected pending adjust_stock confirmation")
		}

		// Mutate inventory directly via REST to advance inventory_balances.version
		adjRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/inventory/adjustments", ownerToken, map[string]any{
			"productId":    productID,
			"quantity":     1,
			"movementType": "adjustment",
			"notes":        "Concurrent stock count",
		})
		if adjRec.Code != http.StatusOK {
			t.Fatalf("concurrent stock adj = %d: %s", adjRec.Code, adjRec.Body.String())
		}

		// Confirming stale preview MUST fail with 409 version_conflict
		staleConfirm := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+stockActionID+"/confirm", ownerToken, nil)
		if staleConfirm.Code != http.StatusConflict || !strings.Contains(staleConfirm.Body.String(), "version_conflict") {
			t.Fatalf("stale confirm = %d: %s, want 409 version_conflict", staleConfirm.Code, staleConfirm.Body.String())
		}

		// Prepare another stock preview and cancel it
		msgRec2 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Add 5 units again",
		})
		if msgRec2.Code != http.StatusOK {
			t.Fatalf("stock preview 2 = %d: %s", msgRec2.Code, msgRec2.Body.String())
		}
		getRec2 := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, ownerToken, nil)
		var convEnv2 conversationEnvelope
		_ = json.Unmarshal(getRec2.Body.Bytes(), &convEnv2)
		var cancelTargetID string
		for _, c := range convEnv2.Data.Confirmations {
			if c.ToolName == assistant.ToolAdjustStock && c.Status == assistant.ConfirmPending {
				cancelTargetID = c.ID
				break
			}
		}
		cancelRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/assistant/actions/"+cancelTargetID+"/cancel", ownerToken, nil)
		if cancelRec.Code != http.StatusOK {
			t.Fatalf("cancel action = %d: %s", cancelRec.Code, cancelRec.Body.String())
		}
	})

	t.Run("Provider Failure Releases Quota Slot and Subsequent Turn Hits Quota Limit", func(t *testing.T) {
		// Currently 3 of 4 monthly actions used (invoice_preview + 2x stock_preview).
		// Trigger a provider 500 error: it must NOT consume the 4th quota slot!
		scenario.Store("fail_500")
		failRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Show sales",
		})
		if failRec.Code != http.StatusOK || !strings.Contains(failRec.Body.String(), "event: error") {
			t.Fatalf("provider error SSE = %d: %s", failRec.Code, failRec.Body.String())
		}

		// Verify usage still has 1 remaining action and errorsCount >= 1
		usageRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/assistant/usage", ownerToken, nil)
		var uEnv usageEnvelope
		_ = json.Unmarshal(usageRec.Body.Bytes(), &uEnv)
		if uEnv.Data.RemainingActions != 1 || uEnv.Data.ErrorsCount < 1 {
			t.Fatalf("unexpected usage after provider failure: %+v", uEnv.Data)
		}

		// Consume the 4th action successfully
		scenario.Store("sales_read")
		okRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Show sales summary now",
		})
		if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "event: message.completed") {
			t.Fatalf("4th action = %d: %s", okRec.Code, okRec.Body.String())
		}

		// 5th turn MUST return 403 assistant_quota_exceeded
		quotaRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID+"/messages", ownerToken, map[string]any{
			"content": "Over quota turn",
		})
		if quotaRec.Code != http.StatusForbidden || !strings.Contains(quotaRec.Body.String(), "assistant_quota_exceeded") {
			t.Fatalf("quota exceeded = %d: %s, want 403 assistant_quota_exceeded", quotaRec.Code, quotaRec.Body.String())
		}

		// Archive conversation
		delRec := doRequest(t, handler, http.MethodDelete, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, ownerToken, nil)
		if delRec.Code != http.StatusOK {
			t.Fatalf("archive conversation = %d: %s", delRec.Code, delRec.Body.String())
		}
		afterDel := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/conversations/"+convID, ownerToken, nil)
		if afterDel.Code != http.StatusNotFound {
			t.Fatalf("archived conversation still accessible: %d", afterDel.Code)
		}
	})
}

func TestGeminiProviderEndToEndPostgresAndRedis(t *testing.T) {
	var sawFunctionResponseAndSig atomic.Bool
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "AIza-integration-test" {
			t.Fatalf("missing Gemini API key header")
		}
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		if strings.Contains(bodyStr, `"functionResponse"`) {
			if strings.Contains(bodyStr, `"thoughtSignature":"gem-sig-e2e"`) {
				sawFunctionResponseAndSig.Store(true)
			}
			_, _ = w.Write([]byte(`data: {"responseId":"gem_e2e_2","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Your total gross sales are recorded and checked via Gemini."}]}}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":24}}` + "\n\n"))
			flusher.Flush()
			return
		}

		_, _ = w.Write([]byte(`data: {"responseId":"gem_e2e_1","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_sales_summary","args":{"granularity":"day"}},"thoughtSignature":"gem-sig-e2e"}]}}],"usageMetadata":{"promptTokenCount":85,"candidatesTokenCount":14}}` + "\n\n"))
		flusher.Flush()
	}))
	defer geminiSrv.Close()

	handler, db, cache := setupAssistantAppWithProvider(t, "gemini", geminiSrv.URL, 25)
	defer db.Close()
	defer func() { _ = cache.Close() }()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	reg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        fmt.Sprintf("gemini_e2e_%s@example.com", suffix),
		"password":     "PasswordGem123!",
		"fullName":     "Gemini Owner",
		"businessName": "Gemini Store",
	})
	if reg.Code != http.StatusCreated {
		t.Fatalf("register = %d: %s", reg.Code, reg.Body.String())
	}
	var authEnv authResponseEnvelope
	_ = json.Unmarshal(reg.Body.Bytes(), &authEnv)
	token := authEnv.Data.AccessToken

	meRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", token, nil)
	var meEnv meResponseEnvelope
	_ = json.Unmarshal(meRec.Body.Bytes(), &meEnv)
	bizID := meEnv.Data.Memberships[0].BusinessID

	convRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/conversations", token, map[string]string{
		"title": "Gemini sales check",
	})
	if convRec.Code != http.StatusCreated {
		t.Fatalf("create conversation = %d: %s", convRec.Code, convRec.Body.String())
	}
	var convEnv conversationEnvelope
	_ = json.Unmarshal(convRec.Body.Bytes(), &convEnv)
	if convEnv.Data.Model != "gemini-2.5-flash" {
		t.Fatalf("conversation model = %q, want gemini-2.5-flash", convEnv.Data.Model)
	}

	msgRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bizID+"/conversations/"+convEnv.Data.ID+"/messages", token, map[string]any{
		"content": "Show my sales summary",
	})
	if msgRec.Code != http.StatusOK {
		t.Fatalf("gemini SSE message = %d: %s", msgRec.Code, msgRec.Body.String())
	}
	sseBody := msgRec.Body.String()
	for _, want := range []string{"event: message.started", "event: tool.started", "event: tool.completed", "event: text.delta", "event: message.completed", "checked via Gemini"} {
		if !strings.Contains(sseBody, want) {
			t.Fatalf("Gemini SSE output missing %q:\n%s", want, sseBody)
		}
	}
	if !sawFunctionResponseAndSig.Load() {
		t.Fatal("expected Gemini turn 2 request to carry functionResponse and preserved thoughtSignature")
	}

	usageRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bizID+"/assistant/usage", token, nil)
	var uEnv usageEnvelope
	_ = json.Unmarshal(usageRec.Body.Bytes(), &uEnv)
	if uEnv.Data.ActionsUsed != 1 || uEnv.Data.ToolCallsCount != 1 || uEnv.Data.InputTokens != 205 || uEnv.Data.OutputTokens != 38 {
		t.Fatalf("unexpected Gemini usage telemetry: %+v", uEnv.Data)
	}
}
