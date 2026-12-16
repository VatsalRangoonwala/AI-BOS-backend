package invoices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	r.Get("/", h.ListInvoices)
	r.Post("/", h.CreateInvoice)
	r.Get("/{invoiceId}", h.GetInvoice)
	r.Patch("/{invoiceId}", h.UpdateInvoice)
	r.Post("/{invoiceId}/issue", h.IssueInvoice)
	r.With(httpserver.RequireTenantRole("owner")).Post("/{invoiceId}/void", h.VoidInvoice)
	r.Get("/{invoiceId}/pdf", h.DownloadPDF)
	r.Post("/{invoiceId}/share", h.ShareInvoice)

	return r
}

func (h *Handler) ListInvoices(w http.ResponseWriter, r *http.Request) {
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
		parsed, err := ParseDate(rawFrom)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "from must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		fromTime = &parsed
	}
	if rawTo := strings.TrimSpace(r.URL.Query().Get("to")); rawTo != "" {
		parsed, err := ParseDate(rawTo)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "to must be a valid ISO-8601 timestamp or YYYY-MM-DD date", nil, nil)
			return
		}
		if len(rawTo) == 10 && !strings.ContainsAny(rawTo, "Tt") {
			parsed = parsed.Add(24*time.Hour - time.Nanosecond)
		}
		toTime = &parsed
	}

	invoicesList, nextCursor, err := h.service.ListInvoices(r.Context(), tenant.BusinessID, ListInvoicesQuery{
		Query:      r.URL.Query().Get("q"),
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
		CustomerID: strings.TrimSpace(r.URL.Query().Get("customerId")),
		OrderID:    strings.TrimSpace(r.URL.Query().Get("orderId")),
		From:       fromTime,
		To:         toTime,
		Limit:      limit,
		Cursor:     r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list invoices")
		return
	}

	type listResponse struct {
		Invoices   []Invoice `json:"invoices"`
		NextCursor *string   `json:"nextCursor"`
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}

	httpserver.RespondJSON(w, r, http.StatusOK, listResponse{
		Invoices:   invoicesList,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) CreateInvoice(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CreateInvoiceInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	invoice, err := h.service.CreateInvoice(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to create invoice")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, invoice)
}

func (h *Handler) GetInvoice(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	invoiceID := chi.URLParam(r, "invoiceId")

	invoice, err := h.service.GetInvoice(r.Context(), tenant.BusinessID, invoiceID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve invoice")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, invoice)
}

type updateInvoicePayload struct {
	CustomerID         *string            `json:"customerId"`
	InvoiceDate        *string            `json:"invoiceDate"`
	DueDate            *string            `json:"dueDate"`
	Reference          json.RawMessage    `json:"reference"`
	Notes              json.RawMessage    `json:"notes"`
	DiscountMinor      *int64             `json:"discountMinor"`
	TaxRateBasisPoints *int               `json:"taxRateBasisPoints"`
	Items              []InvoiceLineInput `json:"items"`
}

func (h *Handler) UpdateInvoice(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	invoiceID := chi.URLParam(r, "invoiceId")

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	var payload updateInvoicePayload
	if err := decodeJSONBody(r, &payload, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	input := UpdateInvoiceInput{
		CustomerID:         payload.CustomerID,
		InvoiceDate:        payload.InvoiceDate,
		DueDate:            payload.DueDate,
		DiscountMinor:      payload.DiscountMinor,
		TaxRateBasisPoints: payload.TaxRateBasisPoints,
		Items:              payload.Items,
		ExpectedVersion:    expectedVersion,
	}
	if len(payload.Reference) > 0 {
		input.ReferenceProvided = true
		if !bytes.Equal(bytes.TrimSpace(payload.Reference), []byte("null")) {
			var refVal string
			if err := json.Unmarshal(payload.Reference, &refVal); err != nil {
				httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "reference must be a string or null", nil, nil)
				return
			}
			input.Reference = &refVal
		}
	}
	if len(payload.Notes) > 0 {
		input.NotesProvided = true
		if !bytes.Equal(bytes.TrimSpace(payload.Notes), []byte("null")) {
			var noteVal string
			if err := json.Unmarshal(payload.Notes, &noteVal); err != nil {
				httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "notes must be a string or null", nil, nil)
				return
			}
			input.Notes = &noteVal
		}
	}

	invoice, err := h.service.UpdateInvoice(r.Context(), tenant.BusinessID, invoiceID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to update invoice")
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, invoice)
}

func (h *Handler) IssueInvoice(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, false, h.service.IssueInvoice, "Failed to issue invoice")
}

func (h *Handler) VoidInvoice(w http.ResponseWriter, r *http.Request) {
	h.handleTransition(w, r, true, h.service.VoidInvoice, "Failed to void invoice")
}

type voidInvoicePayload struct {
	Reason *string `json:"reason"`
}

func (h *Handler) handleTransition(
	w http.ResponseWriter,
	r *http.Request,
	allowReasonBody bool,
	fn func(ctx context.Context, businessID, invoiceID, userID string, input TransitionInvoiceInput, meta RequestMeta) (*Invoice, error),
	fallbackMsg string,
) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	invoiceID := chi.URLParam(r, "invoiceId")

	expectedVersion, err := ParseIfMatchVersion(r.Header.Get("If-Match"))
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_if_match", err.Error(), nil, nil)
		return
	}

	input := TransitionInvoiceInput{
		ExpectedVersion: expectedVersion,
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	if allowReasonBody && r.Body != nil {
		var body voidInvoicePayload
		if err := decodeJSONBody(r, &body, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
		input.Reason = body.Reason
	}

	invoice, err := fn(r.Context(), tenant.BusinessID, invoiceID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, fallbackMsg)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, invoice)
}

func (h *Handler) DownloadPDF(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	invoiceID := chi.URLParam(r, "invoiceId")

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "url" {
		res, err := h.service.GetPDFDownloadURL(r.Context(), tenant.BusinessID, invoiceID)
		if err != nil {
			respondServiceError(w, r, err, "Failed to generate signed invoice PDF URL")
			return
		}
		httpserver.RespondJSON(w, r, http.StatusOK, res)
		return
	}
	if format != "" && format != "pdf" {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "format must be pdf or url", nil, nil)
		return
	}

	inv, pdfBytes, err := h.service.RenderPDF(r.Context(), tenant.BusinessID, invoiceID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to generate invoice PDF")
		return
	}

	filename := SanitizePDFFilename(inv.InvoiceNumber) + ".pdf"
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(pdfBytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

func (h *Handler) ShareInvoice(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	invoiceID := chi.URLParam(r, "invoiceId")

	var input ShareInvoiceInput
	if r.Body != nil {
		if err := decodeJSONBody(r, &input, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
	}

	res, err := h.service.ShareInvoice(r.Context(), tenant.BusinessID, invoiceID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to share invoice")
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
	case errors.Is(err, ErrInvalidQueryParameter), errors.Is(err, ErrInvalidIdempotencyKey), errors.Is(err, ErrInvalidIfMatch):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
	case errors.Is(err, ErrInvoiceNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Invoice not found", nil, nil)
	case errors.Is(err, ErrCustomerNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "customer_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrOrderNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "order_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrProductNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "product_not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrCurrencyMismatch), errors.Is(err, ErrOrderCustomerMismatch):
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), nil, nil)
	case errors.Is(err, ErrOrderCancelled):
		httpserver.RespondError(w, r, http.StatusConflict, "order_cancelled", err.Error(), nil, nil)
	case errors.Is(err, ErrOrderAlreadyInvoiced):
		httpserver.RespondError(w, r, http.StatusConflict, "order_already_invoiced", err.Error(), nil, nil)
	case errors.Is(err, ErrInsufficientStock):
		httpserver.RespondError(w, r, http.StatusConflict, "insufficient_stock", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidInvoiceState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_invoice_state", err.Error(), nil, nil)
	case errors.Is(err, ErrInvoiceHasPayments):
		httpserver.RespondError(w, r, http.StatusConflict, "invoice_has_payments", err.Error(), nil, nil)
	case errors.Is(err, ErrVersionConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "version_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrIdempotencyConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrStorageUnavailable):
		httpserver.RespondError(w, r, http.StatusServiceUnavailable, "storage_unavailable", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
