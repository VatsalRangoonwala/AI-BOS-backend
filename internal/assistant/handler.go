package assistant

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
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

func (h *Handler) ConversationRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", h.ListConversations)
	r.Post("/", h.CreateConversation)
	r.Get("/{conversationId}", h.GetConversation)
	r.Delete("/{conversationId}", h.ArchiveConversation)
	r.Post("/{conversationId}/messages", h.SendMessage)
	r.Patch("/{conversationId}/messages/{messageId}/feedback", h.UpdateMessageFeedback)

	return r
}

func (h *Handler) AssistantRoutes() chi.Router {
	r := chi.NewRouter()

	r.Get("/usage", h.GetUsage)
	r.Post("/actions/{actionId}/confirm", h.ConfirmAction)
	r.Post("/actions/{actionId}/cancel", h.CancelAction)

	return r
}

func (h *Handler) ListConversations(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	limit := 25
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "limit must be a positive integer", nil, nil)
			return
		}
		limit = parsed
	}

	items, nextCursor, err := h.service.ListConversations(r.Context(), tenant.BusinessID, user.ID, ListConversationsQuery{
		Query:  r.URL.Query().Get("q"),
		Limit:  limit,
		Cursor: r.URL.Query().Get("cursor"),
	})
	if err != nil {
		respondServiceError(w, r, err, "Failed to list conversations")
		return
	}

	var cursorPtr *string
	if nextCursor != "" {
		cursorPtr = &nextCursor
	}
	httpserver.RespondJSON(w, r, http.StatusOK, struct {
		Conversations []AIConversationSummary `json:"conversations"`
		NextCursor    *string                 `json:"nextCursor"`
	}{
		Conversations: items,
		NextCursor:    cursorPtr,
	})
}

func (h *Handler) CreateConversation(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	var input CreateConversationInput
	if r.Body != nil {
		if err := decodeJSONBody(r, &input, true); err != nil {
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
			return
		}
	}

	conv, err := h.service.CreateConversation(r.Context(), tenant.BusinessID, user.ID, input, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to create conversation")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusCreated, conv)
}

func (h *Handler) GetConversation(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	convID := chi.URLParam(r, "conversationId")

	conv, err := h.service.GetConversation(r.Context(), tenant.BusinessID, user.ID, convID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to get conversation")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, conv)
}

func (h *Handler) ArchiveConversation(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	convID := chi.URLParam(r, "conversationId")

	archivedAt, err := h.service.ArchiveConversation(r.Context(), tenant.BusinessID, user.ID, convID, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to archive conversation")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]any{
		"id":         convID,
		"archivedAt": archivedAt,
	})
}

func (h *Handler) SendMessage(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	convID := chi.URLParam(r, "conversationId")

	var input SendMessageInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		input.IdempotencyKey = &key
	}

	prepared, err := h.service.PrepareMessageTurn(r.Context(), tenant.BusinessID, user.ID, tenant.Role, convID, input)
	if err != nil {
		respondServiceError(w, r, err, "Failed to prepare assistant message")
		return
	}

	PrepareSSEHeaders(w, h.service.StreamTimeout())
	meta := extractMeta(r)
	broker := NewSSEBroker(w, meta.RequestID)
	_ = h.service.ExecutePreparedTurn(r.Context(), prepared, broker, meta)
}

func (h *Handler) UpdateMessageFeedback(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	convID := chi.URLParam(r, "conversationId")
	msgID := chi.URLParam(r, "messageId")

	var input UpdateMessageFeedbackInput
	if err := decodeJSONBody(r, &input, false); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "Invalid JSON payload", nil, nil)
		return
	}

	msg, err := h.service.UpdateMessageFeedback(r.Context(), tenant.BusinessID, user.ID, convID, msgID, input)
	if err != nil {
		respondServiceError(w, r, err, "Failed to update message feedback")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, msg)
}

func (h *Handler) GetUsage(w http.ResponseWriter, r *http.Request) {
	tenant, _, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}

	usage, err := h.service.GetUsage(r.Context(), tenant.BusinessID)
	if err != nil {
		respondServiceError(w, r, err, "Failed to retrieve assistant usage")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, usage)
}

func (h *Handler) ConfirmAction(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	actionID := chi.URLParam(r, "actionId")

	var idemKey *string
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		idemKey = &key
	}

	res, err := h.service.ConfirmAction(r.Context(), tenant.BusinessID, user.ID, tenant.Role, actionID, idemKey, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to confirm assistant action")
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, res)
}

func (h *Handler) CancelAction(w http.ResponseWriter, r *http.Request) {
	tenant, user, ok := extractTenantAndUser(w, r)
	if !ok {
		return
	}
	actionID := chi.URLParam(r, "actionId")

	res, err := h.service.CancelAction(r.Context(), tenant.BusinessID, user.ID, actionID, extractMeta(r))
	if err != nil {
		respondServiceError(w, r, err, "Failed to cancel assistant action")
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
	var domErr *DomainError
	if errors.As(err, &domErr) {
		httpserver.RespondError(w, r, domErr.HTTPStatus, domErr.Code, domErr.Message, nil, nil)
		return
	}

	switch {
	case errors.Is(err, ErrInvalidQueryParameter), errors.Is(err, ErrInvalidIdempotencyKey):
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
	case errors.Is(err, ErrConversationNotFound), errors.Is(err, ErrMessageNotFound), errors.Is(err, ErrConfirmationNotFound):
		httpserver.RespondError(w, r, http.StatusNotFound, "not_found", err.Error(), nil, nil)
	case errors.Is(err, ErrQuotaExceeded):
		httpserver.RespondError(w, r, http.StatusForbidden, "assistant_quota_exceeded", err.Error(), nil, nil)
	case errors.Is(err, ErrConfirmationForbidden), errors.Is(err, ErrToolUnauthorized), errors.Is(err, businesses.ErrNotBusinessMember), errors.Is(err, businesses.ErrBusinessNotFound):
		httpserver.RespondError(w, r, http.StatusForbidden, "forbidden", err.Error(), nil, nil)
	case errors.Is(err, ErrConfirmationAlreadyHandled):
		httpserver.RespondError(w, r, http.StatusConflict, "action_already_confirmed", err.Error(), nil, nil)
	case errors.Is(err, ErrConfirmationCancelled):
		httpserver.RespondError(w, r, http.StatusConflict, "action_cancelled", err.Error(), nil, nil)
	case errors.Is(err, ErrConfirmationExpired):
		httpserver.RespondError(w, r, http.StatusConflict, "confirmation_expired", err.Error(), nil, nil)
	case errors.Is(err, ErrInvalidActionState):
		httpserver.RespondError(w, r, http.StatusConflict, "invalid_action_state", err.Error(), nil, nil)
	case errors.Is(err, ErrVersionConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "version_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrIdempotencyConflict):
		httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
	case errors.Is(err, ErrRateLimited):
		httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", err.Error(), nil, nil)
	case errors.Is(err, ErrProviderUnavailable):
		httpserver.RespondError(w, r, http.StatusServiceUnavailable, "assistant_provider_unavailable", err.Error(), nil, nil)
	default:
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", fallbackMsg, nil, nil)
	}
}
