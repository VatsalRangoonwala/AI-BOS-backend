package support

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/go-chi/chi/v5"
)

// RateLimiter checks whether a request key stays within the allowed quota.
type RateLimiter interface {
	Allow(ctx context.Context, key string, maxAttempts int64, window time.Duration) (bool, error)
}

const (
	contactRateLimitMaxAttempts int64 = 5
	contactRateLimitWindow            = 15 * time.Minute
	maxSupportPayloadBytes      int64 = 64 << 10
)

// Handler exposes HTTP routes for workspace support tickets and public contact inquiries.
type Handler struct {
	service *Service
	limiter RateLimiter
}

// NewHandler creates a support HTTP handler.
func NewHandler(service *Service, limiter RateLimiter) *Handler {
	return &Handler{
		service: service,
		limiter: limiter,
	}
}

// TicketRoutes mounts workspace-scoped ticket endpoints under /businesses/{businessId}/support-tickets.
func (h *Handler) TicketRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.ListTickets)
	r.Post("/", h.CreateTicket)
	return r
}

// ContactRoutes mounts public contact inquiry routes under /contact.
func (h *Handler) ContactRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.SubmitContactInquiry)
	return r
}

func extractMeta(r *http.Request) RequestMeta {
	return RequestMeta{
		IPAddress: extractClientIP(r),
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}
}

func extractClientIP(r *http.Request) string {
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		if first, _, ok := strings.Cut(forwarded, ","); ok {
			return normalizeIPAddress(first)
		}
		return normalizeIPAddress(forwarded)
	}
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		return normalizeIPAddress(realIP)
	}
	return normalizeIPAddress(r.RemoteAddr)
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxSupportPayloadBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing JSON data")
	}
	return nil
}

// ListTickets lists workspace support tickets for the authenticated tenant.
func (h *Handler) ListTickets(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	tickets, err := h.service.ListTickets(r.Context(), tenant.BusinessID)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to list support tickets", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]any{
		"tickets": tickets,
	})
}

// CreateTicket validates and stores a workspace support ticket.
func (h *Handler) CreateTicket(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	user, _ := authctx.UserFromContext(r.Context())

	var input CreateSupportTicketInput
	if err := decodeStrictJSON(w, r, &input); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	ticket, err := h.service.CreateTicket(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		var valErr *ValidationError
		if errors.As(err, &valErr) {
			httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", valErr.Message, nil, valErr.FieldErrors)
			return
		}
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to create support ticket", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, ticket)
}

// SubmitContactInquiry validates and persists a public contact inquiry with per-IP rate limiting.
func (h *Handler) SubmitContactInquiry(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	if h.limiter != nil && clientIP != "" {
		allowed, _ := h.limiter.Allow(r.Context(), "contact:"+clientIP, contactRateLimitMaxAttempts, contactRateLimitWindow)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many contact requests. Please wait before submitting again.", nil, nil)
			return
		}
	}

	var input ContactInquiryInput
	if err := decodeStrictJSON(w, r, &input); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	result, err := h.service.SubmitContactInquiry(r.Context(), input, clientIP)
	if err != nil {
		var valErr *ValidationError
		if errors.As(err, &valErr) {
			httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", valErr.Message, nil, valErr.FieldErrors)
			return
		}
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to submit contact inquiry", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusCreated, result)
}
