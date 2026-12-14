package notifications

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

func (h *Handler) NotificationRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", h.ListNotifications)
	r.Post("/read-all", h.MarkAllRead)
	r.Patch("/{notificationId}", h.UpdateReadState)
	r.Delete("/{notificationId}", h.DeleteNotification)

	return r
}

func (h *Handler) PreferenceRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", h.GetPreferences)
	r.With(httpserver.RequireTenantRole("owner", "admin")).Patch("/", h.UpdatePreferences)

	return r
}

func (h *Handler) DeliveryRoutes() chi.Router {
	r := chi.NewRouter()

	r.Use(httpserver.RequireTenantRole("owner", "admin"))
	r.Get("/", h.ListDeliveries)

	return r
}

func (h *Handler) OutboxRoutes() chi.Router {
	r := chi.NewRouter()

	r.Use(httpserver.RequireTenantRole("owner", "admin"))
	r.Get("/", h.ListOutboxEvents)
	r.Post("/{eventId}/replay", h.ReplayOutboxEvent)

	return r
}

func (h *Handler) ListNotifications(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	limit, ok := parseLimit(w, r, 25)
	if !ok {
		return
	}

	unreadOnly := false
	if raw := strings.TrimSpace(r.URL.Query().Get("unreadOnly")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "unreadOnly must be a boolean", nil, nil)
			return
		}
		unreadOnly = parsed
	}

	list, unreadCount, nextCursor, err := h.service.ListNotifications(r.Context(), tenant.BusinessID, ListNotificationsQuery{
		Category:   strings.TrimSpace(r.URL.Query().Get("category")),
		UnreadOnly: unreadOnly,
		Limit:      limit,
		Cursor:     r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list notifications")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Notifications []Notification `json:"notifications"`
		UnreadCount   int            `json:"unreadCount"`
		NextCursor    *string        `json:"nextCursor"`
	}{
		Notifications: list,
		UnreadCount:   unreadCount,
		NextCursor:    cursorPtr,
	})
}

type updateNotificationPayload struct {
	IsRead *bool `json:"isRead"`
}

func (h *Handler) UpdateReadState(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	notificationID := chi.URLParam(r, "notificationId")

	var payload updateNotificationPayload
	if err := decodeJSONBody(r, &payload, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}
	if payload.IsRead == nil {
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", "isRead is required", nil, map[string]string{"isRead": "is required"})
		return
	}

	n, err := h.service.UpdateNotificationReadState(r.Context(), tenant.BusinessID, notificationID, user.ID, *payload.IsRead, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to update notification")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, n)
}

type markAllReadPayload struct {
	Category *NotificationCategory `json:"category"`
}

func (h *Handler) MarkAllRead(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var payload markAllReadPayload
	if r.Body != nil {
		if err := decodeJSONBody(r, &payload, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
	}

	updatedCount, err := h.service.MarkAllNotificationsRead(r.Context(), tenant.BusinessID, user.ID, payload.Category, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to mark notifications as read")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		UpdatedCount int `json:"updatedCount"`
	}{
		UpdatedCount: updatedCount,
	})
}

func (h *Handler) DeleteNotification(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	notificationID := chi.URLParam(r, "notificationId")

	if err := h.service.DeleteNotification(r.Context(), tenant.BusinessID, notificationID, user.ID, extractMeta(r)); err != nil {
		respondServiceError(w, r, err, "Failed to dismiss notification")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{
		"message": "Notification dismissed",
	})
}

func (h *Handler) GetPreferences(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}

	prefs, err := h.service.GetPreferences(r.Context(), tenant.BusinessID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve notification preferences")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, prefs)
}

type updatePreferencesPayload struct {
	EmailEnabled            *bool           `json:"emailEnabled"`
	SMSEnabled              *bool           `json:"smsEnabled"`
	WhatsAppEnabled         *bool           `json:"whatsappEnabled"`
	PaymentRemindersEnabled *bool           `json:"paymentRemindersEnabled"`
	StockAlertsEnabled      *bool           `json:"stockAlertsEnabled"`
	OrderUpdatesEnabled     *bool           `json:"orderUpdatesEnabled"`
	WeeklySummaryEnabled    *bool           `json:"weeklySummaryEnabled"`
	NotificationEmail       json.RawMessage `json:"notificationEmail"`
	WhatsAppPhone           json.RawMessage `json:"whatsappPhone"`
	SMSPhone                json.RawMessage `json:"smsPhone"`
	WhatsAppOptedIn         *bool           `json:"whatsappOptedIn"`
}

func (h *Handler) UpdatePreferences(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var payload updatePreferencesPayload
	if err := decodeJSONBody(r, &payload, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	input := UpdatePreferencesInput{
		EmailEnabled:            payload.EmailEnabled,
		SMSEnabled:              payload.SMSEnabled,
		WhatsAppEnabled:         payload.WhatsAppEnabled,
		PaymentRemindersEnabled: payload.PaymentRemindersEnabled,
		StockAlertsEnabled:      payload.StockAlertsEnabled,
		OrderUpdatesEnabled:     payload.OrderUpdatesEnabled,
		WeeklySummaryEnabled:    payload.WeeklySummaryEnabled,
		WhatsAppOptedIn:         payload.WhatsAppOptedIn,
	}

	var err error
	input.NotificationEmail, input.NotificationEmailProvided, err = parseOptionalStringRaw(payload.NotificationEmail)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "notificationEmail must be a string or null", nil, nil)
		return
	}
	input.WhatsAppPhone, input.WhatsAppPhoneProvided, err = parseOptionalStringRaw(payload.WhatsAppPhone)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "whatsappPhone must be a string or null", nil, nil)
		return
	}
	input.SMSPhone, input.SMSPhoneProvided, err = parseOptionalStringRaw(payload.SMSPhone)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "smsPhone must be a string or null", nil, nil)
		return
	}

	prefs, err := h.service.UpdatePreferences(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to update notification preferences")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, prefs)
}

func (h *Handler) ListDeliveries(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	limit, ok := parseLimit(w, r, 25)
	if !ok {
		return
	}

	list, nextCursor, err := h.service.ListDeliveries(r.Context(), tenant.BusinessID, ListDeliveriesQuery{
		Channel: strings.TrimSpace(r.URL.Query().Get("channel")),
		Status:  strings.TrimSpace(r.URL.Query().Get("status")),
		Limit:   limit,
		Cursor:  r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list notification deliveries")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Deliveries []NotificationDelivery `json:"deliveries"`
		NextCursor *string                `json:"nextCursor"`
	}{
		Deliveries: list,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) ListOutboxEvents(w http.ResponseWriter, r *http.Request) {
	tenant, ok := authctx.TenantFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", "Tenant context missing", nil, nil)
		return
	}
	limit, ok := parseLimit(w, r, 25)
	if !ok {
		return
	}

	list, nextCursor, err := h.service.ListOutboxEvents(r.Context(), tenant.BusinessID, ListOutboxQuery{
		Status:    strings.TrimSpace(r.URL.Query().Get("status")),
		EventType: strings.TrimSpace(r.URL.Query().Get("eventType")),
		Limit:     limit,
		Cursor:    r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list outbox events")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Events     []OutboxEventSummary `json:"events"`
		NextCursor *string              `json:"nextCursor"`
	}{
		Events:     list,
		NextCursor: cursorPtr,
	})
}

func (h *Handler) ReplayOutboxEvent(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	eventID := chi.URLParam(r, "eventId")

	ev, err := h.service.ReplayOutboxEvent(r.Context(), tenant.BusinessID, eventID, user.ID, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to replay outbox event")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, ev)
}

func parseOptionalStringRaw(raw json.RawMessage) (*string, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true, nil
	}
	var val string
	if err := json.Unmarshal(raw, &val); err != nil {
		return nil, false, err
	}
	return &val, true, nil
}

func parseLimit(w http.ResponseWriter, r *http.Request, defaultLimit int) (int, bool) {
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
	case errors.Is(err, ErrInvalidQueryParameter):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid query parameter", nil, nil)
	case errors.Is(err, ErrNotificationNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Notification not found", nil, nil)
	case errors.Is(err, ErrOutboxEventNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Outbox event not found", nil, nil)
	case errors.Is(err, ErrInvalidOutboxState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_outbox_state", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
