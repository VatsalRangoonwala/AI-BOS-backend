package payments

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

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

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", h.ListPayments)
	r.Post("/", h.RecordPayment)
	r.Get("/{paymentId}", h.GetPayment)
	r.Post("/{paymentId}/allocations", h.AllocatePayment)

	return r
}

func (h *Handler) ReminderRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", h.ListReminders)
	r.Post("/", h.CreateReminder)
	r.Post("/{reminderId}/cancel", h.CancelReminder)

	return r
}

func (h *Handler) ListPayments(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	limit := 25
	if limitStr := strings.TrimSpace(r.URL.Query().Get("limit")); limitStr != "" {
		parsed, err := strconv.Atoi(limitStr)
		if err != nil || parsed <= 0 {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "limit must be a positive integer", nil, nil)
			return
		}
		limit = parsed
	}

	unallocatedOnly := false
	if rawFlag := strings.TrimSpace(r.URL.Query().Get("unallocatedOnly")); rawFlag != "" {
		parsed, err := strconv.ParseBool(rawFlag)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "unallocatedOnly must be a boolean", nil, nil)
			return
		}
		unallocatedOnly = parsed
	}

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(r.URL.Query().Get("from")); rawFrom != "" {
		parsed, err := ParseTimestamp(rawFrom)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "from must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		fromTime = &parsed
	}
	if rawTo := strings.TrimSpace(r.URL.Query().Get("to")); rawTo != "" {
		parsed, err := ParseTimestamp(rawTo)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "to must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		if len(rawTo) == 10 && !strings.ContainsAny(rawTo, "Tt") {
			parsed = parsed.Add(24*time.Hour - time.Nanosecond)
		}
		toTime = &parsed
	}

	list, nextCursor, err := h.service.ListPayments(r.Context(), tenant.BusinessID, ListPaymentsQuery{
		Query:           r.URL.Query().Get("q"),
		CustomerID:      strings.TrimSpace(r.URL.Query().Get("customerId")),
		InvoiceID:       strings.TrimSpace(r.URL.Query().Get("invoiceId")),
		Method:          strings.TrimSpace(r.URL.Query().Get("method")),
		Status:          strings.TrimSpace(r.URL.Query().Get("status")),
		UnallocatedOnly: unallocatedOnly,
		From:            fromTime,
		To:              toTime,
		Limit:           limit,
		Cursor:          r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list payments")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}

	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Payments   []Payment `json:"payments"`
		NextCursor *string   `json:"nextCursor"`
	}{
		Payments:   list,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) RecordPayment(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CreatePaymentInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	payment, err := h.service.RecordPayment(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to record payment")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, payment)
}

func (h *Handler) GetPayment(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	paymentID := chi.URLParam(r, "paymentId")

	payment, err := h.service.GetPayment(r.Context(), tenant.BusinessID, paymentID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve payment")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, payment)
}

func (h *Handler) AllocatePayment(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	paymentID := chi.URLParam(r, "paymentId")

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	var input AllocatePaymentInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}
	input.ExpectedVersion = expectedVersion
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	payment, err := h.service.AllocatePayment(r.Context(), tenant.BusinessID, paymentID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to allocate payment")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, payment)
}

func (h *Handler) ListReminders(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	limit := 25
	if limitStr := strings.TrimSpace(r.URL.Query().Get("limit")); limitStr != "" {
		parsed, err := strconv.Atoi(limitStr)
		if err != nil || parsed <= 0 {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "limit must be a positive integer", nil, nil)
			return
		}
		limit = parsed
	}

	list, nextCursor, err := h.service.ListReminders(r.Context(), tenant.BusinessID, ListRemindersQuery{
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
		Channel:    strings.TrimSpace(r.URL.Query().Get("channel")),
		CustomerID: strings.TrimSpace(r.URL.Query().Get("customerId")),
		InvoiceID:  strings.TrimSpace(r.URL.Query().Get("invoiceId")),
		Limit:      limit,
		Cursor:     r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list payment reminders")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}

	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Reminders  []PaymentReminder `json:"reminders"`
		NextCursor *string           `json:"nextCursor"`
	}{
		Reminders:  list,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) CreateReminder(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CreateReminderInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	rem, err := h.service.CreateReminder(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to create payment reminder")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, rem)
}

func (h *Handler) CancelReminder(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	reminderID := chi.URLParam(r, "reminderId")

	var keyPtr *string
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		keyPtr = &key
	}

	rem, err := h.service.CancelReminder(r.Context(), tenant.BusinessID, reminderID, user.ID, keyPtr, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to cancel payment reminder")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, rem)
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
	case errors.Is(err, ErrInvalidQueryParameter), errors.Is(err, ErrInvalidIdempotencyKey), errors.Is(err, ErrInvalidIfMatch):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
	case errors.Is(err, ErrPaymentNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Payment not found", nil, nil)
	case errors.Is(err, ErrReminderNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Payment reminder not found", nil, nil)
	case errors.Is(err, ErrCustomerNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "customer_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrInvoiceNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "invoice_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrInvoiceCustomerMismatch), errors.Is(err, ErrCurrencyMismatch):
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidPaymentState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_payment_state", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidInvoiceState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_invoice_state", err.Error(), nil, nil)
	case errors.Is(err, ErrAllocationExceedsPayment):
		httpserver.RespondError(w, r, http.StatusConflict, "allocation_exceeds_payment", err.Error(), nil, nil)
	case errors.Is(err, ErrAllocationExceedsInvoice):
		httpserver.RespondError(w, r, http.StatusConflict, "allocation_exceeds_invoice", err.Error(), nil, nil)
	case errors.Is(err, ErrDuplicateAllocation):
		httpserver.RespondError(w, r, http.StatusConflict, "duplicate_allocation", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidReminderState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_reminder_state", err.Error(), nil, nil)
	case errors.Is(err, ErrVersionConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "version_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrIdempotencyConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
