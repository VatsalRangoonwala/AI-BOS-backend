package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/google/uuid"
)

// UserStore defines identity persistence operations required by Service.
type UserStore interface {
	CreateUser(ctx context.Context, user *User) error
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	GetUserByID(ctx context.Context, id string) (*User, error)
	UpdatePassword(ctx context.Context, userID string, passwordHash string) error
	UpdateUserProfile(ctx context.Context, userID, fullName string, mobile *string, mobileProvided bool) (*User, error)
	SetEmailVerified(ctx context.Context, userID string) error
	CreateRefreshSession(ctx context.Context, session *RefreshSession) error
	GetRefreshSession(ctx context.Context, tokenHash string) (*RefreshSession, error)
	RevokeRefreshSession(ctx context.Context, tokenHash string) error
	RevokeAllUserSessions(ctx context.Context, userID string) error
	ListActiveSessions(ctx context.Context, userID, currentTokenHash string) ([]SessionSummary, error)
	RevokeSessionByID(ctx context.Context, userID, sessionID string) error
	RevokeOtherUserSessions(ctx context.Context, userID, keepTokenHash string) (int64, error)
	CreateAuthToken(ctx context.Context, token *AuthToken) error
	ConsumeAuthToken(ctx context.Context, tokenHash, tokenType string) (*AuthToken, error)
}

// BusinessProvisioner creates an initial business tenant during registration.
type BusinessProvisioner interface {
	CreateBusinessWithMember(ctx context.Context, biz *businesses.Business, userID string) error
}

// AuthEmailSender delivers verification and password reset emails asynchronously.
type AuthEmailSender interface {
	SendVerificationEmail(ctx context.Context, toEmail, fullName, verifyURL string) error
	SendPasswordResetEmail(ctx context.Context, toEmail, fullName, resetURL string) error
}

// ServiceOptions configures optional identity service dependencies.
type ServiceOptions struct {
	EmailSender AuthEmailSender
	FrontendURL string
	Logger      *slog.Logger
}

type RegisterInput struct {
	Email        string
	Password     string
	FullName     string
	Mobile       string
	BusinessName string
}

type LoginInput struct {
	Email    string
	Password string
}

type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

type Service struct {
	userRepo     UserStore
	businessRepo BusinessProvisioner
	auditLogger  audit.Logger
	emailSender  AuthEmailSender
	frontendURL  string
	logger       *slog.Logger
	jwtSecret    []byte
	tokenTTL     time.Duration
	sessionTTL   time.Duration
}

func NewService(
	userRepo UserStore,
	businessRepo BusinessProvisioner,
	auditLogger audit.Logger,
	jwtSecret []byte,
	tokenTTL time.Duration,
	sessionTTL time.Duration,
	opts ...ServiceOptions,
) *Service {
	if tokenTTL <= 0 {
		tokenTTL = 15 * time.Minute
	}
	if sessionTTL <= 0 {
		sessionTTL = 7 * 24 * time.Hour
	}
	var cfg ServiceOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	frontendURL := strings.TrimRight(strings.TrimSpace(cfg.FrontendURL), "/")
	if frontendURL == "" {
		frontendURL = "http://localhost:3000"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		userRepo:     userRepo,
		businessRepo: businessRepo,
		auditLogger:  auditLogger,
		emailSender:  cfg.EmailSender,
		frontendURL:  frontendURL,
		logger:       logger,
		jwtSecret:    jwtSecret,
		tokenTTL:     tokenTTL,
		sessionTTL:   sessionTTL,
	}
}

func (s *Service) Register(ctx context.Context, input RegisterInput, meta RequestMeta) (*RegisterResult, error) {
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	fullName := strings.TrimSpace(input.FullName)
	if len(input.Password) < 8 {
		return nil, ErrPasswordTooShort
	}
	if input.Email == "" || fullName == "" {
		return nil, errors.New("email and fullName are required")
	}
	if parsedEmail, mailErr := mail.ParseAddress(input.Email); mailErr != nil || !strings.EqualFold(parsedEmail.Address, input.Email) {
		return nil, errors.New("a valid email address is required")
	}

	passwordHash, err := security.HashPassword(input.Password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	userID := uuid.NewString()
	user := &User{
		ID:           userID,
		Email:        input.Email,
		PasswordHash: passwordHash,
		FullName:     fullName,
		Status:       "unverified",
	}
	if trimmedMobile := strings.TrimSpace(input.Mobile); trimmedMobile != "" {
		user.Mobile = &trimmedMobile
	}

	if err := s.userRepo.CreateUser(ctx, user); err != nil {
		return nil, err
	}

	// Create initial business tenant if specified, or default to a business with user's name
	bizName := strings.TrimSpace(input.BusinessName)
	if bizName == "" {
		bizName = fmt.Sprintf("%s's Store", user.FullName)
	}
	if s.businessRepo != nil {
		biz := &businesses.Business{
			ID:              uuid.NewString(),
			Name:            bizName,
			Timezone:        "Asia/Kolkata",
			Currency:        "INR",
			InvoicePrefix:   "INV-",
			InvoiceSequence: 1001,
			Status:          "active",
		}
		if err := s.businessRepo.CreateBusinessWithMember(ctx, biz, user.ID); err != nil {
			return nil, fmt.Errorf("create initial business: %w", err)
		}
	}

	if verifyToken, tokenErr := s.issueVerificationToken(ctx, user.ID); tokenErr != nil {
		s.logger.Warn("issue verification token on register failed", "userId", user.ID)
	} else {
		s.sendVerificationEmail(ctx, user, verifyToken)
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &user.ID,
			Action:        "user.registered",
			AggregateType: "user",
			AggregateID:   &user.ID,
			Metadata:      map[string]any{"email": user.Email, "status": user.Status},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}

	return &RegisterResult{
		VerificationRequired: true,
		Message:              "Account created. Please verify your email address before signing in.",
		User:                 user,
	}, nil
}

func (s *Service) Login(ctx context.Context, input LoginInput, meta RequestMeta) (*AuthTokens, error) {
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	user, err := s.userRepo.GetUserByEmail(ctx, input.Email)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, ErrInvalidCredentials
		}
		return nil, err
	}

	valid, err := security.VerifyPassword(input.Password, user.PasswordHash)
	if err != nil || !valid {
		return nil, ErrInvalidCredentials
	}

	if user.Status == "suspended" {
		return nil, ErrAccountSuspended
	}
	if user.Status != "active" || user.VerifiedAt == nil {
		if s.auditLogger != nil {
			_ = s.auditLogger.Log(ctx, audit.Entry{
				UserID:        &user.ID,
				Action:        "user.login_blocked_unverified",
				AggregateType: "user",
				AggregateID:   &user.ID,
				Metadata:      map[string]any{"email": user.Email},
				RequestID:     meta.RequestID,
				IPAddress:     meta.IPAddress,
				UserAgent:     meta.UserAgent,
			})
		}
		return nil, ErrEmailNotVerified
	}

	rawRefreshToken, err := security.GenerateRandomToken(32)
	if err != nil {
		return nil, fmt.Errorf("generate refresh token: %w", err)
	}

	now := time.Now().UTC()
	session := &RefreshSession{
		ID:         uuid.NewString(),
		UserID:     user.ID,
		TokenHash:  security.HashToken(rawRefreshToken),
		DeviceInfo: meta.UserAgent,
		IPAddress:  meta.IPAddress,
		ExpiresAt:  now.Add(s.sessionTTL),
		LastSeenAt: now,
		CreatedAt:  now,
	}
	if err := s.userRepo.CreateRefreshSession(ctx, session); err != nil {
		return nil, fmt.Errorf("create refresh session: %w", err)
	}

	accessToken, err := security.GenerateAccessToken(user.ID, user.Email, s.jwtSecret, s.tokenTTL)
	if err != nil {
		return nil, fmt.Errorf("generate access token: %w", err)
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &user.ID,
			Action:        "user.logged_in",
			AggregateType: "user",
			AggregateID:   &user.ID,
			Metadata:      map[string]any{"email": user.Email},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}

	return &AuthTokens{
		AccessToken:  accessToken,
		RefreshToken: rawRefreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.tokenTTL.Seconds()),
		User:         user,
	}, nil
}

func (s *Service) Refresh(ctx context.Context, refreshToken string, meta RequestMeta) (*AuthTokens, error) {
	tokenHash := security.HashToken(refreshToken)
	session, err := s.userRepo.GetRefreshSession(ctx, tokenHash)
	if err != nil {
		return nil, ErrSessionNotFound
	}

	// Revoke old session (Rotation)
	if err := s.userRepo.RevokeRefreshSession(ctx, tokenHash); err != nil {
		return nil, fmt.Errorf("revoke old refresh session: %w", err)
	}

	user, err := s.userRepo.GetUserByID(ctx, session.UserID)
	if err != nil {
		return nil, fmt.Errorf("fetch user for session: %w", err)
	}

	if user.Status == "suspended" {
		return nil, ErrAccountSuspended
	}
	if user.Status != "active" || user.VerifiedAt == nil {
		_ = s.userRepo.RevokeAllUserSessions(ctx, user.ID)
		return nil, ErrEmailNotVerified
	}

	newRefreshToken, err := security.GenerateRandomToken(32)
	if err != nil {
		return nil, fmt.Errorf("generate new refresh token: %w", err)
	}

	now := time.Now().UTC()
	newSession := &RefreshSession{
		ID:         uuid.NewString(),
		UserID:     user.ID,
		TokenHash:  security.HashToken(newRefreshToken),
		DeviceInfo: meta.UserAgent,
		IPAddress:  meta.IPAddress,
		ExpiresAt:  now.Add(s.sessionTTL),
		LastSeenAt: now,
		CreatedAt:  now,
	}
	if err := s.userRepo.CreateRefreshSession(ctx, newSession); err != nil {
		return nil, fmt.Errorf("create rotated refresh session: %w", err)
	}

	accessToken, err := security.GenerateAccessToken(user.ID, user.Email, s.jwtSecret, s.tokenTTL)
	if err != nil {
		return nil, fmt.Errorf("generate access token: %w", err)
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &user.ID,
			Action:        "session.refreshed",
			AggregateType: "session",
			AggregateID:   &newSession.ID,
			Metadata:      map[string]any{"userId": user.ID},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}

	return &AuthTokens{
		AccessToken:  accessToken,
		RefreshToken: newRefreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.tokenTTL.Seconds()),
		User:         user,
	}, nil
}

func (s *Service) Logout(ctx context.Context, refreshToken string, userID string, meta RequestMeta) error {
	tokenHash := security.HashToken(refreshToken)
	_ = s.userRepo.RevokeRefreshSession(ctx, tokenHash)

	if s.auditLogger != nil && userID != "" {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &userID,
			Action:        "user.logged_out",
			AggregateType: "user",
			AggregateID:   &userID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

func (s *Service) VerifyEmail(ctx context.Context, token string, meta RequestMeta) error {
	tokenHash := security.HashToken(token)
	consumed, err := s.userRepo.ConsumeAuthToken(ctx, tokenHash, "email_verification")
	if err != nil {
		return ErrTokenInvalid
	}

	user, err := s.userRepo.GetUserByID(ctx, consumed.UserID)
	if err != nil {
		return err
	}
	if user.Status == "suspended" {
		return ErrAccountSuspended
	}

	if err := s.userRepo.SetEmailVerified(ctx, consumed.UserID); err != nil {
		return fmt.Errorf("verify user email: %w", err)
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &consumed.UserID,
			Action:        "email.verified",
			AggregateType: "user",
			AggregateID:   &consumed.UserID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

// ResendVerification generates a fresh email verification token and enqueues delivery if unverified.
func (s *Service) ResendVerification(ctx context.Context, userID string, meta RequestMeta) error {
	user, err := s.userRepo.GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	return s.resendVerificationForUser(ctx, user, meta)
}

// ResendVerificationByEmail dispatches a verification email for an unverified account without exposing account existence.
func (s *Service) ResendVerificationByEmail(ctx context.Context, email string, meta RequestMeta) error {
	normalized := strings.ToLower(strings.TrimSpace(email))
	if normalized == "" {
		return nil
	}
	user, err := s.userRepo.GetUserByEmail(ctx, normalized)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil
		}
		return err
	}
	return s.resendVerificationForUser(ctx, user, meta)
}

func (s *Service) resendVerificationForUser(ctx context.Context, user *User, meta RequestMeta) error {
	if user == nil || user.Status == "suspended" || (user.Status == "active" && user.VerifiedAt != nil) {
		return nil
	}
	rawToken, err := s.issueVerificationToken(ctx, user.ID)
	if err != nil {
		return err
	}
	s.sendVerificationEmail(ctx, user, rawToken)

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &user.ID,
			Action:        "email.verification_resent",
			AggregateType: "user",
			AggregateID:   &user.ID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

func (s *Service) ForgotPassword(ctx context.Context, email string, meta RequestMeta) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	user, err := s.userRepo.GetUserByEmail(ctx, email)
	if err != nil {
		// Return empty token without error to prevent account enumeration
		return "", nil
	}

	rawToken, err := security.GenerateRandomToken(32)
	if err != nil {
		return "", fmt.Errorf("generate reset token: %w", err)
	}

	authToken := &AuthToken{
		ID:        uuid.NewString(),
		UserID:    user.ID,
		TokenHash: security.HashToken(rawToken),
		TokenType: "password_reset",
		ExpiresAt: time.Now().UTC().Add(1 * time.Hour),
	}
	if err := s.userRepo.CreateAuthToken(ctx, authToken); err != nil {
		return "", fmt.Errorf("store reset token: %w", err)
	}

	if s.emailSender != nil {
		resetURL := fmt.Sprintf("%s/reset-password?token=%s", s.frontendURL, url.QueryEscape(rawToken))
		if sendErr := s.emailSender.SendPasswordResetEmail(ctx, user.Email, user.FullName, resetURL); sendErr != nil {
			s.logger.Warn("enqueue password reset email failed", "userId", user.ID)
		}
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &user.ID,
			Action:        "password.reset_requested",
			AggregateType: "user",
			AggregateID:   &user.ID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}

	return rawToken, nil
}

func (s *Service) issueVerificationToken(ctx context.Context, userID string) (string, error) {
	rawToken, err := security.GenerateRandomToken(32)
	if err != nil {
		return "", fmt.Errorf("generate verification token: %w", err)
	}
	authToken := &AuthToken{
		ID:        uuid.NewString(),
		UserID:    userID,
		TokenHash: security.HashToken(rawToken),
		TokenType: "email_verification",
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	if err := s.userRepo.CreateAuthToken(ctx, authToken); err != nil {
		return "", fmt.Errorf("store verification token: %w", err)
	}
	return rawToken, nil
}

func (s *Service) sendVerificationEmail(ctx context.Context, user *User, rawToken string) {
	if s.emailSender == nil || user == nil || rawToken == "" {
		return
	}
	verifyURL := fmt.Sprintf("%s/verify-email?token=%s", s.frontendURL, url.QueryEscape(rawToken))
	if err := s.emailSender.SendVerificationEmail(ctx, user.Email, user.FullName, verifyURL); err != nil {
		s.logger.Warn("enqueue verification email failed", "userId", user.ID)
	}
}

func (s *Service) ResetPassword(ctx context.Context, token, newPassword string, meta RequestMeta) error {
	if len(newPassword) < 8 {
		return ErrPasswordTooShort
	}

	tokenHash := security.HashToken(token)
	consumed, err := s.userRepo.ConsumeAuthToken(ctx, tokenHash, "password_reset")
	if err != nil {
		return ErrTokenInvalid
	}

	passwordHash, err := security.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}

	if err := s.userRepo.UpdatePassword(ctx, consumed.UserID, passwordHash); err != nil {
		return fmt.Errorf("update user password: %w", err)
	}

	// Invalidate all active sessions for this user for security
	_ = s.userRepo.RevokeAllUserSessions(ctx, consumed.UserID)

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &consumed.UserID,
			Action:        "password.reset",
			AggregateType: "user",
			AggregateID:   &consumed.UserID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

func (s *Service) GetCurrentUser(ctx context.Context, userID string) (*User, error) {
	return s.userRepo.GetUserByID(ctx, userID)
}

func (s *Service) UpdateProfile(ctx context.Context, userID string, input UpdateProfileInput, meta RequestMeta) (*User, error) {
	fullName := strings.TrimSpace(input.FullName)
	if fullName == "" || len([]rune(fullName)) > 120 {
		return nil, errors.New("fullName must be between 1 and 120 characters")
	}

	var normalizedMobile *string
	if input.MobileProvided && input.Mobile != nil {
		trimmed := strings.TrimSpace(*input.Mobile)
		if trimmed != "" {
			if len([]rune(trimmed)) > 30 {
				return nil, errors.New("mobile cannot exceed 30 characters")
			}
			normalizedMobile = &trimmed
		}
	}

	user, err := s.userRepo.UpdateUserProfile(ctx, userID, fullName, normalizedMobile, input.MobileProvided)
	if err != nil {
		return nil, err
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &userID,
			Action:        "user.profile_updated",
			AggregateType: "user",
			AggregateID:   &userID,
			Metadata:      map[string]any{"fullName": user.FullName},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return user, nil
}

func (s *Service) ChangePassword(ctx context.Context, userID, currentPassword, newPassword, currentRefreshToken string, meta RequestMeta) error {
	if len(newPassword) < 8 {
		return ErrPasswordTooShort
	}
	user, err := s.userRepo.GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	valid, err := security.VerifyPassword(currentPassword, user.PasswordHash)
	if err != nil || !valid {
		return ErrInvalidCredentials
	}
	newHash, err := security.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}
	if err := s.userRepo.UpdatePassword(ctx, userID, newHash); err != nil {
		return fmt.Errorf("update password: %w", err)
	}

	keepHash := ""
	if strings.TrimSpace(currentRefreshToken) != "" {
		keepHash = security.HashToken(strings.TrimSpace(currentRefreshToken))
	}
	if _, err := s.userRepo.RevokeOtherUserSessions(ctx, userID, keepHash); err != nil {
		return err
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &userID,
			Action:        "password.changed",
			AggregateType: "user",
			AggregateID:   &userID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

func (s *Service) ListSessions(ctx context.Context, userID, currentRefreshToken string) ([]SessionSummary, error) {
	currentHash := ""
	if strings.TrimSpace(currentRefreshToken) != "" {
		currentHash = security.HashToken(strings.TrimSpace(currentRefreshToken))
	}
	return s.userRepo.ListActiveSessions(ctx, userID, currentHash)
}

func (s *Service) RevokeSession(ctx context.Context, userID, sessionID string, meta RequestMeta) error {
	if uuid.Validate(strings.TrimSpace(sessionID)) != nil {
		return ErrSessionNotFound
	}
	if err := s.userRepo.RevokeSessionByID(ctx, userID, strings.TrimSpace(sessionID)); err != nil {
		return err
	}
	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &userID,
			Action:        "session.revoked",
			AggregateType: "session",
			AggregateID:   &sessionID,
			Metadata:      map[string]any{},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return nil
}

func (s *Service) RevokeOtherSessions(ctx context.Context, userID, currentRefreshToken string, meta RequestMeta) (int64, error) {
	keepHash := ""
	if strings.TrimSpace(currentRefreshToken) != "" {
		keepHash = security.HashToken(strings.TrimSpace(currentRefreshToken))
	}
	count, err := s.userRepo.RevokeOtherUserSessions(ctx, userID, keepHash)
	if err != nil {
		return 0, err
	}
	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, audit.Entry{
			UserID:        &userID,
			Action:        "sessions.revoked_others",
			AggregateType: "user",
			AggregateID:   &userID,
			Metadata:      map[string]any{"revokedCount": count},
			RequestID:     meta.RequestID,
			IPAddress:     meta.IPAddress,
			UserAgent:     meta.UserAgent,
		})
	}
	return count, nil
}
