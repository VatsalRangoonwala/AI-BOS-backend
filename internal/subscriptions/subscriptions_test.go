package subscriptions_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestVerifyWebhookSignature(t *testing.T) {
	t.Parallel()

	body := []byte(`{"event":"subscription.activated","payload":{"subscription":{"entity":{"id":"sub_123"}}}}`)
	secret := "whsec_test_secret_123"
	sig := subscriptions.ComputeWebhookSignature(body, secret)

	if !subscriptions.VerifyWebhookSignature(body, sig, secret) {
		t.Fatal("expected valid signature to verify")
	}
	if !subscriptions.VerifyWebhookSignature(body, strings.ToUpper(sig), secret) {
		t.Fatal("expected uppercase hex signature to verify")
	}
	if subscriptions.VerifyWebhookSignature([]byte(`{"event":"subscription.halted"}`), sig, secret) {
		t.Fatal("expected tampered body to fail verification")
	}
	if subscriptions.VerifyWebhookSignature(body, sig, "") {
		t.Fatal("expected empty secret to fail verification")
	}
	if subscriptions.VerifyWebhookSignature(body, "", secret) {
		t.Fatal("expected empty signature to fail verification")
	}
}

func TestHTTPRazorpayClient(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "rzp_test_key" || pass != "rzp_test_secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["plan_id"] == "plan_bad" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"description":"invalid plan"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"sub_abc123","entity":"subscription","plan_id":"plan_pro","status":"created","total_count":12,"paid_count":0,"short_url":"https://rzp.io/i/sub_abc123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/sub_abc123":
			_, _ = w.Write([]byte(`{"id":"sub_abc123","entity":"subscription","plan_id":"plan_pro","status":"active","total_count":12,"paid_count":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/sub_abc123/cancel":
			_, _ = w.Write([]byte(`{"id":"sub_abc123","entity":"subscription","status":"active"}`))
		case r.URL.Path == "/v1/subscriptions/sub_500":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := subscriptions.NewHTTPRazorpayClient(server.URL+"/v1", "rzp_test_key", "rzp_test_secret", server.Client())
	created, err := client.CreateSubscription(context.Background(), subscriptions.CreateRazorpaySubscriptionRequest{
		PlanID:     "plan_pro",
		TotalCount: 12,
		Notes:      map[string]string{"business_id": "biz-1"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription() error = %v", err)
	}
	if created.ID != "sub_abc123" || created.ShortURL != "https://rzp.io/i/sub_abc123" {
		t.Fatalf("unexpected created subscription: %+v", created)
	}

	fetched, err := client.FetchSubscription(context.Background(), "sub_abc123")
	if err != nil || fetched.Status != "active" || fetched.PaidCount != 1 {
		t.Fatalf("FetchSubscription() = %+v, err = %v", fetched, err)
	}

	if _, err := client.CancelSubscription(context.Background(), "sub_abc123", true); err != nil {
		t.Fatalf("CancelSubscription() error = %v", err)
	}

	_, badErr := client.CreateSubscription(context.Background(), subscriptions.CreateRazorpaySubscriptionRequest{PlanID: "plan_bad"})
	if !errors.Is(badErr, subscriptions.ErrBillingProviderRejected) {
		t.Fatalf("expected ErrBillingProviderRejected, got %v", badErr)
	}

	_, err500 := client.FetchSubscription(context.Background(), "sub_500")
	if !errors.Is(err500, subscriptions.ErrBillingProviderUnavailable) {
		t.Fatalf("expected ErrBillingProviderUnavailable, got %v", err500)
	}
	if strings.Contains(err500.Error(), "rzp_test_secret") {
		t.Fatalf("provider error leaked secret: %v", err500)
	}
}

type fakeStore struct {
	plans            map[string]subscriptions.Plan
	effectivePlanKey string
	effectiveStatus  subscriptions.SubscriptionStatus
	memberCount      int
	invoicesUsed     int
	checkoutCache    map[string]*subscriptions.CheckoutResult
	checkoutHashes   map[string]string
	reconcileList    []subscriptions.Subscription
	reconciled       []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		plans: map[string]subscriptions.Plan{
			"free": {
				ID:       uuid.NewString(),
				PlanKey:  "free",
				Name:     "Free",
				IsActive: true,
				Entitlements: subscriptions.PlanEntitlements{
					MonthlyInvoicesLimit:     2,
					MonthlyAIActionsLimit:    25,
					MaxTeamMembers:           2,
					MonthlyWhatsappLimit:     1,
					WhatsAppEnabled:          true,
					AdvancedAnalyticsEnabled: true,
				},
			},
			"pro": {
				ID:       uuid.NewString(),
				PlanKey:  "pro",
				Name:     "Pro",
				IsActive: true,
				Entitlements: subscriptions.PlanEntitlements{
					MonthlyInvoicesLimit:     -1,
					MonthlyAIActionsLimit:    200,
					MaxTeamMembers:           5,
					MonthlyWhatsappLimit:     100,
					WhatsAppEnabled:          true,
					AIReportsEnabled:         true,
					AdvancedAnalyticsEnabled: true,
					TeamManagementEnabled:    true,
				},
			},
		},
		effectivePlanKey: "free",
		effectiveStatus:  subscriptions.StatusActive,
		checkoutCache:    make(map[string]*subscriptions.CheckoutResult),
		checkoutHashes:   make(map[string]string),
	}
}

func (f *fakeStore) ListPlans(context.Context) ([]subscriptions.Plan, error) {
	return []subscriptions.Plan{f.plans["free"], f.plans["pro"]}, nil
}

func (f *fakeStore) GetPlanByKey(_ context.Context, key string) (*subscriptions.Plan, error) {
	p, ok := f.plans[key]
	if !ok {
		return nil, subscriptions.ErrPlanNotFound
	}
	return &p, nil
}

func (f *fakeStore) GetEffectivePlanTx(context.Context, pgx.Tx, string) (subscriptions.Plan, error) {
	return f.plans[f.effectivePlanKey], nil
}

func (f *fakeStore) GetEffectivePlanAndSubscription(context.Context, string) (subscriptions.Plan, *subscriptions.Subscription, *subscriptions.Subscription, error) {
	p := f.plans[f.effectivePlanKey]
	sub := &subscriptions.Subscription{
		ID:      uuid.NewString(),
		PlanKey: f.effectivePlanKey,
		Status:  f.effectiveStatus,
	}
	return p, sub, nil, nil
}

func (f *fakeStore) GetSubscriptionSummary(context.Context, string, time.Time) (*subscriptions.SubscriptionSummary, error) {
	p := f.plans[f.effectivePlanKey]
	return &subscriptions.SubscriptionSummary{
		EffectivePlanKey: p.PlanKey,
		Plan:             p,
		Entitlements:     p.Entitlements,
	}, nil
}

func (f *fakeStore) CheckCheckoutIdempotency(_ context.Context, _ string, key, reqHash string) (*subscriptions.CheckoutResult, bool, error) {
	res, ok := f.checkoutCache[key]
	if !ok {
		return nil, false, nil
	}
	if f.checkoutHashes[key] != reqHash {
		return nil, false, subscriptions.ErrIdempotencyConflict
	}
	return res, true, nil
}

func (f *fakeStore) CheckCancelIdempotency(context.Context, string, string, string) (*subscriptions.SubscriptionSummary, bool, error) {
	return nil, false, nil
}

func (f *fakeStore) SaveCheckoutSubscription(_ context.Context, bizID, _ string, plan subscriptions.Plan, providerSub subscriptions.RazorpaySubscription, keyID string, idemKey *string, reqHash string, _ subscriptions.RequestMeta) (*subscriptions.CheckoutResult, error) {
	res := &subscriptions.CheckoutResult{
		Subscription: subscriptions.Subscription{
			ID:                     uuid.NewString(),
			BusinessID:             bizID,
			PlanID:                 plan.ID,
			PlanKey:                plan.PlanKey,
			Provider:               "razorpay",
			ProviderSubscriptionID: &providerSub.ID,
			Status:                 subscriptions.StatusCreated,
		},
		Plan: plan,
		Checkout: subscriptions.CheckoutPayload{
			Provider:       "razorpay",
			KeyID:          &keyID,
			SubscriptionID: providerSub.ID,
			ShortURL:       &providerSub.ShortURL,
		},
	}
	if idemKey != nil && *idemKey != "" {
		f.checkoutCache[*idemKey] = res
		f.checkoutHashes[*idemKey] = reqHash
	}
	return res, nil
}

func (f *fakeStore) GetCancelableSubscription(context.Context, string, *int) (*subscriptions.Subscription, error) {
	return nil, subscriptions.ErrNoActivePaidSubscription
}

func (f *fakeStore) ApplyCancellation(context.Context, string, string, string, bool, *int, *string, *string, string, subscriptions.RequestMeta) error {
	return nil
}

func (f *fakeStore) SaveCancelIdempotency(context.Context, string, string, string, string, *subscriptions.SubscriptionSummary) error {
	return nil
}

func (f *fakeStore) ProcessWebhookEvent(_ context.Context, ev subscriptions.ParsedWebhookEvent, _ subscriptions.RequestMeta) (*subscriptions.WebhookResult, error) {
	active := "active"
	return &subscriptions.WebhookResult{
		Status:             "processed",
		EventID:            ev.ExternalEventID,
		EventType:          ev.EventType,
		SubscriptionStatus: &active,
	}, nil
}

func (f *fakeStore) ListSubscriptionsForReconciliation(context.Context, int) ([]subscriptions.Subscription, error) {
	return f.reconcileList, nil
}

func (f *fakeStore) ApplyReconciledSubscription(_ context.Context, subID string, providerSub subscriptions.RazorpaySubscription) (bool, error) {
	f.reconciled = append(f.reconciled, subID+":"+providerSub.Status)
	return true, nil
}

func (f *fakeStore) CountActiveAndInvitedMembers(context.Context, string) (int, error) {
	return f.memberCount, nil
}

func (f *fakeStore) CheckMetricAllowance(_ context.Context, _ string, metric string, limit int, planKey, feature, message string) error {
	if limit >= 0 && metric == subscriptions.MetricInvoicesIssued && f.invoicesUsed >= limit {
		return subscriptions.NewPlanLimitError(planKey, feature, message, limit, f.invoicesUsed)
	}
	return nil
}

func (f *fakeStore) CheckMetricAllowanceTx(ctx context.Context, _ pgx.Tx, businessID, metric string, limit int, planKey, feature, message string) error {
	return f.CheckMetricAllowance(ctx, businessID, metric, limit, planKey, feature, message)
}

func (f *fakeStore) ConsumeMetricUsageTx(context.Context, pgx.Tx, string, string, string, int, string, string, string) error {
	return nil
}

func (f *fakeStore) ConsumeMetricUsage(context.Context, string, string, int, string, string, string) error {
	return nil
}

type stubRazorpayClient struct {
	createCalls atomic.Int32
	fetchStatus string
}

func (c *stubRazorpayClient) KeyID() string { return "rzp_test_stub" }

func (c *stubRazorpayClient) CreateSubscription(_ context.Context, req subscriptions.CreateRazorpaySubscriptionRequest) (subscriptions.RazorpaySubscription, error) {
	c.createCalls.Add(1)
	return subscriptions.RazorpaySubscription{
		ID:         "sub_stub_" + req.PlanID,
		PlanID:     req.PlanID,
		Status:     "created",
		TotalCount: req.TotalCount,
		ShortURL:   "https://rzp.local/sub_stub",
	}, nil
}

func (c *stubRazorpayClient) FetchSubscription(_ context.Context, id string) (subscriptions.RazorpaySubscription, error) {
	return subscriptions.RazorpaySubscription{
		ID:     id,
		Status: c.fetchStatus,
	}, nil
}

func (c *stubRazorpayClient) CancelSubscription(_ context.Context, id string, _ bool) (subscriptions.RazorpaySubscription, error) {
	return subscriptions.RazorpaySubscription{ID: id, Status: "cancelled"}, nil
}

func TestServiceCheckoutIdempotencyEntitlementsAndReconcile(t *testing.T) {
	t.Parallel()

	store := newFakeStore()
	client := &stubRazorpayClient{fetchStatus: "active"}
	svc := subscriptions.NewService(store, config.RazorpayConfig{
		WebhookSecret: "whsec_unit_123",
		ProPlanID:     "plan_rzp_pro",
	}, config.AIConfig{
		MonthlyActionLimit:    25,
		ProMonthlyActionLimit: 200,
		PremiumMonthlyLimit:   1000,
	}, true, subscriptions.ServiceOptions{
		Client: client,
	})

	ctx := context.Background()
	bizID := uuid.NewString()
	userID := uuid.NewString()

	// Free plan cannot be checked out
	if _, err := svc.CreateCheckout(ctx, bizID, userID, subscriptions.CheckoutInput{PlanKey: "free"}, subscriptions.RequestMeta{}); !errors.Is(err, subscriptions.ErrPlanNotSubscribable) {
		t.Fatalf("expected ErrPlanNotSubscribable, got %v", err)
	}

	// Idempotent checkout calls Razorpay once
	key := "chk-1"
	res1, err := svc.CreateCheckout(ctx, bizID, userID, subscriptions.CheckoutInput{
		PlanKey:        "pro",
		IdempotencyKey: &key,
	}, subscriptions.RequestMeta{})
	if err != nil {
		t.Fatalf("CreateCheckout #1 error = %v", err)
	}
	res2, err := svc.CreateCheckout(ctx, bizID, userID, subscriptions.CheckoutInput{
		PlanKey:        "pro",
		IdempotencyKey: &key,
	}, subscriptions.RequestMeta{})
	if err != nil {
		t.Fatalf("CreateCheckout #2 error = %v", err)
	}
	if res1.Checkout.SubscriptionID != res2.Checkout.SubscriptionID || client.createCalls.Load() != 1 {
		t.Fatalf("expected idempotent replay with 1 provider call, got calls=%d", client.createCalls.Load())
	}

	// Entitlement checks (non-tx and tx paths)
	store.effectivePlanKey = "free"
	store.invoicesUsed = 2
	if err := svc.CheckInvoiceCreationAllowed(ctx, bizID); !errors.Is(err, subscriptions.ErrPlanLimitExceeded) {
		t.Fatalf("expected invoice plan limit exceeded on free, got %v", err)
	}
	if err := svc.CheckInvoiceCreationAllowedTx(ctx, nil, bizID); !errors.Is(err, subscriptions.ErrPlanLimitExceeded) {
		t.Fatalf("expected tx invoice plan limit exceeded on free, got %v", err)
	}
	store.memberCount = 2
	if err := svc.CheckTeamInviteAllowed(ctx, bizID); !errors.Is(err, subscriptions.ErrPlanLimitExceeded) {
		t.Fatalf("expected team member limit exceeded on free, got %v", err)
	}

	// Switching effective plan to Pro unlocks unlimited invoices, 5 team seats, and 200 AI actions
	store.effectivePlanKey = "pro"
	if err := svc.CheckInvoiceCreationAllowed(ctx, bizID); err != nil {
		t.Fatalf("pro plan should allow unlimited invoices, got %v", err)
	}
	if err := svc.CheckInvoiceCreationAllowedTx(ctx, nil, bizID); err != nil {
		t.Fatalf("pro plan should allow unlimited invoices in tx check, got %v", err)
	}
	if err := svc.CheckTeamInviteAllowed(ctx, bizID); err != nil {
		t.Fatalf("pro plan should allow 3rd team member, got %v", err)
	}
	planKey, limit, _ := svc.ResolveAIQuota(ctx, bizID)
	if planKey != "pro" || limit != 200 {
		t.Fatalf("ResolveAIQuota() = (%q, %d), want (pro, 200)", planKey, limit)
	}

	// Reconciliation processes pending provider subscriptions
	subID := uuid.NewString()
	provSubID := "sub_delay_1"
	store.reconcileList = []subscriptions.Subscription{{
		ID:                     subID,
		BusinessID:             bizID,
		ProviderSubscriptionID: &provSubID,
		Status:                 subscriptions.StatusCreated,
	}}
	updated, err := svc.ReconcileSubscriptions(ctx, 10)
	if err != nil || updated != 1 || len(store.reconciled) != 1 {
		t.Fatalf("ReconcileSubscriptions() = (%d, %v), reconciled=%v", updated, err, store.reconciled)
	}
}
