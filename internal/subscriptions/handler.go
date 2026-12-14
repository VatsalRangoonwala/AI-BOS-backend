package subscriptions

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/go-chi/chi/v5"
)

type Handler struct {
	service *Service
}

func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

func (h *Handler) PublicPlanRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.ListPlans)
	return r
}

func (h *Handler) TenantRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.GetSubscription)
	r.With(httpserver.RequireTenantRole("owner")).Post("/checkout", h.CreateCheckout)
	r.With(httpserver.RequireTenantRole("owner")).Post("/cancel", h.CancelSubscription)
	return r
}

func (h *Handler) WebhookRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/razorpay", h.HandleRazorpayWebhook)
	return r
}

func (h *Handler) ListPlans(w http.ResponseWriter, r *http.Request) {
	plans, err := h.service.ListPlans(r.Context())
	if err != nil {
		respondServiceError(w, r, err, "Failed to list plans")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Plans []Plan `json:"plans"`
	}{Plans: plans})
}

func (h *Handler) GetSubscription(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	summary, err := h.service.GetSubscriptionSummary(r.Context(), tenant.BusinessID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve subscription")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, summary)
}

func (h *Handler) CreateCheckout(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CheckoutInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	res, err := h.service.CreateCheckout(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to create subscription checkout")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusCreated, res)
}

func (h *Handler) CancelSubscription(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	var input CancelInput
	if r.Body != nil {
		if err := decodeJSONBody(r, &input, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
	}
	input.ExpectedVersion = expectedVersion
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	summary, err := h.service.CancelSubscription(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to cancel subscription")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, summary)
}

func (h *Handler) HandleRazorpayWebhook(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpserver.RespondError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Webhook body exceeds size limit", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Failed to read webhook body", nil, nil)
		return
	}

	signature := r.Header.Get("X-Razorpay-Signature")
	eventID := r.Header.Get("X-Razorpay-Event-Id")
	res, err := h.service.HandleRazorpayWebhook(r.Context(), rawBody, signature, eventID, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to process Razorpay webhook")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, res)
}

func extractTenantAndUser(w http.ResponseWriter, r *http.Request) (authctx.TenantContext, authctx.AuthUser, bool) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return authctx.TenantContext{}, authctx.AuthUser{}, false
	}
	user, _ := authctx.UserFromContext(r.Context())
	return tenant, user, true
}

func extractMeta(r *http.Request) RequestMeta {
	return RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}
}

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func respondServiceError(w http.ResponseWriter, r *http.Request, err error, fallbackMsg string) {
	var valErr *ValidationError
	if errors.As(err, &valErr) {
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", valErr.Message, nil, valErr.FieldErrors)
		return
	}
	if httpserver.RespondIfCodedError(w, r, err) {
		return
	}

	switch {
	case errors.Is(err, ErrInvalidIdempotencyKey), errors.Is(err, ErrInvalidIfMatch), errors.Is(err, ErrInvalidWebhookPayload):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
	case errors.Is(err, ErrWebhookUnauthorized):
		httpserver.RespondError(w, r, http.StatusUnauthorized, "invalid_webhook_signature", err.Error(), nil, nil)
	case errors.Is(err, ErrPlanNotFound), errors.Is(err, ErrSubscriptionNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrPlanInactive), errors.Is(err, ErrPlanNotSubscribable), errors.Is(err, ErrBillingProviderRejected):
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), nil, nil)
	case errors.Is(err, ErrNoActivePaidSubscription), errors.Is(err, ErrInvalidSubscriptionState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_subscription_state", err.Error(), nil, nil)
	case errors.Is(err, ErrVersionConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "version_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrIdempotencyConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrBillingProviderUnavailable), errors.Is(err, ErrWebhookSecretUnconfigured):
		httpserver.RespondError(w, r, http.StatusServiceUnavailable, "billing_provider_unavailable", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
