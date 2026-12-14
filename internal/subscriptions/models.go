package subscriptions

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	ErrPlanNotFound               = errors.New("plan not found")
	ErrPlanInactive               = errors.New("plan is not currently active")
	ErrPlanNotSubscribable        = errors.New("free plan does not require checkout")
	ErrSubscriptionNotFound       = errors.New("subscription not found")
	ErrNoActivePaidSubscription   = errors.New("no active paid subscription to cancel")
	ErrInvalidSubscriptionState   = errors.New("subscription cannot transition in its current state")
	ErrVersionConflict            = errors.New("subscription version conflict; please refresh and retry")
	ErrIdempotencyConflict        = errors.New("idempotency key already used with different request payload")
	ErrInvalidIdempotencyKey      = errors.New("idempotency key must be 1..128 characters")
	ErrInvalidIfMatch             = errors.New("invalid If-Match version header")
	ErrWebhookUnauthorized        = errors.New("invalid Razorpay webhook signature")
	ErrWebhookSecretUnconfigured  = errors.New("razorpay webhook secret is not configured")
	ErrInvalidWebhookPayload      = errors.New("invalid Razorpay webhook payload")
	ErrBillingProviderUnavailable = errors.New("billing provider is currently unavailable")
	ErrBillingProviderRejected    = errors.New("billing provider rejected the request")
	ErrPlanLimitExceeded          = errors.New("plan limit exceeded for the current billing period")
	ErrFeatureNotIncludedInPlan   = errors.New("feature is not included in the active plan")
)

type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

type PlanLimitError struct {
	HTTPStatus int
	Code       string
	Message    string
	PlanKey    string
	Feature    string
	Limit      int
	Consumed   int
}

func (e *PlanLimitError) Error() string {
	return e.Message
}

func (e *PlanLimitError) HTTPStatusCode() int {
	return e.HTTPStatus
}

func (e *PlanLimitError) ErrorCode() string {
	return e.Code
}

func (e *PlanLimitError) ErrorDetails() any {
	return map[string]any{
		"planKey":  e.PlanKey,
		"feature":  e.Feature,
		"limit":    e.Limit,
		"consumed": e.Consumed,
	}
}

func (e *PlanLimitError) Unwrap() error {
	if e.Code == "plan_upgrade_required" {
		return ErrFeatureNotIncludedInPlan
	}
	return ErrPlanLimitExceeded
}

func NewPlanLimitError(planKey, feature, message string, limit, consumed int) *PlanLimitError {
	return &PlanLimitError{
		HTTPStatus: http.StatusForbidden,
		Code:       "plan_limit_exceeded",
		Message:    message,
		PlanKey:    planKey,
		Feature:    feature,
		Limit:      limit,
		Consumed:   consumed,
	}
}

func NewFeatureUpgradeError(planKey, feature, message string) *PlanLimitError {
	return &PlanLimitError{
		HTTPStatus: http.StatusForbidden,
		Code:       "plan_upgrade_required",
		Message:    message,
		PlanKey:    planKey,
		Feature:    feature,
	}
}

type PlanKey string

const (
	PlanFree    PlanKey = "free"
	PlanPro     PlanKey = "pro"
	PlanPremium PlanKey = "premium"
)

type SubscriptionStatus string

const (
	StatusCreated       SubscriptionStatus = "created"
	StatusAuthenticated SubscriptionStatus = "authenticated"
	StatusActive        SubscriptionStatus = "active"
	StatusPending       SubscriptionStatus = "pending"
	StatusHalted        SubscriptionStatus = "halted"
	StatusCancelled     SubscriptionStatus = "cancelled"
	StatusCompleted     SubscriptionStatus = "completed"
	StatusExpired       SubscriptionStatus = "expired"
)

func (s SubscriptionStatus) IsTerminal() bool {
	return s == StatusCancelled || s == StatusCompleted || s == StatusExpired
}

func (s SubscriptionStatus) IsLive() bool {
	return s == StatusAuthenticated || s == StatusActive || s == StatusPending || s == StatusHalted
}

func (s SubscriptionStatus) GrantsPaidEntitlements() bool {
	return s == StatusActive || s == StatusPending
}

const (
	MetricInvoicesIssued   = "invoices_issued"
	MetricAIActions        = "ai_actions"
	MetricWhatsAppMessages = "whatsapp_messages"
)

type PlanEntitlements struct {
	MonthlyInvoicesLimit     int  `json:"monthlyInvoicesLimit"`
	MonthlyAIActionsLimit    int  `json:"monthlyAiActionsLimit"`
	MaxTeamMembers           int  `json:"maxTeamMembers"`
	MonthlyWhatsappLimit     int  `json:"monthlyWhatsappLimit"`
	WhatsAppEnabled          bool `json:"whatsappEnabled"`
	AIReportsEnabled         bool `json:"aiReportsEnabled"`
	AdvancedAnalyticsEnabled bool `json:"advancedAnalyticsEnabled"`
	TeamManagementEnabled    bool `json:"teamManagementEnabled"`
}

type Plan struct {
	ID              string           `json:"id"`
	PlanKey         string           `json:"planKey"`
	Name            string           `json:"name"`
	Description     string           `json:"description"`
	BillingInterval string           `json:"billingInterval"`
	PriceMinor      int64            `json:"priceMinor"`
	Currency        string           `json:"currency"`
	Provider        string           `json:"provider"`
	ProviderPlanID  *string          `json:"providerPlanId"`
	Entitlements    PlanEntitlements `json:"entitlements"`
	IsActive        bool             `json:"isActive"`
}

type Subscription struct {
	ID                     string             `json:"id"`
	BusinessID             string             `json:"businessId"`
	PlanID                 string             `json:"planId"`
	PlanKey                string             `json:"planKey"`
	Provider               string             `json:"provider"`
	ProviderCustomerID     *string            `json:"providerCustomerId"`
	ProviderSubscriptionID *string            `json:"providerSubscriptionId"`
	ProviderPaymentID      *string            `json:"providerPaymentId"`
	CheckoutURL            *string            `json:"checkoutUrl"`
	Status                 SubscriptionStatus `json:"status"`
	TotalCount             int                `json:"totalCount"`
	PaidCount              int                `json:"paidCount"`
	CurrentPeriodStart     *time.Time         `json:"currentPeriodStart"`
	CurrentPeriodEnd       *time.Time         `json:"currentPeriodEnd"`
	CancelAtPeriodEnd      bool               `json:"cancelAtPeriodEnd"`
	CancelledAt            *time.Time         `json:"cancelledAt"`
	LastWebhookEventAt     *time.Time         `json:"-"`
	Version                int                `json:"version"`
	CreatedAt              time.Time          `json:"createdAt"`
	UpdatedAt              time.Time          `json:"updatedAt"`
}

type UsageMetric struct {
	Metric    string `json:"metric"`
	Consumed  int    `json:"consumed"`
	Limit     int    `json:"limit"`
	Unlimited bool   `json:"unlimited"`
}

type UsageSnapshot struct {
	PeriodKey        string      `json:"periodKey"`
	InvoicesIssued   UsageMetric `json:"invoicesIssued"`
	AIActions        UsageMetric `json:"aiActions"`
	WhatsAppMessages UsageMetric `json:"whatsappMessages"`
	TeamMembers      UsageMetric `json:"teamMembers"`
}

type BillingHistoryItem struct {
	ID                     string             `json:"id"`
	PlanKey                string             `json:"planKey"`
	PlanName               string             `json:"planName"`
	BillingInterval        string             `json:"billingInterval"`
	PriceMinor             int64              `json:"priceMinor"`
	Currency               string             `json:"currency"`
	Provider               string             `json:"provider"`
	ProviderSubscriptionID *string            `json:"providerSubscriptionId"`
	ProviderPaymentID      *string            `json:"providerPaymentId"`
	Status                 SubscriptionStatus `json:"status"`
	PaidCount              int                `json:"paidCount"`
	TotalCount             int                `json:"totalCount"`
	CurrentPeriodStart     *time.Time         `json:"currentPeriodStart"`
	CurrentPeriodEnd       *time.Time         `json:"currentPeriodEnd"`
	CancelAtPeriodEnd      bool               `json:"cancelAtPeriodEnd"`
	CancelledAt            *time.Time         `json:"cancelledAt"`
	CreatedAt              time.Time          `json:"createdAt"`
}

type SubscriptionSummary struct {
	EffectivePlanKey string               `json:"effectivePlanKey"`
	Subscription     *Subscription        `json:"subscription"`
	PendingCheckout  *Subscription        `json:"pendingCheckout"`
	Plan             Plan                 `json:"plan"`
	Entitlements     PlanEntitlements     `json:"entitlements"`
	Usage            UsageSnapshot        `json:"usage"`
	History          []BillingHistoryItem `json:"history"`
}

type CheckoutInput struct {
	PlanKey        string  `json:"planKey"`
	TotalCount     *int    `json:"totalCount"`
	IdempotencyKey *string `json:"-"`
}

type CheckoutPayload struct {
	Provider       string  `json:"provider"`
	KeyID          *string `json:"keyId"`
	SubscriptionID string  `json:"subscriptionId"`
	ShortURL       *string `json:"shortUrl"`
}

type CheckoutResult struct {
	Subscription Subscription    `json:"subscription"`
	Plan         Plan            `json:"plan"`
	Checkout     CheckoutPayload `json:"checkout"`
}

type CancelInput struct {
	CancelAtPeriodEnd *bool   `json:"cancelAtPeriodEnd"`
	Reason            *string `json:"reason"`
	ExpectedVersion   *int    `json:"-"`
	IdempotencyKey    *string `json:"-"`
}

type WebhookResult struct {
	Status             string  `json:"status"`
	EventID            string  `json:"eventId"`
	EventType          string  `json:"eventType"`
	SubscriptionStatus *string `json:"subscriptionStatus"`
}

type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

func CurrentPeriodKey(now time.Time) string {
	utc := now.UTC()
	return fmt.Sprintf("%04d-%02d", utc.Year(), int(utc.Month()))
}

func ParseIfMatchVersion(raw string) (*int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	trimmed = strings.TrimPrefix(trimmed, "W/")
	trimmed = strings.Trim(trimmed, `"`)
	val, err := strconv.Atoi(trimmed)
	if err != nil || val <= 0 {
		return nil, ErrInvalidIfMatch
	}
	return &val, nil
}
