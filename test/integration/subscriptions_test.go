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
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/assistant"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
	"github.com/google/uuid"
)

type plansListEnvelope struct {
	Data struct {
		Plans []subscriptions.Plan `json:"plans"`
	} `json:"data"`
}

type subSummaryEnvelope struct {
	Data subscriptions.SubscriptionSummary `json:"data"`
}

type subCheckoutEnvelope struct {
	Data subscriptions.CheckoutResult `json:"data"`
}

type webhookEnvelope struct {
	Data subscriptions.WebhookResult `json:"data"`
}

func doRawSignedWebhook(t *testing.T, handler http.Handler, rawBody []byte, signature, eventID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/razorpay", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-Razorpay-Signature", signature)
	}
	if eventID != "" {
		req.Header.Set("X-Razorpay-Event-Id", eventID)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestPlansSubscriptionsWebhooksAndEntitlements(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	const webhookSecret = "whsec_integration_test_secret"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	aliceEmail := fmt.Sprintf("alice_sub_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("bob_sub_%s@example.com", suffix)
	staff1Email := fmt.Sprintf("staff1_sub_%s@example.com", suffix)
	staff2Email := fmt.Sprintf("staff2_sub_%s@example.com", suffix)

	registerUser := func(email, name, biz string) (string, string) {
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
			"email":        email,
			"password":     "PasswordStrong123!",
			"fullName":     name,
			"businessName": biz,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("register %s = %d: %s", email, rec.Code, rec.Body.String())
		}
		var authEnv authResponseEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &authEnv)
		meRec := doRequest(t, handler, http.MethodGet, "/api/v1/me", authEnv.Data.AccessToken, nil)
		var meEnv meResponseEnvelope
		_ = json.Unmarshal(meRec.Body.Bytes(), &meEnv)
		return authEnv.Data.AccessToken, meEnv.Data.Memberships[0].BusinessID
	}

	aliceToken, aliceBizID := registerUser(aliceEmail, "Alice Owner", "Alice Subscriptions")
	bobToken, bobBizID := registerUser(bobEmail, "Bob Competitor", "Bob Subscriptions")
	staff1Token, _ := registerUser(staff1Email, "Carol Staff", "Carol Temp")
	_, _ = registerUser(staff2Email, "Dave Staff", "Dave Temp")

	// 1. Public plans endpoint
	plansRec := doRequest(t, handler, http.MethodGet, "/api/v1/plans", "", nil)
	if plansRec.Code != http.StatusOK {
		t.Fatalf("GET /plans = %d: %s", plansRec.Code, plansRec.Body.String())
	}
	var plansEnv plansListEnvelope
	_ = json.Unmarshal(plansRec.Body.Bytes(), &plansEnv)
	if len(plansEnv.Data.Plans) < 3 {
		t.Fatalf("expected >= 3 seeded plans, got %d", len(plansEnv.Data.Plans))
	}

	// 2. Default Free subscription on new business
	subRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", aliceToken, nil)
	if subRec.Code != http.StatusOK {
		t.Fatalf("GET /subscription = %d: %s", subRec.Code, subRec.Body.String())
	}
	var subEnv subSummaryEnvelope
	_ = json.Unmarshal(subRec.Body.Bytes(), &subEnv)
	if subEnv.Data.EffectivePlanKey != "free" || subEnv.Data.Entitlements.MonthlyInvoicesLimit != 25 {
		t.Fatalf("unexpected initial free subscription summary: %+v", subEnv.Data)
	}

	// 3. Invite staff1 (2nd member on Free maxTeamMembers=2 -> allowed), invite staff2 (3rd -> 403 plan_limit_exceeded)
	inv1 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", aliceToken, map[string]string{
		"email": staff1Email,
		"role":  "staff",
	})
	if inv1.Code != http.StatusCreated {
		t.Fatalf("invite staff1 = %d: %s", inv1.Code, inv1.Body.String())
	}
	var m1 struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(inv1.Body.Bytes(), &m1)
	if act := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/members/"+m1.Data.ID, aliceToken, map[string]string{
		"status": "active",
	}); act.Code != http.StatusOK {
		t.Fatalf("activate staff1 = %d: %s", act.Code, act.Body.String())
	}

	inv2 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", aliceToken, map[string]string{
		"email": staff2Email,
		"role":  "staff",
	})
	if inv2.Code != http.StatusForbidden {
		t.Fatalf("invite staff2 on free plan = %d, want 403: %s", inv2.Code, inv2.Body.String())
	}

	// 4. Auth, RBAC & Cross-tenant isolation on billing endpoints
	if unauth := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", "", nil); unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated subscription = %d, want 401", unauth.Code)
	}
	if staffRead := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", staff1Token, nil); staffRead.Code != http.StatusOK {
		t.Fatalf("staff read subscription = %d, want 200: %s", staffRead.Code, staffRead.Body.String())
	}
	if staffChk := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/checkout", staff1Token, map[string]any{"planKey": "pro"}); staffChk.Code != http.StatusForbidden {
		t.Fatalf("staff checkout = %d, want 403", staffChk.Code)
	}
	if bobCross := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/checkout", bobToken, map[string]any{"planKey": "pro"}); bobCross.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant checkout = %d, want 403", bobCross.Code)
	}
	if bobRead := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", bobToken, nil); bobRead.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant subscription read = %d, want 403", bobRead.Code)
	}
	_ = bobBizID

	// 5. Checkout idempotency & non-activation prior to verified webhook
	chkKey := "sub-chk-" + suffix
	chkRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/checkout", aliceToken, map[string]any{
		"planKey":    "pro",
		"totalCount": 12,
	}, map[string]string{"Idempotency-Key": chkKey})
	if chkRec.Code != http.StatusCreated {
		t.Fatalf("checkout = %d: %s", chkRec.Code, chkRec.Body.String())
	}
	var chkEnv subCheckoutEnvelope
	_ = json.Unmarshal(chkRec.Body.Bytes(), &chkEnv)
	providerSubID := chkEnv.Data.Checkout.SubscriptionID
	if chkEnv.Data.Subscription.Status != subscriptions.StatusCreated || providerSubID == "" {
		t.Fatalf("unexpected checkout response: %+v", chkEnv.Data)
	}

	// Idempotent replay
	chkReplay := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/checkout", aliceToken, map[string]any{
		"planKey":    "pro",
		"totalCount": 12,
	}, map[string]string{"Idempotency-Key": chkKey})
	if chkReplay.Code != http.StatusCreated {
		t.Fatalf("checkout replay = %d: %s", chkReplay.Code, chkReplay.Body.String())
	}
	var chkReplayEnv subCheckoutEnvelope
	_ = json.Unmarshal(chkReplay.Body.Bytes(), &chkReplayEnv)
	if chkReplayEnv.Data.Subscription.ID != chkEnv.Data.Subscription.ID {
		t.Fatalf("checkout idempotency returned different subscription ID")
	}

	// Idempotency conflict with different planKey
	chkConflict := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/checkout", aliceToken, map[string]any{
		"planKey":    "premium",
		"totalCount": 12,
	}, map[string]string{"Idempotency-Key": chkKey})
	if chkConflict.Code != http.StatusConflict {
		t.Fatalf("checkout idempotency conflict = %d, want 409", chkConflict.Code)
	}

	// Must still be effectively Free before webhook verification
	beforeWh := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", aliceToken, nil)
	var beforeWhEnv subSummaryEnvelope
	_ = json.Unmarshal(beforeWh.Body.Bytes(), &beforeWhEnv)
	if beforeWhEnv.Data.EffectivePlanKey != "free" || beforeWhEnv.Data.PendingCheckout == nil {
		t.Fatalf("expected effective free with pending checkout before webhook, got %+v", beforeWhEnv.Data)
	}

	// 6. Webhook signature verification, activation, duplicate replay, and out-of-order rejection
	nowUnix := time.Now().UTC().Unix()
	activatedBody, _ := json.Marshal(map[string]any{
		"event":      "subscription.activated",
		"created_at": nowUnix,
		"payload": map[string]any{
			"subscription": map[string]any{
				"entity": map[string]any{
					"id":            providerSubID,
					"customer_id":   "cust_test_1",
					"status":        "active",
					"total_count":   12,
					"paid_count":    1,
					"current_start": nowUnix,
					"current_end":   nowUnix + 30*86400,
				},
			},
			"payment": map[string]any{
				"entity": map[string]any{"id": "pay_test_1"},
			},
		},
	})

	// Reject bad signature
	if badSig := doRawSignedWebhook(t, handler, activatedBody, "bad_signature", "evt_bad_"+suffix); badSig.Code != http.StatusUnauthorized {
		t.Fatalf("bad webhook signature = %d, want 401", badSig.Code)
	}
	// Reject tampered payload with valid signature for original payload
	validSig := subscriptions.ComputeWebhookSignature(activatedBody, webhookSecret)
	if tampered := doRawSignedWebhook(t, handler, append(activatedBody, ' '), validSig, "evt_tamper_"+suffix); tampered.Code != http.StatusUnauthorized {
		t.Fatalf("tampered webhook body = %d, want 401", tampered.Code)
	}

	// Process valid activated webhook
	evtID := "evt_act_" + suffix
	whRec := doRawSignedWebhook(t, handler, activatedBody, validSig, evtID)
	if whRec.Code != http.StatusOK {
		t.Fatalf("valid activated webhook = %d: %s", whRec.Code, whRec.Body.String())
	}
	var whEnv webhookEnvelope
	_ = json.Unmarshal(whRec.Body.Bytes(), &whEnv)
	if whEnv.Data.Status != "processed" {
		t.Fatalf("expected processed webhook, got %+v", whEnv.Data)
	}

	// Duplicate webhook replay must be safe & idempotent
	whDup := doRawSignedWebhook(t, handler, activatedBody, validSig, evtID)
	if whDup.Code != http.StatusOK {
		t.Fatalf("duplicate webhook = %d: %s", whDup.Code, whDup.Body.String())
	}
	var whDupEnv webhookEnvelope
	_ = json.Unmarshal(whDup.Body.Bytes(), &whDupEnv)
	if whDupEnv.Data.Status != "duplicate" {
		t.Fatalf("expected duplicate status on replay, got %+v", whDupEnv.Data)
	}

	// Same event ID with a mutated payload must return 409 idempotency_conflict
	mutatedBody, _ := json.Marshal(map[string]any{
		"event":      "subscription.halted",
		"created_at": nowUnix,
		"payload": map[string]any{
			"subscription": map[string]any{
				"entity": map[string]any{"id": providerSubID, "status": "halted"},
			},
		},
	})
	mutatedSig := subscriptions.ComputeWebhookSignature(mutatedBody, webhookSecret)
	if whConflict := doRawSignedWebhook(t, handler, mutatedBody, mutatedSig, evtID); whConflict.Code != http.StatusConflict {
		t.Fatalf("same webhook eventId with different payload = %d, want 409", whConflict.Code)
	}

	// Older out-of-order authenticated event must be ignored without downgrading active subscription
	staleBody, _ := json.Marshal(map[string]any{
		"event":      "subscription.authenticated",
		"created_at": nowUnix - 60,
		"payload": map[string]any{
			"subscription": map[string]any{
				"entity": map[string]any{
					"id":     providerSubID,
					"status": "authenticated",
				},
			},
		},
	})
	staleSig := subscriptions.ComputeWebhookSignature(staleBody, webhookSecret)
	whStale := doRawSignedWebhook(t, handler, staleBody, staleSig, "evt_stale_"+suffix)
	if whStale.Code != http.StatusOK {
		t.Fatalf("stale webhook = %d: %s", whStale.Code, whStale.Body.String())
	}
	var whStaleEnv webhookEnvelope
	_ = json.Unmarshal(whStale.Body.Bytes(), &whStaleEnv)
	if whStaleEnv.Data.Status != "ignored" {
		t.Fatalf("expected ignored status on stale out-of-order webhook, got %+v", whStaleEnv.Data)
	}

	// Verify effective plan is now Pro, AI quota expanded to 200, and 3rd team invite succeeds
	afterWh := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/subscription", aliceToken, nil)
	var afterWhEnv subSummaryEnvelope
	_ = json.Unmarshal(afterWh.Body.Bytes(), &afterWhEnv)
	if afterWhEnv.Data.EffectivePlanKey != "pro" || afterWhEnv.Data.Subscription == nil || afterWhEnv.Data.Subscription.Status != subscriptions.StatusActive {
		t.Fatalf("expected active pro subscription after webhook, got %+v", afterWhEnv.Data)
	}
	if len(afterWhEnv.Data.History) < 2 || afterWhEnv.Data.History[0].PlanKey != "pro" || afterWhEnv.Data.History[0].PriceMinor != 49900 || afterWhEnv.Data.History[0].PaidCount != 1 {
		t.Fatalf("expected pro billing history row first, got %+v", afterWhEnv.Data.History)
	}

	aiUsageRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/assistant/usage", aliceToken, nil)
	if aiUsageRec.Code != http.StatusOK {
		t.Fatalf("GET /assistant/usage = %d: %s", aiUsageRec.Code, aiUsageRec.Body.String())
	}
	var aiUsageEnv struct {
		Data assistant.AssistantUsage `json:"data"`
	}
	_ = json.Unmarshal(aiUsageRec.Body.Bytes(), &aiUsageEnv)
	if aiUsageEnv.Data.PlanKey != "pro" || aiUsageEnv.Data.ActionLimit != 200 {
		t.Fatalf("expected assistant usage quota (pro, 200), got (%s, %d)", aiUsageEnv.Data.PlanKey, aiUsageEnv.Data.ActionLimit)
	}

	inv2After := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", aliceToken, map[string]string{
		"email": staff2Email,
		"role":  "staff",
	})
	if inv2After.Code != http.StatusCreated {
		t.Fatalf("invite staff2 on pro plan = %d: %s", inv2After.Code, inv2After.Body.String())
	}

	// Verify worker handles subscription.changed outbox event -> creates subscription_alert notification
	notifRepo := notifications.NewRepository(db.RawPool())
	notifProviders := notifications.NewProviderBundle(config.NotificationConfig{HTTPTimeout: 2 * time.Second}, true)
	notifService := notifications.NewService(notifRepo, notifProviders)
	w := outbox.NewWorker(outbox.NewPostgresStore(db.RawPool()), slog.New(slog.NewJSONHandler(io.Discard, nil)))
	notifService.RegisterOutboxHandlers(w)
	for i := 0; i < 10; i++ {
		processed, err := w.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("worker ProcessOnce: %v", err)
		}
		if processed == 0 {
			break
		}
	}

	// Verify subscription.changed outbox event was persisted (and handle it if a background container worker already consumed it)
	var outboxID, aggType, aggID, evType string
	var evPayload []byte
	if err := db.RawPool().QueryRow(context.Background(), `
		SELECT id, aggregate_type, aggregate_id, event_type, payload
		FROM outbox_events
		WHERE business_id = $1 AND event_type = 'subscription.changed'
		ORDER BY created_at DESC
		LIMIT 1
	`, aliceBizID).Scan(&outboxID, &aggType, &aggID, &evType, &evPayload); err != nil {
		t.Fatalf("expected subscription.changed outbox event: %v", err)
	}
	if err := notifService.HandleSubscriptionChanged(context.Background(), outbox.Event{
		ID:            outboxID,
		BusinessID:    aliceBizID,
		AggregateType: aggType,
		AggregateID:   aggID,
		EventType:     evType,
		Payload:       evPayload,
	}); err != nil {
		t.Fatalf("HandleSubscriptionChanged: %v", err)
	}

	notifList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notifications?category=system", aliceToken, nil)
	if notifList.Code != http.StatusOK {
		t.Fatalf("list system notifications = %d: %s", notifList.Code, notifList.Body.String())
	}
	var notifListEnv struct {
		Data struct {
			Notifications []notifications.Notification `json:"notifications"`
		} `json:"data"`
	}
	_ = json.Unmarshal(notifList.Body.Bytes(), &notifListEnv)
	var sawSubAlert bool
	for _, n := range notifListEnv.Data.Notifications {
		if n.Type == notifications.TypeSubscription {
			sawSubAlert = true
		}
	}
	if !sawSubAlert {
		t.Fatalf("expected subscription_alert notification from outbox event, got %+v", notifListEnv.Data.Notifications)
	}

	// 7. Cancel at period end (with If-Match check), then immediate cancel -> falls back to Free
	if staleCancel := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/cancel", aliceToken, map[string]any{
		"cancelAtPeriodEnd": true,
	}, map[string]string{"If-Match": `"999"`}); staleCancel.Code != http.StatusConflict {
		t.Fatalf("stale cancel If-Match = %d, want 409", staleCancel.Code)
	}

	cancelPeriodEnd := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/cancel", aliceToken, map[string]any{
		"cancelAtPeriodEnd": true,
		"reason":            "Switching billing cadence",
	}, map[string]string{
		"If-Match":        fmt.Sprintf(`"%d"`, afterWhEnv.Data.Subscription.Version),
		"Idempotency-Key": "cancel-end-" + suffix,
	})
	if cancelPeriodEnd.Code != http.StatusOK {
		t.Fatalf("cancel at period end = %d: %s", cancelPeriodEnd.Code, cancelPeriodEnd.Body.String())
	}
	var cpeEnv subSummaryEnvelope
	_ = json.Unmarshal(cancelPeriodEnd.Body.Bytes(), &cpeEnv)
	if cpeEnv.Data.EffectivePlanKey != "pro" || cpeEnv.Data.Subscription == nil || !cpeEnv.Data.Subscription.CancelAtPeriodEnd {
		t.Fatalf("expected active pro with cancelAtPeriodEnd=true, got %+v", cpeEnv.Data)
	}

	cancelNow := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/subscription/cancel", aliceToken, map[string]any{
		"cancelAtPeriodEnd": false,
	})
	if cancelNow.Code != http.StatusOK {
		t.Fatalf("immediate cancel = %d: %s", cancelNow.Code, cancelNow.Body.String())
	}
	var cnowEnv subSummaryEnvelope
	_ = json.Unmarshal(cancelNow.Body.Bytes(), &cnowEnv)
	if cnowEnv.Data.EffectivePlanKey != "free" {
		t.Fatalf("expected fallback to free after immediate cancel, got %+v", cnowEnv.Data)
	}

	// 8. Reconciliation job transitions delayed 'created' checkout to 'active'
	t.Run("Worker Subscription Reconciliation", func(t *testing.T) {
		chk2 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bobBizID+"/subscription/checkout", bobToken, map[string]any{
			"planKey": "premium",
		})
		if chk2.Code != http.StatusCreated {
			t.Fatalf("bob checkout = %d: %s", chk2.Code, chk2.Body.String())
		}
		var chk2Env subCheckoutEnvelope
		_ = json.Unmarshal(chk2.Body.Bytes(), &chk2Env)
		bobProviderSubID := chk2Env.Data.Checkout.SubscriptionID

		reconcileClient := &stubReconcileRazorpayClient{
			targetID: bobProviderSubID,
			status:   "active",
		}
		reconcileSvc := subscriptions.NewService(
			subscriptions.NewRepository(db.RawPool()),
			config.RazorpayConfig{WebhookSecret: webhookSecret},
			config.AIConfig{MonthlyActionLimit: 25, ProMonthlyActionLimit: 200, PremiumMonthlyLimit: 1000},
			true,
			subscriptions.ServiceOptions{Client: reconcileClient},
		)
		updated, err := reconcileSvc.ReconcileSubscriptions(context.Background(), 25)
		if err != nil {
			t.Fatalf("ReconcileSubscriptions() error = %v", err)
		}
		if updated == 0 {
			t.Fatalf("expected at least 1 subscription reconciled")
		}

		bobSub := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bobBizID+"/subscription", bobToken, nil)
		var bobSubEnv subSummaryEnvelope
		_ = json.Unmarshal(bobSub.Body.Bytes(), &bobSubEnv)
		if bobSubEnv.Data.EffectivePlanKey != "premium" || bobSubEnv.Data.Subscription.Status != subscriptions.StatusActive {
			t.Fatalf("expected bob subscription reconciled to active premium, got %+v", bobSubEnv.Data)
		}
	})

	// 9. Invoice & WhatsApp plan limit enforcement + concurrency + rollback safety
	t.Run("Invoice & WhatsApp Quota Enforcement, Concurrency, and Rollback", func(t *testing.T) {
		charlieEmail := fmt.Sprintf("charlie_sub_%s@example.com", suffix)
		charlieToken, charlieBizID := registerUser(charlieEmail, "Charlie Limits", "Charlie Store")

		// Seed a test-only restricted plan in DB so shared plans stay untouched
		testPlanKey := "test_cap_" + suffix
		testPlanID := uuid.NewString()
		_, err := db.RawPool().Exec(context.Background(), `
			INSERT INTO plans (id, plan_key, name, description, billing_interval, price_minor, currency, provider, entitlements, is_active, sort_order)
			VALUES ($1, $2, 'Test Cap', 'Test capped plan', 'month', 1000, 'INR', 'internal',
			        '{"monthlyInvoicesLimit":2,"monthlyAiActionsLimit":5,"maxTeamMembers":2,"monthlyWhatsappLimit":1,"whatsappEnabled":true,"aiReportsEnabled":false,"advancedAnalyticsEnabled":true,"teamManagementEnabled":false}'::jsonb,
			        FALSE, 99)
		`, testPlanID, testPlanKey)
		if err != nil {
			t.Fatalf("insert test plan: %v", err)
		}
		defer func() {
			_, _ = db.RawPool().Exec(context.Background(), `DELETE FROM subscriptions WHERE plan_id = $1`, testPlanID)
			_, _ = db.RawPool().Exec(context.Background(), `DELETE FROM plans WHERE id = $1`, testPlanID)
		}()

		_, err = db.RawPool().Exec(context.Background(), `
			UPDATE subscriptions
			SET plan_id = $1, plan_key = $2, updated_at = NOW()
			WHERE business_id = $3 AND status = 'active'
		`, testPlanID, testPlanKey, charlieBizID)
		if err != nil {
			t.Fatalf("assign test plan to charlie: %v", err)
		}

		// Create customer + product (initialStock = 3)
		custRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/customers", charlieToken, map[string]any{
			"name":  "Limited Buyer",
			"phone": "+919876500001",
		})
		var custEnv customerEnvelope
		_ = json.Unmarshal(custRec.Body.Bytes(), &custEnv)
		prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/products", charlieToken, map[string]any{
			"name":           "Cap Item",
			"sku":            "CAP-" + suffix,
			"salePriceMinor": 10000,
			"costPriceMinor": 5000,
			"initialStock":   3,
		})
		var prodEnv productEnvelope
		_ = json.Unmarshal(prodRec.Body.Bytes(), &prodEnv)

		createDraft := func(qty int) string {
			r := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices", charlieToken, map[string]any{
				"customerId": custEnv.Data.ID,
				"items":      []map[string]any{{"productId": prodEnv.Data.ID, "quantity": qty}},
			})
			if r.Code != http.StatusCreated {
				t.Fatalf("create draft = %d: %s", r.Code, r.Body.String())
			}
			var invEnv invoiceEnvelope
			_ = json.Unmarshal(r.Body.Bytes(), &invEnv)
			return invEnv.Data.ID
		}

		// Failed issue due to insufficient stock (qty 10 > 3) MUST roll back usage_counters!
		failDraftID := createDraft(10)
		if issueFail := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices/"+failDraftID+"/issue", charlieToken, nil); issueFail.Code != http.StatusConflict {
			t.Fatalf("expected 409 insufficient_stock, got %d: %s", issueFail.Code, issueFail.Body.String())
		}

		// Issue 1st invoice (qty 1) succeeds (1/2 consumed)
		inv1ID := createDraft(1)
		if issue1 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices/"+inv1ID+"/issue", charlieToken, nil); issue1.Code != http.StatusOK {
			t.Fatalf("issue inv1 = %d: %s", issue1.Code, issue1.Body.String())
		}

		// Concurrent issue of 2 drafts when 1 slot remains -> exactly 1 succeeds (200) and 1 fails (403)
		dA := createDraft(1)
		dB := createDraft(1)
		var wg sync.WaitGroup
		codes := make(chan int, 2)
		for _, id := range []string{dA, dB} {
			wg.Add(1)
			go func(invID string) {
				defer wg.Done()
				res := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices/"+invID+"/issue", charlieToken, nil)
				codes <- res.Code
			}(id)
		}
		wg.Wait()
		close(codes)
		var okCnt, forbiddenCnt int
		for c := range codes {
			switch c {
			case http.StatusOK:
				okCnt++
			case http.StatusForbidden:
				forbiddenCnt++
			default:
				t.Fatalf("unexpected concurrent issue code %d", c)
			}
		}
		if okCnt != 1 || forbiddenCnt != 1 {
			t.Fatalf("expected 1 ok + 1 forbidden on concurrent quota race, got ok=%d forbidden=%d", okCnt, forbiddenCnt)
		}

		// Creating a new invoice when 2/2 issued returns 403 plan_limit_exceeded, while reading existing invoices still works
		overCreate := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices", charlieToken, map[string]any{
			"customerId": custEnv.Data.ID,
			"items":      []map[string]any{{"productId": prodEnv.Data.ID, "quantity": 1}},
		})
		if overCreate.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on invoice creation over limit, got %d: %s", overCreate.Code, overCreate.Body.String())
		}
		if readInv := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+charlieBizID+"/invoices/"+inv1ID, charlieToken, nil); readInv.Code != http.StatusOK {
			t.Fatalf("existing invoice read must remain accessible when over quota, got %d", readInv.Code)
		}

		// WhatsApp quota = 1: first share succeeds, second share or reminder hits 403
		wa1 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/invoices/"+inv1ID+"/share", charlieToken, map[string]string{
			"channel": "whatsapp",
		})
		if wa1.Code != http.StatusOK {
			t.Fatalf("first whatsapp share = %d: %s", wa1.Code, wa1.Body.String())
		}
		wa2 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+charlieBizID+"/payment-reminders", charlieToken, map[string]any{
			"invoiceId": inv1ID,
			"channel":   "whatsapp",
		})
		if wa2.Code != http.StatusForbidden {
			t.Fatalf("second whatsapp reminder over quota = %d, want 403: %s", wa2.Code, wa2.Body.String())
		}

		// Disable whatsappEnabled on test plan -> PATCH /notification-preferences {whatsappEnabled: true} returns 403 plan_upgrade_required
		_, err = db.RawPool().Exec(context.Background(), `
			UPDATE plans
			SET entitlements = jsonb_set(entitlements, '{whatsappEnabled}', 'false'::jsonb)
			WHERE id = $1
		`, testPlanID)
		if err != nil {
			t.Fatalf("disable whatsappEnabled on test plan: %v", err)
		}
		prefWa := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+charlieBizID+"/notification-preferences", charlieToken, map[string]any{
			"whatsappEnabled": true,
		})
		if prefWa.Code != http.StatusForbidden {
			t.Fatalf("enabling whatsapp when excluded from plan = %d, want 403: %s", prefWa.Code, prefWa.Body.String())
		}
	})
}

type stubReconcileRazorpayClient struct {
	targetID string
	status   string
}

func (c *stubReconcileRazorpayClient) KeyID() string { return "rzp_test_reconcile" }

func (c *stubReconcileRazorpayClient) CreateSubscription(context.Context, subscriptions.CreateRazorpaySubscriptionRequest) (subscriptions.RazorpaySubscription, error) {
	return subscriptions.RazorpaySubscription{}, nil
}

func (c *stubReconcileRazorpayClient) FetchSubscription(_ context.Context, id string) (subscriptions.RazorpaySubscription, error) {
	if id == c.targetID {
		return subscriptions.RazorpaySubscription{
			ID:           id,
			Status:       c.status,
			PaidCount:    1,
			CurrentStart: time.Now().UTC().Unix(),
			CurrentEnd:   time.Now().UTC().Add(30 * 24 * time.Hour).Unix(),
		}, nil
	}
	return subscriptions.RazorpaySubscription{ID: id, Status: "created"}, nil
}

func (c *stubReconcileRazorpayClient) CancelSubscription(_ context.Context, id string, _ bool) (subscriptions.RazorpaySubscription, error) {
	return subscriptions.RazorpaySubscription{ID: id, Status: "cancelled"}, nil
}
