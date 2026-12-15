package subscriptions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Store interface {
	ListPlans(ctx context.Context) ([]Plan, error)
	GetPlanByKey(ctx context.Context, planKey string) (*Plan, error)
	GetEffectivePlanAndSubscription(ctx context.Context, businessID string) (Plan, *Subscription, *Subscription, error)
	GetEffectivePlanTx(ctx context.Context, tx pgx.Tx, businessID string) (Plan, error)
	GetSubscriptionSummary(ctx context.Context, businessID string, now time.Time) (*SubscriptionSummary, error)
	CheckCheckoutIdempotency(ctx context.Context, businessID, key, reqHash string) (*CheckoutResult, bool, error)
	CheckCancelIdempotency(ctx context.Context, businessID, key, reqHash string) (*SubscriptionSummary, bool, error)
	SaveCheckoutSubscription(ctx context.Context, businessID, userID string, plan Plan, providerSub RazorpaySubscription, keyID string, idempotencyKey *string, reqHash string, meta RequestMeta) (*CheckoutResult, error)
	GetCancelableSubscription(ctx context.Context, businessID string, expectedVersion *int) (*Subscription, error)
	ApplyCancellation(ctx context.Context, businessID, userID, subID string, cancelAtPeriodEnd bool, expectedVersion *int, reason *string, idempotencyKey *string, reqHash string, meta RequestMeta) error
	SaveCancelIdempotency(ctx context.Context, businessID, userID, key, reqHash string, summary *SubscriptionSummary) error
	ProcessWebhookEvent(ctx context.Context, ev ParsedWebhookEvent, meta RequestMeta) (*WebhookResult, error)
	ListSubscriptionsForReconciliation(ctx context.Context, limit int) ([]Subscription, error)
	ApplyReconciledSubscription(ctx context.Context, subID string, providerSub RazorpaySubscription) (bool, error)
	CountActiveAndInvitedMembers(ctx context.Context, businessID string) (int, error)
	CheckMetricAllowance(ctx context.Context, businessID, metric string, limit int, planKey, feature, message string) error
	CheckMetricAllowanceTx(ctx context.Context, tx pgx.Tx, businessID, metric string, limit int, planKey, feature, message string) error
	ConsumeMetricUsageTx(ctx context.Context, tx pgx.Tx, businessID, metric, periodKey string, limit int, planKey, feature, message string) error
	ConsumeMetricUsage(ctx context.Context, businessID, metric string, limit int, planKey, feature, message string) error
}

type ServiceOptions struct {
	Client        RazorpayClient
	WebhookSecret string
	IsLocalOrTest bool
	Logger        *slog.Logger
	NowFn         func() time.Time
}

type Service struct {
	repo          Store
	client        RazorpayClient
	cfg           config.RazorpayConfig
	aiCfg         config.AIConfig
	isLocalOrTest bool
	logger        *slog.Logger
	nowFn         func() time.Time
}

func NewService(repo Store, rzpCfg config.RazorpayConfig, aiCfg config.AIConfig, isLocalOrTest bool, opts ...ServiceOptions) *Service {
	var opt ServiceOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	client := opt.Client
	if client == nil {
		client = NewRazorpayClient(rzpCfg, isLocalOrTest)
	}
	if opt.WebhookSecret != "" {
		rzpCfg.WebhookSecret = opt.WebhookSecret
	}
	nowFn := opt.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		repo:          repo,
		client:        client,
		cfg:           rzpCfg,
		aiCfg:         aiCfg,
		isLocalOrTest: isLocalOrTest,
		logger:        logger,
		nowFn:         nowFn,
	}
}

func (s *Service) ListPlans(ctx context.Context) ([]Plan, error) {
	plans, err := s.repo.ListPlans(ctx)
	if err != nil {
		return nil, err
	}
	for i := range plans {
		s.applyPlanOverrides(&plans[i])
	}
	return plans, nil
}

func (s *Service) GetSubscriptionSummary(ctx context.Context, businessID string) (*SubscriptionSummary, error) {
	summary, err := s.repo.GetSubscriptionSummary(ctx, businessID, s.nowFn())
	if err != nil {
		return nil, err
	}
	s.applyPlanOverrides(&summary.Plan)
	return summary, nil
}

func (s *Service) CreateCheckout(ctx context.Context, businessID, userID string, input CheckoutInput, meta RequestMeta) (*CheckoutResult, error) {
	planKey := strings.ToLower(strings.TrimSpace(input.PlanKey))
	fieldErrors := map[string]string{}
	if planKey == "" {
		fieldErrors["planKey"] = "is required"
	} else if planKey == string(PlanFree) {
		return nil, ErrPlanNotSubscribable
	}

	totalCount := 12
	if input.TotalCount != nil {
		if *input.TotalCount <= 0 || *input.TotalCount > 120 {
			fieldErrors["totalCount"] = "must be between 1 and 120"
		} else {
			totalCount = *input.TotalCount
		}
	}

	idemKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more subscription checkout fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	reqHash := hashRequest(map[string]any{
		"planKey":    planKey,
		"totalCount": totalCount,
	})
	if idemKey != nil && *idemKey != "" {
		replay, found, err := s.repo.CheckCheckoutIdempotency(ctx, businessID, *idemKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	plan, err := s.repo.GetPlanByKey(ctx, planKey)
	if err != nil {
		return nil, err
	}
	if !plan.IsActive {
		return nil, ErrPlanInactive
	}
	s.applyPlanOverrides(plan)

	providerPlanID := ""
	if plan.ProviderPlanID != nil {
		providerPlanID = strings.TrimSpace(*plan.ProviderPlanID)
	}
	if providerPlanID == "" {
		if s.isLocalOrTest && strings.TrimSpace(s.cfg.KeyID) == "" {
			providerPlanID = "plan_local_" + plan.PlanKey
		} else {
			return nil, ErrBillingProviderUnavailable
		}
	}

	providerSub, err := s.client.CreateSubscription(ctx, CreateRazorpaySubscriptionRequest{
		PlanID:         providerPlanID,
		TotalCount:     totalCount,
		CustomerNotify: 1,
		Notes: map[string]string{
			"business_id": businessID,
			"plan_key":    plan.PlanKey,
		},
	})
	if err != nil {
		return nil, err
	}
	if providerSub.TotalCount <= 0 {
		providerSub.TotalCount = totalCount
	}

	return s.repo.SaveCheckoutSubscription(ctx, businessID, userID, *plan, providerSub, s.client.KeyID(), idemKey, reqHash, meta)
}

func (s *Service) CancelSubscription(ctx context.Context, businessID, userID string, input CancelInput, meta RequestMeta) (*SubscriptionSummary, error) {
	cancelAtPeriodEnd := true
	if input.CancelAtPeriodEnd != nil {
		cancelAtPeriodEnd = *input.CancelAtPeriodEnd
	}
	if input.Reason != nil {
		trimmed := strings.TrimSpace(*input.Reason)
		if len(trimmed) > 500 {
			return nil, &ValidationError{
				Message:     "Cancel reason is too long",
				FieldErrors: map[string]string{"reason": "cannot exceed 500 characters"},
			}
		}
		if trimmed == "" {
			input.Reason = nil
		} else {
			input.Reason = &trimmed
		}
	}
	idemKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	reqHash := hashRequest(map[string]any{
		"cancelAtPeriodEnd": cancelAtPeriodEnd,
		"reason":            input.Reason,
		"expectedVersion":   input.ExpectedVersion,
	})
	if idemKey != nil && *idemKey != "" {
		replay, found, err := s.repo.CheckCancelIdempotency(ctx, businessID, *idemKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	sub, err := s.repo.GetCancelableSubscription(ctx, businessID, input.ExpectedVersion)
	if err != nil {
		return nil, err
	}

	if cancelAtPeriodEnd && sub.CancelAtPeriodEnd {
		summary, err := s.GetSubscriptionSummary(ctx, businessID)
		if err != nil {
			return nil, err
		}
		if idemKey != nil && *idemKey != "" {
			_ = s.repo.SaveCancelIdempotency(ctx, businessID, userID, *idemKey, reqHash, summary)
		}
		return summary, nil
	}

	if sub.ProviderSubscriptionID != nil && strings.TrimSpace(*sub.ProviderSubscriptionID) != "" {
		if _, err := s.client.CancelSubscription(ctx, *sub.ProviderSubscriptionID, cancelAtPeriodEnd); err != nil {
			return nil, err
		}
	}

	if err := s.repo.ApplyCancellation(ctx, businessID, userID, sub.ID, cancelAtPeriodEnd, input.ExpectedVersion, input.Reason, idemKey, reqHash, meta); err != nil {
		return nil, err
	}

	summary, err := s.GetSubscriptionSummary(ctx, businessID)
	if err != nil {
		return nil, err
	}
	if idemKey != nil && *idemKey != "" {
		_ = s.repo.SaveCancelIdempotency(ctx, businessID, userID, *idemKey, reqHash, summary)
	}
	return summary, nil
}

func (s *Service) HandleRazorpayWebhook(ctx context.Context, rawBody []byte, signature, eventIDHeader string, meta RequestMeta) (*WebhookResult, error) {
	secret := strings.TrimSpace(s.cfg.WebhookSecret)
	if secret == "" {
		return nil, ErrWebhookSecretUnconfigured
	}
	if !VerifyWebhookSignature(rawBody, signature, secret) {
		return nil, ErrWebhookUnauthorized
	}

	var envelope struct {
		Event     string `json:"event"`
		CreatedAt int64  `json:"created_at"`
		Payload   struct {
			Subscription struct {
				Entity RazorpaySubscription `json:"entity"`
			} `json:"subscription"`
			Payment struct {
				Entity struct {
					ID string `json:"id"`
				} `json:"entity"`
			} `json:"payment"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(rawBody, &envelope); err != nil || strings.TrimSpace(envelope.Event) == "" {
		return nil, ErrInvalidWebhookPayload
	}

	sum := sha256.Sum256(rawBody)
	rawHash := hex.EncodeToString(sum[:])

	extEventID := strings.TrimSpace(eventIDHeader)
	if extEventID == "" {
		extEventID = "sha256:" + rawHash
	}
	if len(extEventID) > 160 {
		extEventID = extEventID[:160]
	}

	var eventCreatedAt *time.Time
	if envelope.CreatedAt > 0 {
		t := time.Unix(envelope.CreatedAt, 0).UTC()
		eventCreatedAt = &t
	}
	var providerSub *RazorpaySubscription
	if strings.TrimSpace(envelope.Payload.Subscription.Entity.ID) != "" {
		subCopy := envelope.Payload.Subscription.Entity
		providerSub = &subCopy
	}

	return s.repo.ProcessWebhookEvent(ctx, ParsedWebhookEvent{
		ExternalEventID: extEventID,
		EventType:       strings.TrimSpace(envelope.Event),
		RawHash:         rawHash,
		RawPayload:      rawBody,
		EventCreatedAt:  eventCreatedAt,
		ProviderSub:     providerSub,
		PaymentID:       strings.TrimSpace(envelope.Payload.Payment.Entity.ID),
	}, meta)
}

func (s *Service) ReconcileSubscriptions(ctx context.Context, limit int) (int, error) {
	subs, err := s.repo.ListSubscriptionsForReconciliation(ctx, limit)
	if err != nil {
		return 0, err
	}
	updated := 0
	for _, sub := range subs {
		if sub.ProviderSubscriptionID == nil || strings.TrimSpace(*sub.ProviderSubscriptionID) == "" {
			continue
		}
		providerSub, err := s.client.FetchSubscription(ctx, *sub.ProviderSubscriptionID)
		if err != nil {
			s.logger.WarnContext(ctx, "razorpay reconciliation fetch failed", "subscriptionId", sub.ID, "businessId", sub.BusinessID, "error", err)
			continue
		}
		changed, err := s.repo.ApplyReconciledSubscription(ctx, sub.ID, providerSub)
		if err != nil {
			s.logger.WarnContext(ctx, "razorpay reconciliation apply failed", "subscriptionId", sub.ID, "businessId", sub.BusinessID, "error", err)
			continue
		}
		if changed {
			updated++
		}
	}
	return updated, nil
}

// ResolveAIQuota returns the active plan key, monthly assistant action limit, and cost cap for a business.
func (s *Service) ResolveAIQuota(ctx context.Context, businessID string) (string, int, int64) {
	plan, _, _, err := s.repo.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return string(PlanFree), s.aiCfg.MonthlyActionLimit, s.aiCfg.MonthlyCostCapMicros
	}
	limit := plan.Entitlements.MonthlyAIActionsLimit
	if limit == 0 {
		switch plan.PlanKey {
		case string(PlanPro):
			limit = s.aiCfg.ProMonthlyActionLimit
		case string(PlanPremium):
			limit = s.aiCfg.PremiumMonthlyLimit
		default:
			limit = s.aiCfg.MonthlyActionLimit
		}
	}
	return plan.PlanKey, limit, s.aiCfg.MonthlyCostCapMicros
}

func invoiceLimitMessage(plan Plan) string {
	return fmt.Sprintf("Monthly invoice limit (%d) reached on the %s plan. Please upgrade to issue more invoices.", plan.Entitlements.MonthlyInvoicesLimit, plan.Name)
}

func (s *Service) CheckInvoiceCreationAllowed(ctx context.Context, businessID string) error {
	plan, _, _, err := s.repo.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return err
	}
	return s.repo.CheckMetricAllowance(
		ctx,
		businessID,
		MetricInvoicesIssued,
		plan.Entitlements.MonthlyInvoicesLimit,
		plan.PlanKey,
		"monthly_invoices",
		invoiceLimitMessage(plan),
	)
}

// CheckInvoiceCreationAllowedTx checks the monthly invoice allowance using an existing DB transaction to avoid nested pool checkouts.
func (s *Service) CheckInvoiceCreationAllowedTx(ctx context.Context, tx pgx.Tx, businessID string) error {
	plan, err := s.repo.GetEffectivePlanTx(ctx, tx, businessID)
	if err != nil {
		return err
	}
	return s.repo.CheckMetricAllowanceTx(
		ctx,
		tx,
		businessID,
		MetricInvoicesIssued,
		plan.Entitlements.MonthlyInvoicesLimit,
		plan.PlanKey,
		"monthly_invoices",
		invoiceLimitMessage(plan),
	)
}

func (s *Service) ConsumeInvoiceQuotaTx(ctx context.Context, tx pgx.Tx, businessID string) error {
	plan, err := s.repo.GetEffectivePlanTx(ctx, tx, businessID)
	if err != nil {
		return err
	}
	return s.repo.ConsumeMetricUsageTx(
		ctx,
		tx,
		businessID,
		MetricInvoicesIssued,
		CurrentPeriodKey(s.nowFn()),
		plan.Entitlements.MonthlyInvoicesLimit,
		plan.PlanKey,
		"monthly_invoices",
		invoiceLimitMessage(plan),
	)
}

func (s *Service) CheckTeamInviteAllowed(ctx context.Context, businessID string) error {
	plan, _, _, err := s.repo.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return err
	}
	limit := plan.Entitlements.MaxTeamMembers
	if limit < 0 {
		return nil
	}
	count, err := s.repo.CountActiveAndInvitedMembers(ctx, businessID)
	if err != nil {
		return err
	}
	if count >= limit {
		return NewPlanLimitError(
			plan.PlanKey,
			"team_members",
			fmt.Sprintf("Team member limit (%d) reached on the %s plan. Please upgrade to invite more members.", limit, plan.Name),
			limit,
			count,
		)
	}
	return nil
}

func validateWhatsAppEnabled(plan Plan) error {
	if !plan.Entitlements.WhatsAppEnabled {
		return NewFeatureUpgradeError(
			plan.PlanKey,
			"whatsapp",
			fmt.Sprintf("WhatsApp integration is not available on the %s plan. Please upgrade to enable WhatsApp.", plan.Name),
		)
	}
	return nil
}

func whatsAppLimitMessage(plan Plan) string {
	return fmt.Sprintf("Monthly WhatsApp message limit (%d) reached on the %s plan. Please upgrade to continue.", plan.Entitlements.MonthlyWhatsappLimit, plan.Name)
}

func (s *Service) CheckWhatsAppFeatureAllowed(ctx context.Context, businessID string) error {
	plan, _, _, err := s.repo.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return err
	}
	if err := validateWhatsAppEnabled(plan); err != nil {
		return err
	}
	return s.repo.CheckMetricAllowance(
		ctx,
		businessID,
		MetricWhatsAppMessages,
		plan.Entitlements.MonthlyWhatsappLimit,
		plan.PlanKey,
		"whatsapp_messages",
		whatsAppLimitMessage(plan),
	)
}

func (s *Service) ConsumeWhatsAppQuota(ctx context.Context, businessID string) error {
	plan, _, _, err := s.repo.GetEffectivePlanAndSubscription(ctx, businessID)
	if err != nil {
		return err
	}
	if err := validateWhatsAppEnabled(plan); err != nil {
		return err
	}
	return s.repo.ConsumeMetricUsage(
		ctx,
		businessID,
		MetricWhatsAppMessages,
		plan.Entitlements.MonthlyWhatsappLimit,
		plan.PlanKey,
		"whatsapp_messages",
		whatsAppLimitMessage(plan),
	)
}

func (s *Service) ConsumeWhatsAppQuotaTx(ctx context.Context, tx pgx.Tx, businessID string) error {
	plan, err := s.repo.GetEffectivePlanTx(ctx, tx, businessID)
	if err != nil {
		return err
	}
	if err := validateWhatsAppEnabled(plan); err != nil {
		return err
	}
	return s.repo.ConsumeMetricUsageTx(
		ctx,
		tx,
		businessID,
		MetricWhatsAppMessages,
		CurrentPeriodKey(s.nowFn()),
		plan.Entitlements.MonthlyWhatsappLimit,
		plan.PlanKey,
		"whatsapp_messages",
		whatsAppLimitMessage(plan),
	)
}

func (s *Service) applyPlanOverrides(plan *Plan) {
	if plan == nil {
		return
	}
	switch plan.PlanKey {
	case string(PlanPro):
		if strings.TrimSpace(s.cfg.ProPlanID) != "" {
			v := strings.TrimSpace(s.cfg.ProPlanID)
			plan.ProviderPlanID = &v
		}
	case string(PlanPremium):
		if strings.TrimSpace(s.cfg.PremiumPlanID) != "" {
			v := strings.TrimSpace(s.cfg.PremiumPlanID)
			plan.ProviderPlanID = &v
		}
	}
}

func normalizeIdempotencyKey(key *string) (*string, error) {
	if key == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*key)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > 128 {
		return nil, ErrInvalidIdempotencyKey
	}
	return &trimmed, nil
}

// ValidateUUID is exported for handler/service reuse if needed.
func ValidateUUID(id string) bool {
	return uuid.Validate(strings.TrimSpace(id)) == nil
}
