package orders

import (
	"context"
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

	r.Get("/", h.ListOrders)
	r.Post("/", h.CreateOrder)
	r.Get("/{orderId}", h.GetOrder)
	r.Patch("/{orderId}", h.UpdateOrder)
	r.Post("/{orderId}/confirm", h.ConfirmOrder)
	r.Post("/{orderId}/process", h.ProcessOrder)
	r.Post("/{orderId}/complete", h.CompleteOrder)
	r.Post("/{orderId}/cancel", h.CancelOrder)

	return r
}

func (h *Handler) ListOrders(w http.ResponseWriter, r *http.Request) {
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

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(r.URL.Query().Get("from")); rawFrom != "" {
		parsed, err := ParseOrderDate(rawFrom)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "from must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		fromTime = &parsed
	}
	if rawTo := strings.TrimSpace(r.URL.Query().Get("to")); rawTo != "" {
		parsed, err := ParseOrderDate(rawTo)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "to must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		if len(rawTo) == 10 && !strings.ContainsAny(rawTo, "Tt") {
			parsed = parsed.Add(24*time.Hour - time.Nanosecond)
		}
		toTime = &parsed
	}

	ordersList, nextCursor, err := h.service.ListOrders(r.Context(), tenant.BusinessID, ListOrdersQuery{
		Query:      r.URL.Query().Get("q"),
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
		CustomerID: strings.TrimSpace(r.URL.Query().Get("customerId")),
		From:       fromTime,
		To:         toTime,
		Limit:      limit,
		Cursor:     r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list orders")
		return
	}

	type listResponse struct {
		Orders     []Order `json:"orders"`
		NextCursor *string `json:"nextCursor"`
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}

	httpserver.RespondJSON(w, r, http.StatusOK, listResponse{
		Orders:     ordersList,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) CreateOrder(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CreateOrderInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	order, err := h.service.CreateOrder(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to create order")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, order)
}

func (h *Handler) GetOrder(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	orderID := chi.URLParam(r, "orderId")

	order, err := h.service.GetOrder(r.Context(), tenant.BusinessID, orderID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve order")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, order)
}

type updateOrderPayload struct {
	CustomerID    *string          `json:"customerId"`
	OrderDate     *string          `json:"orderDate"`
	Status        *OrderStatus     `json:"status"`
	DiscountMinor *int64           `json:"discountMinor"`
	Notes         json.RawMessage  `json:"notes"`
	Items         []OrderLineInput `json:"items"`
}

func (h *Handler) UpdateOrder(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	orderID := chi.URLParam(r, "orderId")

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	var payload updateOrderPayload
	if err := decodeJSONBody(r, &payload, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	input := UpdateOrderInput{
		CustomerID:      payload.CustomerID,
		OrderDate:       payload.OrderDate,
		Status:          payload.Status,
		DiscountMinor:   payload.DiscountMinor,
		Items:           payload.Items,
		ExpectedVersion: expectedVersion,
	}
	if len(payload.Notes) > 0 {
		input.NotesProvided = true
		if string(payload.Notes) != "null" {
			var noteVal string
			if err := json.Unmarshal(payload.Notes, &noteVal); err != nil {
				httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "notes must be a string or null", nil, nil)
				return
			}
			input.Notes = &noteVal
		}
	}

	order, err := h.service.UpdateOrder(r.Context(), tenant.BusinessID, orderID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to update order")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, order)
}

func (h *Handler) ConfirmOrder(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, false, h.service.ConfirmOrder, "Failed to confirm order")
}

func (h *Handler) ProcessOrder(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, false, h.service.ProcessOrder, "Failed to process order")
}

func (h *Handler) CompleteOrder(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, false, h.service.CompleteOrder, "Failed to complete order")
}

func (h *Handler) CancelOrder(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, true, h.service.CancelOrder, "Failed to cancel order")
}

type cancelOrderPayload struct {
	Reason *string `json:"reason"`
}

func (h *Handler) handleTransition(
	w http.ResponseWriter,
	r *http.Request,
	allowReasonBody bool,
	fn func(ctx context.Context, businessID, orderID, userID string, input TransitionOrderInput, meta RequestMeta) (*Order, error),
	fallbackMsg string,
) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	orderID := chi.URLParam(r, "orderId")

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	input := TransitionOrderInput{
		ExpectedVersion: expectedVersion,
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	if allowReasonBody && r.Body != nil {
		var body cancelOrderPayload
		if err := decodeJSONBody(r, &body, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
		input.Reason = body.Reason
	}

	order, err := fn(r.Context(), tenant.BusinessID, orderID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, fallbackMsg)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, order)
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
	// Reject trailing non-whitespace tokens after the JSON object.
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

	switch {
	case errors.Is(err, ErrInvalidQueryParameter), errors.Is(err, ErrInvalidIdempotencyKey), errors.Is(err, ErrInvalidIfMatch):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
	case errors.Is(err, ErrOrderNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Order not found", nil, nil)
	case errors.Is(err, ErrCustomerNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "customer_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrProductNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "product_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrCurrencyMismatch), errors.Is(err, ErrInvalidOrderData):
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), nil, nil)
	case errors.Is(err, ErrOrderNumberExists):
		httpserver.RespondError(w, r, http.StatusConflict, "order_number_exists", err.Error(), nil, map[string]string{"orderNumber": "already in use"})
	case errors.Is(err, ErrInsufficientStock):
		httpserver.RespondError(w, r, http.StatusConflict, "insufficient_stock", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidOrderState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_order_state", err.Error(), nil, nil)
	case errors.Is(err, ErrVersionConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "version_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrIdempotencyConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
