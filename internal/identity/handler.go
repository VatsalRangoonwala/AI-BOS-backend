package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/ratelimit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/go-chi/chi/v5"
)

type Handler struct {
	identityService *Service
	businessService *businesses.Service
	rateLimiter     *ratelimit.Limiter
	isProduction    bool
}

func NewHandler(
	identityService *Service,
	businessService *businesses.Service,
	rateLimiter *ratelimit.Limiter,
	isProduction bool,
) *Handler {
	return &Handler{
		identityService: identityService,
		businessService: businessService,
		rateLimiter:     rateLimiter,
		isProduction:    isProduction,
	}
}

func (h *Handler) Routes(jwtSecret []byte) chi.Router {
	r := chi.NewRouter()

	r.Get("/csrf", h.GetCSRF)
	r.Post("/register", h.Register)
	r.Post("/login", h.Login)
	r.Post("/refresh", h.Refresh)
	r.Post("/verify-email", h.VerifyEmail)
	r.Post("/forgot-password", h.ForgotPassword)
	r.Post("/reset-password", h.ResetPassword)

	r.Group(func(optionalAuth chi.Router) {
		optionalAuth.Use(httpserver.Authenticate(jwtSecret))
		optionalAuth.Use(httpserver.RequireCSRFForCookies)
		optionalAuth.Post("/resend-verification", h.ResendVerification)
	})

	r.Group(func(protected chi.Router) {
		protected.Use(httpserver.Authenticate(jwtSecret))
		protected.Use(httpserver.RequireAuth)
		protected.Use(httpserver.RequireCSRFForCookies)
		protected.Post("/logout", h.Logout)
		protected.Post("/change-password", h.ChangePassword)
	})

	return r
}

func (h *Handler) MeRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.GetMe)
	r.Patch("/", h.UpdateMe)
	r.Get("/invitations", h.ListInvitations)
	r.Post("/invitations/{invitationId}/accept", h.AcceptInvitation)
	r.Get("/sessions", h.ListSessions)
	r.Post("/sessions/revoke-others", h.RevokeOtherSessions)
	r.Delete("/sessions/{sessionId}", h.RevokeSession)
	return r
}

func (h *Handler) GetCSRF(w http.ResponseWriter, r *http.Request) {
	token := ""
	if cookie, err := r.Cookie(httpserver.CSRFCookieName); err == nil {
		trimmed := strings.TrimSpace(cookie.Value)
		if len(trimmed) >= 16 && !strings.ContainsAny(trimmed, " \t\r\n;") {
			token = trimmed
		}
	}
	if token == "" {
		generated, err := security.GenerateRandomToken(32)
		if err != nil {
			httpserver.RespondError(w, r, http.StatusInternalServerError, "internal_error", "Failed to issue CSRF token", nil, nil)
			return
		}
		token = generated
	}
	h.setCSRFCookie(w, token)
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"csrfToken": token})
}

type registerPayload struct {
	Email        string `json:"email"`
	Password     string `json:"password"`
	FullName     string `json:"fullName"`
	Mobile       string `json:"mobile"`
	BusinessName string `json:"businessName"`
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	// Rate limiting: 10 attempts per minute per IP
	if h.rateLimiter != nil {
		ip := clientIP(r)
		allowed, _ := h.rateLimiter.Allow(r.Context(), "register:"+ip, 10, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many registration attempts. Please try again later.", nil, nil)
			return
		}
	}

	var req registerPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_json", "Malformed request body", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	result, err := h.identityService.Register(r.Context(), RegisterInput(req), meta)
	if err != nil {
		if errors.Is(err, ErrUserAlreadyExists) {
			httpserver.RespondError(w, r, http.StatusConflict, "user_already_exists", "An account with this email already exists", nil, nil)
			return
		}
		if errors.Is(err, ErrPasswordTooShort) {
			httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "password_too_short", "Password must be at least 8 characters long", nil, map[string]string{"password": "minimum 8 characters"})
			return
		}
		httpserver.RespondError(w, r, http.StatusBadRequest, "registration_failed", err.Error(), nil, nil)
		return
	}

	h.clearSessionCookies(w)
	httpserver.RespondJSON(w, r, http.StatusCreated, result)
}

type loginPayload struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	// Rate limiting: 10 login attempts per minute per IP
	if h.rateLimiter != nil {
		ip := clientIP(r)
		allowed, _ := h.rateLimiter.Allow(r.Context(), "login:"+ip, 10, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many login attempts. Please try again later.", nil, nil)
			return
		}
	}

	var req loginPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_json", "Malformed request body", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	tokens, err := h.identityService.Login(r.Context(), LoginInput(req), meta)
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			httpserver.RespondError(w, r, http.StatusUnauthorized, "invalid_credentials", "Invalid email or password", nil, nil)
			return
		}
		if errors.Is(err, ErrAccountSuspended) {
			httpserver.RespondError(w, r, http.StatusForbidden, "account_suspended", "Account has been suspended", nil, nil)
			return
		}
		if errors.Is(err, ErrEmailNotVerified) {
			httpserver.RespondError(w, r, http.StatusForbidden, "email_not_verified", "Please verify your email address before signing in", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusBadRequest, "login_failed", err.Error(), nil, nil)
		return
	}

	h.setSessionCookies(w, tokens)
	httpserver.RespondJSON(w, r, http.StatusOK, tokens)
}

type refreshPayload struct {
	RefreshToken string `json:"refreshToken"`
}

func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	refreshToken := ""
	usedCookie := false
	var req refreshPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err == nil && req.RefreshToken != "" {
		refreshToken = req.RefreshToken
	} else if cookie, err := r.Cookie(httpserver.RefreshCookieName); err == nil && cookie.Value != "" {
		refreshToken = cookie.Value
		usedCookie = true
	}

	if refreshToken == "" {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "missing_refresh_token", "Refresh token is missing", nil, nil)
		return
	}
	if usedCookie && !httpserver.ValidateCSRF(r) {
		httpserver.RespondError(w, r, http.StatusForbidden, "csrf_invalid", "Missing or invalid CSRF token", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	tokens, err := h.identityService.Refresh(r.Context(), refreshToken, meta)
	if err != nil {
		if errors.Is(err, ErrEmailNotVerified) {
			h.clearSessionCookies(w)
			httpserver.RespondError(w, r, http.StatusForbidden, "email_not_verified", "Please verify your email address before refreshing your session", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusUnauthorized, "invalid_refresh_token", "Refresh session is invalid or expired", nil, nil)
		return
	}

	h.setSessionCookies(w, tokens)
	httpserver.RespondJSON(w, r, http.StatusOK, tokens)
}

func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	refreshToken := ""
	if cookie, err := r.Cookie("aibos_refresh_token"); err == nil {
		refreshToken = cookie.Value
	}

	user, _ := authctx.UserFromContext(r.Context())
	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	if refreshToken != "" {
		_ = h.identityService.Logout(r.Context(), refreshToken, user.ID, meta)
	}

	h.clearSessionCookies(w)
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "Logged out successfully"})
}

type verifyEmailPayload struct {
	Token string `json:"token"`
}

func (h *Handler) VerifyEmail(w http.ResponseWriter, r *http.Request) {
	if h.rateLimiter != nil {
		allowed, _ := h.rateLimiter.Allow(r.Context(), "verify-email:"+clientIP(r), 10, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many verification attempts. Please try again later.", nil, nil)
			return
		}
	}

	var req verifyEmailPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "Verification token is required", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	if err := h.identityService.VerifyEmail(r.Context(), req.Token, meta); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_token", "Verification token is invalid or expired", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "Email verified successfully"})
}

type resendVerificationPayload struct {
	Email string `json:"email"`
}

func (h *Handler) ResendVerification(w http.ResponseWriter, r *http.Request) {
	if h.rateLimiter != nil {
		allowed, _ := h.rateLimiter.Allow(r.Context(), "resend-verification:ip:"+clientIP(r), 5, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many verification email requests. Please try again later.", nil, nil)
			return
		}
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	if user, ok := authctx.UserFromContext(r.Context()); ok {
		if h.rateLimiter != nil {
			allowed, _ := h.rateLimiter.Allow(r.Context(), "resend-verification:"+user.ID, 5, time.Minute)
			if !allowed {
				httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many verification email requests. Please try again later.", nil, nil)
				return
			}
		}
		if err := h.identityService.ResendVerification(r.Context(), user.ID, meta); err != nil {
			if errors.Is(err, ErrUserNotFound) {
				httpserver.RespondError(w, r, http.StatusNotFound, "user_not_found", "User record not found", nil, nil)
				return
			}
			httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to resend verification email", nil, nil)
			return
		}
		httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "If your email is not yet verified, a verification link has been sent"})
		return
	}

	var req resendVerificationPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "A valid email address is required", nil, nil)
		return
	}
	normalized := strings.ToLower(strings.TrimSpace(req.Email))
	if parsed, err := mail.ParseAddress(normalized); err != nil || !strings.EqualFold(parsed.Address, normalized) {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "A valid email address is required", nil, nil)
		return
	}
	if h.rateLimiter != nil {
		sum := sha256.Sum256([]byte(normalized))
		allowed, _ := h.rateLimiter.Allow(r.Context(), "resend-verification:email:"+hex.EncodeToString(sum[:16]), 3, 5*time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many verification email requests. Please try again later.", nil, nil)
			return
		}
	}
	if err := h.identityService.ResendVerificationByEmail(r.Context(), normalized, meta); err != nil {
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to resend verification email", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "If your email is registered and not yet verified, a verification link has been sent"})
}

type forgotPasswordPayload struct {
	Email string `json:"email"`
}

func (h *Handler) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	if h.rateLimiter != nil {
		allowed, _ := h.rateLimiter.Allow(r.Context(), "forgot-password:"+clientIP(r), 10, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many password reset requests. Please try again later.", nil, nil)
			return
		}
	}

	var req forgotPasswordPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "Email is required", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	_, _ = h.identityService.ForgotPassword(r.Context(), req.Email, meta)
	// Always return success to prevent email enumeration
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{
		"message": "If the email is registered, a password reset link has been sent",
	})
}

type resetPasswordPayload struct {
	Token       string `json:"token"`
	NewPassword string `json:"newPassword"`
}

func (h *Handler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	if h.rateLimiter != nil {
		allowed, _ := h.rateLimiter.Allow(r.Context(), "reset-password:"+clientIP(r), 10, time.Minute)
		if !allowed {
			httpserver.RespondError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many password reset attempts. Please try again later.", nil, nil)
			return
		}
	}

	var req resetPasswordPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" || req.NewPassword == "" {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "Token and newPassword are required", nil, nil)
		return
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	if err := h.identityService.ResetPassword(r.Context(), req.Token, req.NewPassword, meta); err != nil {
		if errors.Is(err, ErrPasswordTooShort) {
			httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "password_too_short", "Password must be at least 8 characters", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_token", "Reset token is invalid or expired", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "Password has been reset successfully"})
}

func (h *Handler) GetMe(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}

	fullUser, err := h.identityService.GetCurrentUser(r.Context(), user.ID)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusNotFound, "user_not_found", "User record not found", nil, nil)
		return
	}

	businessesList, err := h.businessService.ListUserBusinesses(r.Context(), user.ID)
	if err != nil {
		businessesList = []businesses.UserBusinessSummary{}
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]any{
		"user":        fullUser,
		"memberships": businessesList,
	})
}

type updateProfilePayload struct {
	FullName string          `json:"fullName"`
	Mobile   json.RawMessage `json:"mobile"`
}

func (h *Handler) UpdateMe(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}

	var req updateProfilePayload
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_json", "Malformed request body", nil, nil)
		return
	}

	input := UpdateProfileInput{FullName: req.FullName}
	if len(req.Mobile) > 0 {
		input.MobileProvided = true
		if !bytes.Equal(bytes.TrimSpace(req.Mobile), []byte("null")) {
			var m string
			if err := json.Unmarshal(req.Mobile, &m); err != nil {
				httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", "mobile must be a string or null", nil, nil)
				return
			}
			input.Mobile = &m
		}
	}

	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}
	updated, err := h.identityService.UpdateProfile(r.Context(), user.ID, input, meta)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			httpserver.RespondError(w, r, http.StatusNotFound, "user_not_found", "User record not found", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error(), nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, updated)
}

func (h *Handler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	if h.businessService == nil {
		httpserver.RespondError(w, r, http.StatusServiceUnavailable, "dependency_unavailable", "Business service is unavailable", nil, nil)
		return
	}

	invitations, err := h.businessService.ListUserInvitations(r.Context(), user.ID)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to retrieve invitations", nil, nil)
		return
	}
	if invitations == nil {
		invitations = []businesses.PendingInvitation{}
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]any{
		"invitations": invitations,
	})
}

func (h *Handler) AcceptInvitation(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	if h.businessService == nil {
		httpserver.RespondError(w, r, http.StatusServiceUnavailable, "dependency_unavailable", "Business service is unavailable", nil, nil)
		return
	}

	invitationID := chi.URLParam(r, "invitationId")
	var idempotencyKey *string
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		idempotencyKey = &key
	}

	meta := businesses.RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	member, err := h.businessService.AcceptInvitation(r.Context(), user.ID, invitationID, idempotencyKey, meta)
	if err != nil {
		switch {
		case errors.Is(err, businesses.ErrInvalidIdempotencyKey):
			httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_request", err.Error(), nil, nil)
		case errors.Is(err, businesses.ErrInvitationNotFound):
			httpserver.RespondError(w, r, http.StatusNotFound, "invitation_not_found", "Invitation not found", nil, nil)
		case errors.Is(err, businesses.ErrEmailNotVerified):
			httpserver.RespondError(w, r, http.StatusForbidden, "email_not_verified", "Please verify your email address before accepting business invitations", nil, nil)
		case errors.Is(err, businesses.ErrBusinessSuspended):
			httpserver.RespondError(w, r, http.StatusForbidden, "business_suspended", "Business is suspended", nil, nil)
		case errors.Is(err, businesses.ErrInvitationNotPending):
			httpserver.RespondError(w, r, http.StatusConflict, "invitation_not_pending", "Invitation is no longer pending", nil, nil)
		case errors.Is(err, businesses.ErrIdempotencyConflict):
			httpserver.RespondError(w, r, http.StatusConflict, "idempotency_conflict", err.Error(), nil, nil)
		default:
			httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to accept invitation", nil, nil)
		}
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, member)
}

type changePasswordPayload struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

func (h *Handler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	var req changePasswordPayload
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || req.CurrentPassword == "" || req.NewPassword == "" {
		httpserver.RespondError(w, r, http.StatusBadRequest, "invalid_input", "currentPassword and newPassword are required", nil, nil)
		return
	}

	refreshToken := ""
	if cookie, err := r.Cookie("aibos_refresh_token"); err == nil {
		refreshToken = cookie.Value
	}
	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}

	err := h.identityService.ChangePassword(r.Context(), user.ID, req.CurrentPassword, req.NewPassword, refreshToken, meta)
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			httpserver.RespondError(w, r, http.StatusUnauthorized, "invalid_credentials", "Current password is incorrect", nil, map[string]string{"currentPassword": "incorrect password"})
			return
		}
		if errors.Is(err, ErrPasswordTooShort) {
			httpserver.RespondError(w, r, http.StatusUnprocessableEntity, "password_too_short", "Password must be at least 8 characters", nil, map[string]string{"newPassword": "minimum 8 characters"})
			return
		}
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to change password", nil, nil)
		return
	}

	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "Password updated successfully"})
}

func (h *Handler) ListSessions(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	refreshToken := ""
	if cookie, err := r.Cookie("aibos_refresh_token"); err == nil {
		refreshToken = cookie.Value
	}
	sessions, err := h.identityService.ListSessions(r.Context(), user.ID, refreshToken)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to list active sessions", nil, nil)
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]any{"sessions": sessions})
}

func (h *Handler) RevokeSession(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	sessionID := strings.TrimSpace(chi.URLParam(r, "sessionId"))
	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}
	if err := h.identityService.RevokeSession(r.Context(), user.ID, sessionID, meta); err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			httpserver.RespondError(w, r, http.StatusNotFound, "not_found", "Session not found", nil, nil)
			return
		}
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to revoke session", nil, nil)
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]string{"message": "Session revoked"})
}

func (h *Handler) RevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	user, ok := authctx.UserFromContext(r.Context())
	if !ok {
		httpserver.RespondError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil, nil)
		return
	}
	refreshToken := ""
	if cookie, err := r.Cookie("aibos_refresh_token"); err == nil {
		refreshToken = cookie.Value
	}
	meta := RequestMeta{
		IPAddress: r.RemoteAddr,
		UserAgent: r.UserAgent(),
		RequestID: httpserver.RequestIDFromContext(r.Context()),
	}
	count, err := h.identityService.RevokeOtherSessions(r.Context(), user.ID, refreshToken, meta)
	if err != nil {
		httpserver.RespondError(w, r, http.StatusInternalServerError, "database_error", "Failed to revoke other sessions", nil, nil)
		return
	}
	httpserver.RespondJSON(w, r, http.StatusOK, map[string]int64{"revokedCount": count})
}

func (h *Handler) setSessionCookies(w http.ResponseWriter, tokens *AuthTokens) {
	http.SetCookie(w, &http.Cookie{
		Name:     httpserver.AccessCookieName,
		Value:    tokens.AccessToken,
		Path:     "/",
		Expires:  time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
		HttpOnly: true,
		Secure:   h.isProduction,
		SameSite: http.SameSiteLaxMode,
	})

	if tokens.RefreshToken != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     httpserver.RefreshCookieName,
			Value:    tokens.RefreshToken,
			Path:     "/api/v1/auth",
			Expires:  time.Now().Add(7 * 24 * time.Hour),
			HttpOnly: true,
			Secure:   h.isProduction,
			SameSite: http.SameSiteStrictMode,
		})
	}

	if csrfToken, err := security.GenerateRandomToken(32); err == nil {
		h.setCSRFCookie(w, csrfToken)
	}
}

func (h *Handler) setCSRFCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     httpserver.CSRFCookieName,
		Value:    token,
		Path:     "/",
		Expires:  time.Now().Add(7 * 24 * time.Hour),
		HttpOnly: false,
		Secure:   h.isProduction,
		SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set(httpserver.CSRFHeaderName, token)
}

func (h *Handler) clearSessionCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     httpserver.AccessCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.isProduction,
		SameSite: http.SameSiteLaxMode,
	})

	http.SetCookie(w, &http.Cookie{
		Name:     httpserver.RefreshCookieName,
		Value:    "",
		Path:     "/api/v1/auth",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.isProduction,
		SameSite: http.SameSiteStrictMode,
	})

	http.SetCookie(w, &http.Cookie{
		Name:     httpserver.CSRFCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: false,
		Secure:   h.isProduction,
		SameSite: http.SameSiteLaxMode,
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
