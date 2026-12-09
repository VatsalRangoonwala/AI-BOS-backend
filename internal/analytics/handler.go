package analytics

import (
	"errors"
	"net/http"
	"strconv"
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

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/summary", h.GetSummary)
	r.Get("/sales", h.GetSales)
	r.Get("/inventory", h.GetInventory)
	r.Get("/customers", h.GetCustomers)

	return r
}

func (h *Handler) GetSummary(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	summary, err := h.service.GetDashboardSummary(
		r.Context(),
		tenant.BusinessID,
		strings.TrimSpace(r.URL.Query().Get("from")),
		strings.TrimSpace(r.URL.Query().Get("to")),
	)
	if err != nil {
		respondServiceError(w, r, err, "Failed to compute dashboard summary")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, summary)
}

func (h *Handler) GetSales(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	granularity := Granularity(strings.TrimSpace(r.URL.Query().Get("granularity")))
	sales, err := h.service.GetSalesAnalytics(
		r.Context(),
		tenant.BusinessID,
		granularity,
		strings.TrimSpace(r.URL.Query().Get("from")),
		strings.TrimSpace(r.URL.Query().Get("to")),
	)
	if err != nil {
		respondServiceError(w, r, err, "Failed to compute sales analytics")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, sales)
}

func (h *Handler) GetInventory(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	limit, ok := parseLimitParam(w, r, 50)
	if !ok {
		return
	}

	inv, err := h.service.GetInventoryAnalytics(
		r.Context(),
		tenant.BusinessID,
		strings.TrimSpace(r.URL.Query().Get("from")),
		strings.TrimSpace(r.URL.Query().Get("to")),
		limit,
	)
	if err != nil {
		respondServiceError(w, r, err, "Failed to compute inventory analytics")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, inv)
}

func (h *Handler) GetCustomers(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	limit, ok := parseLimitParam(w, r, 50)
	if !ok {
		return
	}

	cust, err := h.service.GetCustomerAnalytics(
		r.Context(),
		tenant.BusinessID,
		strings.TrimSpace(r.URL.Query().Get("from")),
		strings.TrimSpace(r.URL.Query().Get("to")),
		limit,
	)
	if err != nil {
		respondServiceError(w, r, err, "Failed to compute customer analytics")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, cust)
}

func parseLimitParam(w http.ResponseWriter, r *http.Request, defaultLimit int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return defaultLimit, true
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "limit must be a positive integer", nil, nil)
		return 0, false
	}
	if parsed > 100 {
		parsed = 100
	}
	return parsed, true
}

func respondServiceError(w http.ResponseWriter, r *http.Request, err error, fallbackMsg string) {
	switch {
	case errors.Is(err, ErrInvalidQueryParameter):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid analytics query parameter", nil, nil)
	case errors.Is(err, ErrBusinessNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Business not found", nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
