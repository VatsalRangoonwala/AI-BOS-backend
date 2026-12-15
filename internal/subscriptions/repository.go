package subscriptions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

func (r *Repository) ListPlans(ctx context.Context) ([]Plan, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, plan_key, name, description, billing_interval, price_minor, currency,
		       provider, provider_plan_id, entitlements, is_active
		FROM plans
		WHERE is_active = TRUE
		ORDER BY sort_order ASC, price_minor ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list plans: %w", err)
	}
	defer rows.Close()

	plans := make([]Plan, 0, 3)
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan plan: %w", err)
		}
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

func (r *Repository) GetPlanByKey(ctx context.Context, planKey string) (*Plan, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, plan_key, name, description, billing_interval, price_minor, currency,
		       provider, provider_plan_id, entitlements, is_active
		FROM plans
		WHERE plan_key = $1
	`, strings.ToLower(strings.TrimSpace(planKey)))

	p, err := scanPlan(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPlanNotFound
		}
		return nil, fmt.Errorf("get plan by key: %w", err)
	}
	return &p, nil
}

func (r *Repository) GetEffectivePlanTx(ctx context.Context, tx pgx.Tx, businessID string) (Plan, error) {
	return getEffectivePlanWithQuery(ctx, tx, businessID)
}

func getEffectivePlanWithQuery(ctx context.Context, q queryRower, businessID string) (Plan, error) {
	row := q.QueryRow(ctx, `
		SELECT p.id, p.plan_key, p.name, p.description, p.billing_interval, p.price_minor, p.currency,
		       p.provider, p.provider_plan_id, p.entitlements, p.is_active
		FROM subscriptions s
		INNER JOIN plans p ON p.id = s.plan_id
		WHERE s.business_id = $1 AND s.status IN ('active', 'pending')
		ORDER BY s.created_at DESC
		LIMIT 1
	`, businessID)
	p, err := scanPlan(row)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Plan{}, fmt.Errorf("get effective plan: %w", err)
	}
	freeRow := q.QueryRow(ctx, `
		SELECT id, plan_key, name, description, billing_interval, price_minor, currency,
		       provider, provider_plan_id, entitlements, is_active
		FROM plans
		WHERE plan_key = 'free'
	`)
	p, err = scanPlan(freeRow)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Plan{}, ErrPlanNotFound
		}
		return Plan{}, fmt.Errorf("get fallback free plan: %w", err)
	}
	return p, nil
}

func (r *Repository) GetEffectivePlanAndSubscription(ctx context.Context, businessID string) (Plan, *Subscription, *Subscription, error) {
	var liveSub *Subscription
	liveRow := r.pool.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE business_id = $1 AND status IN ('authenticated', 'active', 'pending', 'halted')
		ORDER BY created_at DESC
		LIMIT 1
	`, businessID)
	sub, err := scanSubscription(liveRow)
	if err == nil {
		liveSub = &sub
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Plan{}, nil, nil, fmt.Errorf("get live subscription: %w", err)
	}

	var pendingCheckout *Subscription
	pendingRow := r.pool.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE business_id = $1 AND provider = 'razorpay' AND status IN ('created', 'authenticated')
		ORDER BY created_at DESC
		LIMIT 1
	`, businessID)
	pend, err := scanSubscription(pendingRow)
	if err == nil {
		if liveSub == nil || pend.ID != liveSub.ID {
			pendingCheckout = &pend
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Plan{}, nil, nil, fmt.Errorf("get pending checkout: %w", err)
	}

	if liveSub == nil {
		latestRow := r.pool.QueryRow(ctx, `
			SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
			       provider_subscription_id, provider_payment_id, checkout_url, status,
			       total_count, paid_count, current_period_start, current_period_end,
			       cancel_at_period_end, cancelled_at, last_webhook_event_at,
			       version, created_at, updated_at
			FROM subscriptions
			WHERE business_id = $1
			ORDER BY created_at DESC
			LIMIT 1
		`, businessID)
		latest, latestErr := scanSubscription(latestRow)
		if latestErr == nil {
			liveSub = &latest
		} else if !errors.Is(latestErr, pgx.ErrNoRows) {
			return Plan{}, nil, nil, fmt.Errorf("get latest subscription: %w", latestErr)
		}
	}

	effectiveKey := string(PlanFree)
	if liveSub != nil && liveSub.Status.GrantsPaidEntitlements() {
		effectiveKey = liveSub.PlanKey
	}
	plan, err := r.GetPlanByKey(ctx, effectiveKey)
	if err != nil {
		if effectiveKey != string(PlanFree) {
			plan, err = r.GetPlanByKey(ctx, string(PlanFree))
		}
		if err != nil {
			return Plan{}, nil, nil, err
		}
	}
	return *plan, liveSub, pendingCheckout, nil
}

func (r *Repository) GetSubscriptionSummary(ctx context.Context, businessID string, now time.Time) (*SubscriptionSummary, error) {
	plan, liveSub, pending, err := r.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return nil, err
	}

	periodKey := CurrentPeriodKey(now)
	invoicesUsed, err := r.getUsageCounter(ctx, businessID, MetricInvoicesIssued, periodKey)
	if err != nil {
		return nil, err
	}
	waUsed, err := r.getUsageCounter(ctx, businessID, MetricWhatsAppMessages, periodKey)
	if err != nil {
		return nil, err
	}
	aiUsed, err := r.getAIAssistantActionsUsed(ctx, businessID, periodKey)
	if err != nil {
		return nil, err
	}
	teamMembersCount, err := r.CountActiveAndInvitedMembers(ctx, businessID)
	if err != nil {
		return nil, err
	}
	history, err := r.ListBillingHistory(ctx, businessID, 20)
	if err != nil {
		return nil, err
	}

	return &SubscriptionSummary{
		EffectivePlanKey: plan.PlanKey,
		Subscription:     liveSub,
		PendingCheckout:  pending,
		Plan:             plan,
		Entitlements:     plan.Entitlements,
		Usage: UsageSnapshot{
			PeriodKey:        periodKey,
			InvoicesIssued:   buildUsageMetric(MetricInvoicesIssued, invoicesUsed, plan.Entitlements.MonthlyInvoicesLimit),
			AIActions:        buildUsageMetric(MetricAIActions, aiUsed, plan.Entitlements.MonthlyAIActionsLimit),
			WhatsAppMessages: buildUsageMetric(MetricWhatsAppMessages, waUsed, plan.Entitlements.MonthlyWhatsappLimit),
			TeamMembers:      buildUsageMetric("team_members", teamMembersCount, plan.Entitlements.MaxTeamMembers),
		},
		History: history,
	}, nil
}

func (r *Repository) ListBillingHistory(ctx context.Context, businessID string, limit int) ([]BillingHistoryItem, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := r.pool.Query(ctx, `
		SELECT s.id, s.plan_key, p.name, p.billing_interval, p.price_minor, p.currency,
		       s.provider, s.provider_subscription_id, s.provider_payment_id, s.status,
		       s.paid_count, s.total_count, s.current_period_start, s.current_period_end,
		       s.cancel_at_period_end, s.cancelled_at, s.created_at
		FROM subscriptions s
		INNER JOIN plans p ON p.id = s.plan_id
		WHERE s.business_id = $1
		ORDER BY s.created_at DESC
		LIMIT $2
	`, businessID, limit)
	if err != nil {
		return nil, fmt.Errorf("list billing history: %w", err)
	}
	defer rows.Close()

	history := make([]BillingHistoryItem, 0)
	for rows.Next() {
		var item BillingHistoryItem
		var statusStr string
		if scanErr := rows.Scan(
			&item.ID,
			&item.PlanKey,
			&item.PlanName,
			&item.BillingInterval,
			&item.PriceMinor,
			&item.Currency,
			&item.Provider,
			&item.ProviderSubscriptionID,
			&item.ProviderPaymentID,
			&statusStr,
			&item.PaidCount,
			&item.TotalCount,
			&item.CurrentPeriodStart,
			&item.CurrentPeriodEnd,
			&item.CancelAtPeriodEnd,
			&item.CancelledAt,
			&item.CreatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan billing history item: %w", scanErr)
		}
		item.Status = SubscriptionStatus(statusStr)
		history = append(history, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate billing history: %w", err)
	}
	return history, nil
}

func (r *Repository) CheckCheckoutIdempotency(ctx context.Context, businessID, key, reqHash string) (*CheckoutResult, bool, error) {
	return checkIdempotency[CheckoutResult](ctx, r.pool, businessID, "subscriptions.checkout", key, reqHash)
}

func (r *Repository) CheckCancelIdempotency(ctx context.Context, businessID, key, reqHash string) (*SubscriptionSummary, bool, error) {
	return checkIdempotency[SubscriptionSummary](ctx, r.pool, businessID, "subscriptions.cancel", key, reqHash)
}

func (r *Repository) SaveCheckoutSubscription(
	ctx context.Context,
	businessID string,
	userID string,
	plan Plan,
	providerSub RazorpaySubscription,
	keyID string,
	idempotencyKey *string,
	reqHash string,
	meta RequestMeta,
) (*CheckoutResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin save checkout tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if idempotencyKey != nil && *idempotencyKey != "" {
		replay, found, err := checkIdempotency[CheckoutResult](ctx, tx, businessID, "subscriptions.checkout", *idempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	now := time.Now().UTC()
	var actorPtr *string
	if userID != "" {
		actorPtr = &userID
	}
	var custPtr, shortURLPtr *string
	if strings.TrimSpace(providerSub.CustomerID) != "" {
		v := strings.TrimSpace(providerSub.CustomerID)
		custPtr = &v
	}
	if strings.TrimSpace(providerSub.ShortURL) != "" {
		v := strings.TrimSpace(providerSub.ShortURL)
		shortURLPtr = &v
	}

	sub := Subscription{
		ID:                     uuid.NewString(),
		BusinessID:             businessID,
		PlanID:                 plan.ID,
		PlanKey:                plan.PlanKey,
		Provider:               "razorpay",
		ProviderCustomerID:     custPtr,
		ProviderSubscriptionID: &providerSub.ID,
		CheckoutURL:            shortURLPtr,
		Status:                 StatusCreated,
		TotalCount:             providerSub.TotalCount,
		PaidCount:              providerSub.PaidCount,
		Version:                1,
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO subscriptions (
			id, business_id, plan_id, plan_key, provider, provider_customer_id,
			provider_subscription_id, checkout_url, status, total_count, paid_count,
			created_by, metadata, version, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 'razorpay', $5, $6, $7, 'created', $8, $9, $10, $11, 1, $12, $12)
	`, sub.ID, sub.BusinessID, sub.PlanID, sub.PlanKey, sub.ProviderCustomerID, sub.ProviderSubscriptionID,
		sub.CheckoutURL, sub.TotalCount, sub.PaidCount, actorPtr, []byte(`{}`), now); err != nil {
		return nil, fmt.Errorf("insert checkout subscription: %w", err)
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "subscription.checkout_created",
		AggregateType: "subscription",
		AggregateID:   &sub.ID,
		Metadata: map[string]any{
			"planKey":                plan.PlanKey,
			"providerSubscriptionId": providerSub.ID,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	var keyIDPtr *string
	if strings.TrimSpace(keyID) != "" {
		v := strings.TrimSpace(keyID)
		keyIDPtr = &v
	}
	res := &CheckoutResult{
		Subscription: sub,
		Plan:         plan,
		Checkout: CheckoutPayload{
			Provider:       "razorpay",
			KeyID:          keyIDPtr,
			SubscriptionID: providerSub.ID,
			ShortURL:       shortURLPtr,
		},
	}

	if idempotencyKey != nil && *idempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, "subscriptions.checkout", *idempotencyKey, reqHash, 201, res); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit checkout subscription: %w", err)
	}
	return res, nil
}

func (r *Repository) GetCancelableSubscription(ctx context.Context, businessID string, expectedVersion *int) (*Subscription, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE business_id = $1 AND provider = 'razorpay' AND status IN ('authenticated', 'active', 'pending', 'halted')
		ORDER BY created_at DESC
		LIMIT 1
	`, businessID)
	sub, err := scanSubscription(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoActivePaidSubscription
		}
		return nil, fmt.Errorf("get cancelable subscription: %w", err)
	}
	if expectedVersion != nil && sub.Version != *expectedVersion {
		return nil, ErrVersionConflict
	}
	return &sub, nil
}

func (r *Repository) ApplyCancellation(
	ctx context.Context,
	businessID string,
	userID string,
	subID string,
	cancelAtPeriodEnd bool,
	expectedVersion *int,
	reason *string,
	idempotencyKey *string,
	reqHash string,
	meta RequestMeta,
) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin cancel subscription tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if idempotencyKey != nil && *idempotencyKey != "" {
		if _, found, err := checkIdempotency[SubscriptionSummary](ctx, tx, businessID, "subscriptions.cancel", *idempotencyKey, reqHash); err != nil {
			return err
		} else if found {
			return nil
		}
	}

	row := tx.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, subID, businessID)
	sub, err := scanSubscription(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoActivePaidSubscription
		}
		return fmt.Errorf("lock subscription for cancel: %w", err)
	}
	if expectedVersion != nil && sub.Version != *expectedVersion {
		return ErrVersionConflict
	}
	if sub.Status.IsTerminal() {
		return ErrInvalidSubscriptionState
	}

	now := time.Now().UTC()
	nextStatus := sub.Status
	nextCancelAtPeriodEnd := cancelAtPeriodEnd
	var cancelledAt *time.Time
	if !cancelAtPeriodEnd {
		nextStatus = StatusCancelled
		cancelledAt = &now
	} else {
		cancelledAt = sub.CancelledAt
	}

	if _, err := tx.Exec(ctx, `
		UPDATE subscriptions
		SET status = $1,
		    cancel_at_period_end = $2,
		    cancelled_at = COALESCE($3, cancelled_at),
		    version = version + 1,
		    updated_at = $4
		WHERE id = $5 AND business_id = $6
	`, string(nextStatus), nextCancelAtPeriodEnd, cancelledAt, now, sub.ID, businessID); err != nil {
		return fmt.Errorf("update cancelled subscription: %w", err)
	}

	if nextStatus.IsTerminal() {
		if err := ensureFreeLiveSubscriptionTx(ctx, tx, businessID, now); err != nil {
			return err
		}
	}

	var actorPtr *string
	if userID != "" {
		actorPtr = &userID
	}
	auditMeta := map[string]any{
		"planKey":           sub.PlanKey,
		"status":            nextStatus,
		"cancelAtPeriodEnd": nextCancelAtPeriodEnd,
	}
	if reason != nil && *reason != "" {
		auditMeta["reason"] = *reason
	}
	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, sub.ID, "subscription.changed", auditMeta, meta); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit cancel subscription: %w", err)
	}
	return nil
}

func (r *Repository) SaveCancelIdempotency(ctx context.Context, businessID, userID, key, reqHash string, summary *SubscriptionSummary) error {
	if key == "" || summary == nil {
		return nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var actorPtr *string
	if userID != "" {
		actorPtr = &userID
	}
	if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, "subscriptions.cancel", key, reqHash, 200, summary); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type ParsedWebhookEvent struct {
	ExternalEventID string
	EventType       string
	RawHash         string
	RawPayload      []byte
	EventCreatedAt  *time.Time
	ProviderSub     *RazorpaySubscription
	PaymentID       string
}

func (r *Repository) ProcessWebhookEvent(ctx context.Context, ev ParsedWebhookEvent, meta RequestMeta) (*WebhookResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin webhook tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	webhookID := uuid.NewString()
	now := time.Now().UTC()

	var inserted bool
	err = tx.QueryRow(ctx, `
		INSERT INTO webhook_events (
			id, provider, external_event_id, event_type, raw_payload_hash, payload, event_created_at, status, received_at
		) VALUES ($1, 'razorpay', $2, $3, $4, $5, $6, 'received', $7)
		ON CONFLICT (provider, external_event_id) DO NOTHING
		RETURNING TRUE
	`, webhookID, ev.ExternalEventID, ev.EventType, ev.RawHash, ev.RawPayload, ev.EventCreatedAt, now).Scan(&inserted)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("insert webhook event: %w", err)
		}
		var existingStatus, existingHash string
		if scanErr := tx.QueryRow(ctx, `
			SELECT status, raw_payload_hash
			FROM webhook_events
			WHERE provider = 'razorpay' AND external_event_id = $1
		`, ev.ExternalEventID).Scan(&existingStatus, &existingHash); scanErr != nil {
			return nil, fmt.Errorf("lookup duplicate webhook: %w", scanErr)
		}
		if existingHash != ev.RawHash {
			return nil, ErrIdempotencyConflict
		}
		if existingStatus == "processed" || existingStatus == "ignored" {
			return &WebhookResult{
				Status:    "duplicate",
				EventID:   ev.ExternalEventID,
				EventType: ev.EventType,
			}, nil
		}
	}

	if ev.ProviderSub == nil || strings.TrimSpace(ev.ProviderSub.ID) == "" {
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_events
			SET status = 'ignored', error_message = 'missing subscription entity', processed_at = $1
			WHERE provider = 'razorpay' AND external_event_id = $2
		`, now, ev.ExternalEventID); err != nil {
			return nil, fmt.Errorf("mark ignored webhook: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &WebhookResult{
			Status:    "ignored",
			EventID:   ev.ExternalEventID,
			EventType: ev.EventType,
		}, nil
	}

	sub, found, err := lockOrCreateWebhookSubscriptionTx(ctx, tx, *ev.ProviderSub)
	if err != nil {
		return nil, err
	}
	if !found {
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_events
			SET status = 'ignored', error_message = 'matching business subscription not found', processed_at = $1
			WHERE provider = 'razorpay' AND external_event_id = $2
		`, now, ev.ExternalEventID); err != nil {
			return nil, fmt.Errorf("mark unmatched webhook: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &WebhookResult{
			Status:    "ignored",
			EventID:   ev.ExternalEventID,
			EventType: ev.EventType,
		}, nil
	}

	// Ignore stale out-of-order events.
	if ev.EventCreatedAt != nil && sub.LastWebhookEventAt != nil && ev.EventCreatedAt.Before(*sub.LastWebhookEventAt) {
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_events
			SET business_id = $1, subscription_id = $2, status = 'ignored',
			    error_message = 'stale out-of-order webhook event', processed_at = $3
			WHERE provider = 'razorpay' AND external_event_id = $4
		`, sub.BusinessID, sub.ID, now, ev.ExternalEventID); err != nil {
			return nil, fmt.Errorf("mark out-of-order webhook: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		cur := string(sub.Status)
		return &WebhookResult{
			Status:             "ignored",
			EventID:            ev.ExternalEventID,
			EventType:          ev.EventType,
			SubscriptionStatus: &cur,
		}, nil
	}

	nextStatus := mapWebhookStatus(ev.EventType, ev.ProviderSub.Status)
	if !isAllowedWebhookTransition(sub.Status, nextStatus) {
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_events
			SET business_id = $1, subscription_id = $2, status = 'ignored',
			    error_message = $3, processed_at = $4
			WHERE provider = 'razorpay' AND external_event_id = $5
		`, sub.BusinessID, sub.ID, fmt.Sprintf("ignored transition from %s to %s", sub.Status, nextStatus), now, ev.ExternalEventID); err != nil {
			return nil, fmt.Errorf("mark disallowed transition webhook: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		cur := string(sub.Status)
		return &WebhookResult{
			Status:             "ignored",
			EventID:            ev.ExternalEventID,
			EventType:          ev.EventType,
			SubscriptionStatus: &cur,
		}, nil
	}

	if err := transitionSubscriptionStateTx(ctx, tx, &sub, nextStatus, *ev.ProviderSub, ev.PaymentID, ev.EventCreatedAt, now, meta); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE webhook_events
		SET business_id = $1, subscription_id = $2, status = 'processed', processed_at = $3
		WHERE provider = 'razorpay' AND external_event_id = $4
	`, sub.BusinessID, sub.ID, now, ev.ExternalEventID); err != nil {
		return nil, fmt.Errorf("mark processed webhook: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit webhook tx: %w", err)
	}
	resStatus := string(nextStatus)
	return &WebhookResult{
		Status:             "processed",
		EventID:            ev.ExternalEventID,
		EventType:          ev.EventType,
		SubscriptionStatus: &resStatus,
	}, nil
}

func (r *Repository) ListSubscriptionsForReconciliation(ctx context.Context, limit int) ([]Subscription, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE provider = 'razorpay'
		  AND provider_subscription_id IS NOT NULL
		  AND status IN ('created', 'authenticated', 'active', 'pending', 'halted')
		ORDER BY COALESCE(last_reconciled_at, created_at) ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions for reconciliation: %w", err)
	}
	defer rows.Close()

	var subs []Subscription
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, fmt.Errorf("scan subscription for reconcile: %w", err)
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (r *Repository) ApplyReconciledSubscription(ctx context.Context, subID string, providerSub RazorpaySubscription) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin reconcile tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	row := tx.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE id = $1
		FOR UPDATE
	`, subID)
	sub, err := scanSubscription(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	now := time.Now().UTC()
	nextStatus := mapWebhookStatus("", providerSub.Status)
	changed := nextStatus != sub.Status || providerSub.PaidCount > sub.PaidCount

	if !changed || !isAllowedWebhookTransition(sub.Status, nextStatus) {
		if _, err := tx.Exec(ctx, `
			UPDATE subscriptions SET last_reconciled_at = $1 WHERE id = $2
		`, now, sub.ID); err != nil {
			return false, err
		}
		return false, tx.Commit(ctx)
	}

	if err := transitionSubscriptionStateTx(ctx, tx, &sub, nextStatus, providerSub, "", nil, now, RequestMeta{RequestID: "worker-reconcile"}); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE subscriptions SET last_reconciled_at = $1 WHERE id = $2
	`, now, sub.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) CountActiveAndInvitedMembers(ctx context.Context, businessID string) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM memberships
		WHERE business_id = $1 AND status IN ('active', 'invited')
	`, businessID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count business members: %w", err)
	}
	return count, nil
}

// CheckMetricAllowance verifies whether a metered feature remains within its monthly plan limit.
func (r *Repository) CheckMetricAllowance(ctx context.Context, businessID, metric string, limit int, planKey, feature, message string) error {
	return checkMetricAllowanceWithQuery(ctx, r.pool, businessID, metric, limit, planKey, feature, message)
}

// CheckMetricAllowanceTx verifies whether a metered feature remains within its monthly plan limit using an active transaction.
func (r *Repository) CheckMetricAllowanceTx(ctx context.Context, tx pgx.Tx, businessID, metric string, limit int, planKey, feature, message string) error {
	return checkMetricAllowanceWithQuery(ctx, tx, businessID, metric, limit, planKey, feature, message)
}

func checkMetricAllowanceWithQuery(ctx context.Context, q queryRower, businessID, metric string, limit int, planKey, feature, message string) error {
	if limit < 0 {
		return nil
	}
	periodKey := CurrentPeriodKey(time.Now().UTC())
	consumed, err := getUsageCounterWithQuery(ctx, q, businessID, metric, periodKey)
	if err != nil {
		return err
	}
	if consumed >= limit {
		return NewPlanLimitError(planKey, feature, message, limit, consumed)
	}
	return nil
}

func (r *Repository) ConsumeMetricUsageTx(ctx context.Context, tx pgx.Tx, businessID, metric, periodKey string, limit int, planKey, feature, message string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_counters (business_id, metric, period_key, consumed, limit_snapshot)
		VALUES ($1, $2, $3, 0, $4)
		ON CONFLICT (business_id, metric, period_key) DO UPDATE
		SET limit_snapshot = EXCLUDED.limit_snapshot,
		    updated_at = NOW()
	`, businessID, metric, periodKey, limit); err != nil {
		return fmt.Errorf("ensure usage counter row: %w", err)
	}

	var consumed int
	if err := tx.QueryRow(ctx, `
		SELECT consumed
		FROM usage_counters
		WHERE business_id = $1 AND metric = $2 AND period_key = $3
		FOR UPDATE
	`, businessID, metric, periodKey).Scan(&consumed); err != nil {
		return fmt.Errorf("lock usage counter: %w", err)
	}

	if limit >= 0 && consumed >= limit {
		return NewPlanLimitError(planKey, feature, message, limit, consumed)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE usage_counters
		SET consumed = consumed + 1,
		    limit_snapshot = $1,
		    updated_at = NOW()
		WHERE business_id = $2 AND metric = $3 AND period_key = $4
	`, limit, businessID, metric, periodKey); err != nil {
		return fmt.Errorf("increment usage counter: %w", err)
	}
	return nil
}

func (r *Repository) ConsumeMetricUsage(ctx context.Context, businessID, metric string, limit int, planKey, feature, message string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin consume usage tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := r.ConsumeMetricUsageTx(ctx, tx, businessID, metric, CurrentPeriodKey(time.Now().UTC()), limit, planKey, feature, message); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *Repository) getUsageCounter(ctx context.Context, businessID, metric, periodKey string) (int, error) {
	return getUsageCounterWithQuery(ctx, r.pool, businessID, metric, periodKey)
}

func getUsageCounterWithQuery(ctx context.Context, q queryRower, businessID, metric, periodKey string) (int, error) {
	var consumed int
	err := q.QueryRow(ctx, `
		SELECT consumed
		FROM usage_counters
		WHERE business_id = $1 AND metric = $2 AND period_key = $3
	`, businessID, metric, periodKey).Scan(&consumed)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("get usage counter: %w", err)
	}
	return consumed, nil
}

func (r *Repository) getAIAssistantActionsUsed(ctx context.Context, businessID, periodKey string) (int, error) {
	var used int
	err := r.pool.QueryRow(ctx, `
		SELECT actions_used
		FROM assistant_usage_periods
		WHERE business_id = $1 AND period_key = $2
	`, businessID, periodKey).Scan(&used)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("get assistant usage period: %w", err)
	}
	return used, nil
}

func lockOrCreateWebhookSubscriptionTx(ctx context.Context, tx pgx.Tx, providerSub RazorpaySubscription) (Subscription, bool, error) {
	row := tx.QueryRow(ctx, `
		SELECT id, business_id, plan_id, plan_key, provider, provider_customer_id,
		       provider_subscription_id, provider_payment_id, checkout_url, status,
		       total_count, paid_count, current_period_start, current_period_end,
		       cancel_at_period_end, cancelled_at, last_webhook_event_at,
		       version, created_at, updated_at
		FROM subscriptions
		WHERE provider = 'razorpay' AND provider_subscription_id = $1
		FOR UPDATE
	`, providerSub.ID)
	sub, err := scanSubscription(row)
	if err == nil {
		return sub, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, false, fmt.Errorf("lock subscription by provider id: %w", err)
	}

	bizID := strings.TrimSpace(providerSub.Notes["business_id"])
	if uuid.Validate(bizID) != nil {
		return Subscription{}, false, nil
	}
	var bizExists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM businesses WHERE id = $1)`, bizID).Scan(&bizExists); err != nil || !bizExists {
		return Subscription{}, false, nil
	}

	planKey := strings.ToLower(strings.TrimSpace(providerSub.Notes["plan_key"]))
	var planRow Plan
	if planKey != "" {
		p, pErr := scanPlan(tx.QueryRow(ctx, `
			SELECT id, plan_key, name, description, billing_interval, price_minor, currency,
			       provider, provider_plan_id, entitlements, is_active
			FROM plans WHERE plan_key = $1
		`, planKey))
		if pErr == nil {
			planRow = p
		}
	}
	if planRow.ID == "" && strings.TrimSpace(providerSub.PlanID) != "" {
		p, pErr := scanPlan(tx.QueryRow(ctx, `
			SELECT id, plan_key, name, description, billing_interval, price_minor, currency,
			       provider, provider_plan_id, entitlements, is_active
			FROM plans WHERE provider_plan_id = $1
		`, strings.TrimSpace(providerSub.PlanID)))
		if pErr == nil {
			planRow = p
		}
	}
	if planRow.ID == "" {
		return Subscription{}, false, nil
	}

	now := time.Now().UTC()
	newSub := Subscription{
		ID:                     uuid.NewString(),
		BusinessID:             bizID,
		PlanID:                 planRow.ID,
		PlanKey:                planRow.PlanKey,
		Provider:               "razorpay",
		ProviderSubscriptionID: &providerSub.ID,
		Status:                 StatusCreated,
		TotalCount:             providerSub.TotalCount,
		PaidCount:              providerSub.PaidCount,
		Version:                1,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO subscriptions (
			id, business_id, plan_id, plan_key, provider, provider_subscription_id,
			status, total_count, paid_count, metadata, version, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 'razorpay', $5, 'created', $6, $7, $8, 1, $9, $9)
	`, newSub.ID, newSub.BusinessID, newSub.PlanID, newSub.PlanKey, newSub.ProviderSubscriptionID, newSub.TotalCount, newSub.PaidCount, []byte(`{}`), now); err != nil {
		return Subscription{}, false, fmt.Errorf("insert webhook fallback subscription: %w", err)
	}
	return newSub, true, nil
}

func transitionSubscriptionStateTx(
	ctx context.Context,
	tx pgx.Tx,
	sub *Subscription,
	nextStatus SubscriptionStatus,
	providerSub RazorpaySubscription,
	paymentID string,
	eventCreatedAt *time.Time,
	now time.Time,
	meta RequestMeta,
) error {
	if nextStatus.IsLive() {
		if _, err := tx.Exec(ctx, `
			UPDATE subscriptions
			SET status = 'completed',
			    version = version + 1,
			    updated_at = $1
			WHERE business_id = $2
			  AND id <> $3
			  AND status IN ('authenticated', 'active', 'pending', 'halted')
		`, now, sub.BusinessID, sub.ID); err != nil {
			return fmt.Errorf("supersede prior live subscription: %w", err)
		}
	}

	custID := sub.ProviderCustomerID
	if strings.TrimSpace(providerSub.CustomerID) != "" {
		v := strings.TrimSpace(providerSub.CustomerID)
		custID = &v
	}
	payID := sub.ProviderPaymentID
	if strings.TrimSpace(paymentID) != "" {
		v := strings.TrimSpace(paymentID)
		payID = &v
	}
	periodStart := sub.CurrentPeriodStart
	if providerSub.CurrentStart > 0 {
		t := time.Unix(providerSub.CurrentStart, 0).UTC()
		periodStart = &t
	}
	periodEnd := sub.CurrentPeriodEnd
	if providerSub.CurrentEnd > 0 {
		t := time.Unix(providerSub.CurrentEnd, 0).UTC()
		periodEnd = &t
	}
	paidCount := sub.PaidCount
	if providerSub.PaidCount > paidCount {
		paidCount = providerSub.PaidCount
	}
	totalCount := sub.TotalCount
	if providerSub.TotalCount > 0 {
		totalCount = providerSub.TotalCount
	}
	cancelledAt := sub.CancelledAt
	if nextStatus == StatusCancelled && cancelledAt == nil {
		cancelledAt = &now
	}
	lastWebhook := sub.LastWebhookEventAt
	if eventCreatedAt != nil && (lastWebhook == nil || eventCreatedAt.After(*lastWebhook)) {
		lastWebhook = eventCreatedAt
	}

	if _, err := tx.Exec(ctx, `
		UPDATE subscriptions
		SET status = $1,
		    provider_customer_id = $2,
		    provider_payment_id = $3,
		    total_count = $4,
		    paid_count = $5,
		    current_period_start = $6,
		    current_period_end = $7,
		    cancelled_at = $8,
		    last_webhook_event_at = $9,
		    version = version + 1,
		    updated_at = $10
		WHERE id = $11 AND business_id = $12
	`, string(nextStatus), custID, payID, totalCount, paidCount, periodStart, periodEnd, cancelledAt, lastWebhook, now, sub.ID, sub.BusinessID); err != nil {
		return fmt.Errorf("update subscription state: %w", err)
	}

	if nextStatus.IsTerminal() {
		if err := ensureFreeLiveSubscriptionTx(ctx, tx, sub.BusinessID, now); err != nil {
			return err
		}
	}

	previousStatus := sub.Status
	sub.Status = nextStatus
	if previousStatus != nextStatus {
		return insertAuditAndOutboxTx(ctx, tx, sub.BusinessID, nil, sub.ID, "subscription.changed", map[string]any{
			"planKey":                sub.PlanKey,
			"previousStatus":         previousStatus,
			"status":                 nextStatus,
			"providerSubscriptionId": sub.ProviderSubscriptionID,
		}, meta)
	}
	return nil
}

func ensureFreeLiveSubscriptionTx(ctx context.Context, tx pgx.Tx, businessID string, now time.Time) error {
	var hasLive bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM subscriptions
			WHERE business_id = $1 AND status IN ('authenticated', 'active', 'pending', 'halted')
		)
	`, businessID).Scan(&hasLive); err != nil {
		return fmt.Errorf("check live subscription existence: %w", err)
	}
	if hasLive {
		return nil
	}

	var freePlanID string
	if err := tx.QueryRow(ctx, `SELECT id FROM plans WHERE plan_key = 'free'`).Scan(&freePlanID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("lookup free plan: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO subscriptions (
			id, business_id, plan_id, plan_key, provider, status, total_count, paid_count, current_period_start, created_at, updated_at
		) VALUES ($1, $2, $3, 'free', 'internal', 'active', 0, 0, $4, $4, $4)
	`, uuid.NewString(), businessID, freePlanID, now); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil
		}
		return fmt.Errorf("restore free subscription: %w", err)
	}
	return nil
}

func mapWebhookStatus(eventType, providerStatus string) SubscriptionStatus {
	switch strings.ToLower(strings.TrimSpace(eventType)) {
	case "subscription.authenticated":
		return StatusAuthenticated
	case "subscription.activated", "subscription.charged", "subscription.resumed":
		return StatusActive
	case "subscription.pending":
		return StatusPending
	case "subscription.halted", "subscription.paused":
		return StatusHalted
	case "subscription.cancelled":
		return StatusCancelled
	case "subscription.completed":
		return StatusCompleted
	case "subscription.expired":
		return StatusExpired
	}
	switch SubscriptionStatus(strings.ToLower(strings.TrimSpace(providerStatus))) {
	case StatusCreated, StatusAuthenticated, StatusActive, StatusPending, StatusHalted, StatusCancelled, StatusCompleted, StatusExpired:
		return SubscriptionStatus(strings.ToLower(strings.TrimSpace(providerStatus)))
	case "paused":
		return StatusHalted
	default:
		return StatusCreated
	}
}

func isAllowedWebhookTransition(current, next SubscriptionStatus) bool {
	if current.IsTerminal() && !next.IsTerminal() {
		return false
	}
	if current == StatusActive && (next == StatusCreated || next == StatusAuthenticated) {
		return false
	}
	if current == StatusAuthenticated && next == StatusCreated {
		return false
	}
	return true
}

func insertAuditAndOutboxTx(ctx context.Context, tx pgx.Tx, businessID string, actorPtr *string, subscriptionID, eventType string, metadata map[string]any, meta RequestMeta) error {
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        eventType,
		AggregateType: "subscription",
		AggregateID:   &subscriptionID,
		Metadata:      metadata,
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return err
	}
	payloadBytes, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("marshal subscription outbox payload: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (
			id, business_id, aggregate_type, aggregate_id, event_type, payload, available_at, created_at
		) VALUES ($1, $2, 'subscription', $3, $4, $5, NOW(), NOW())
	`, uuid.NewString(), businessID, subscriptionID, eventType, payloadBytes); err != nil {
		return fmt.Errorf("insert subscription outbox event: %w", err)
	}
	return nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func checkIdempotency[T any](ctx context.Context, q queryRower, businessID, endpoint, key, reqHash string) (*T, bool, error) {
	var storedHash string
	var body []byte
	err := q.QueryRow(ctx, `
		SELECT request_hash, response_body
		FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
	`, businessID, endpoint, key).Scan(&storedHash, &body)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("check idempotency: %w", err)
	}
	if storedHash != reqHash {
		return nil, false, ErrIdempotencyConflict
	}
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, false, fmt.Errorf("decode idempotency response: %w", err)
	}
	return &out, true, nil
}

func saveIdempotencyTx(ctx context.Context, tx pgx.Tx, businessID string, actorPtr *string, endpoint, key, reqHash string, statusCode int, res any) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("marshal idempotency response: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO idempotency_keys (
			id, business_id, user_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW() + INTERVAL '24 hours')
		ON CONFLICT (business_id, endpoint, idempotency_key) DO UPDATE
		SET request_hash = EXCLUDED.request_hash,
		    status_code = EXCLUDED.status_code,
		    response_body = EXCLUDED.response_body,
		    expires_at = EXCLUDED.expires_at
	`, uuid.NewString(), businessID, actorPtr, key, endpoint, reqHash, statusCode, raw)
	if err != nil {
		return fmt.Errorf("save idempotency key: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPlan(row rowScanner) (Plan, error) {
	var p Plan
	var entRaw []byte
	err := row.Scan(
		&p.ID, &p.PlanKey, &p.Name, &p.Description, &p.BillingInterval, &p.PriceMinor, &p.Currency,
		&p.Provider, &p.ProviderPlanID, &entRaw, &p.IsActive,
	)
	if err != nil {
		return Plan{}, err
	}
	if len(entRaw) > 0 {
		if err := json.Unmarshal(entRaw, &p.Entitlements); err != nil {
			return Plan{}, fmt.Errorf("decode plan entitlements: %w", err)
		}
	}
	return p, nil
}

func scanSubscription(row rowScanner) (Subscription, error) {
	var s Subscription
	var statusStr string
	err := row.Scan(
		&s.ID, &s.BusinessID, &s.PlanID, &s.PlanKey, &s.Provider, &s.ProviderCustomerID,
		&s.ProviderSubscriptionID, &s.ProviderPaymentID, &s.CheckoutURL, &statusStr,
		&s.TotalCount, &s.PaidCount, &s.CurrentPeriodStart, &s.CurrentPeriodEnd,
		&s.CancelAtPeriodEnd, &s.CancelledAt, &s.LastWebhookEventAt,
		&s.Version, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		return Subscription{}, err
	}
	s.Status = SubscriptionStatus(statusStr)
	return s, nil
}

func buildUsageMetric(metric string, consumed, limit int) UsageMetric {
	return UsageMetric{
		Metric:    metric,
		Consumed:  consumed,
		Limit:     limit,
		Unlimited: limit < 0,
	}
}

func hashRequest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
