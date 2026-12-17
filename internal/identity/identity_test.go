package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/identity"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type fakeUserStore struct {
	mu       sync.Mutex
	users    map[string]*identity.User
	byEmail  map[string]string
	sessions map[string]*identity.RefreshSession
	tokens   map[string]*identity.AuthToken
}

func newFakeUserStore() *fakeUserStore {
	return &fakeUserStore{
		users:    make(map[string]*identity.User),
		byEmail:  make(map[string]string),
		sessions: make(map[string]*identity.RefreshSession),
		tokens:   make(map[string]*identity.AuthToken),
	}
}

func cloneUser(u *identity.User) *identity.User {
	cp := *u
	if u.Mobile != nil {
		m := *u.Mobile
		cp.Mobile = &m
	}
	if u.VerifiedAt != nil {
		vt := *u.VerifiedAt
		cp.VerifiedAt = &vt
		cp.EmailVerifiedAt = &vt
	}
	return &cp
}

func (s *fakeUserStore) CreateUser(_ context.Context, user *identity.User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	email := strings.ToLower(strings.TrimSpace(user.Email))
	if _, exists := s.byEmail[email]; exists {
		return identity.ErrUserAlreadyExists
	}
	now := time.Now().UTC()
	user.Email = email
	user.CreatedAt = now
	user.UpdatedAt = now
	s.byEmail[email] = user.ID
	s.users[user.ID] = cloneUser(user)
	return nil
}

func (s *fakeUserStore) GetUserByEmail(_ context.Context, email string) (*identity.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byEmail[strings.ToLower(strings.TrimSpace(email))]
	if !ok {
		return nil, identity.ErrUserNotFound
	}
	return cloneUser(s.users[id]), nil
}

func (s *fakeUserStore) GetUserByID(_ context.Context, id string) (*identity.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return nil, identity.ErrUserNotFound
	}
	return cloneUser(u), nil
}

func (s *fakeUserStore) UpdatePassword(_ context.Context, userID string, passwordHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userID]
	if !ok {
		return identity.ErrUserNotFound
	}
	u.PasswordHash = passwordHash
	u.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *fakeUserStore) UpdateUserProfile(_ context.Context, userID, fullName string, mobile *string, mobileProvided bool) (*identity.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userID]
	if !ok {
		return nil, identity.ErrUserNotFound
	}
	u.FullName = fullName
	if mobileProvided {
		u.Mobile = mobile
	}
	u.UpdatedAt = time.Now().UTC()
	return cloneUser(u), nil
}

func (s *fakeUserStore) SetEmailVerified(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userID]
	if !ok {
		return identity.ErrUserNotFound
	}
	now := time.Now().UTC()
	u.Status = "active"
	u.VerifiedAt = &now
	u.EmailVerifiedAt = &now
	u.UpdatedAt = now
	return nil
}

func (s *fakeUserStore) CreateRefreshSession(_ context.Context, session *identity.RefreshSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *session
	s.sessions[session.TokenHash] = &cp
	return nil
}

func (s *fakeUserStore) GetRefreshSession(_ context.Context, tokenHash string) (*identity.RefreshSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[tokenHash]
	if !ok || sess.RevokedAt != nil || !sess.ExpiresAt.After(time.Now().UTC()) {
		return nil, identity.ErrSessionNotFound
	}
	cp := *sess
	return &cp, nil
}

func (s *fakeUserStore) RevokeRefreshSession(_ context.Context, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[tokenHash]; ok && sess.RevokedAt == nil {
		now := time.Now().UTC()
		sess.RevokedAt = &now
	}
	return nil
}

func (s *fakeUserStore) RevokeAllUserSessions(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for _, sess := range s.sessions {
		if sess.UserID == userID && sess.RevokedAt == nil {
			sess.RevokedAt = &now
		}
	}
	return nil
}

func (s *fakeUserStore) ListActiveSessions(_ context.Context, userID, currentTokenHash string) ([]identity.SessionSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	out := make([]identity.SessionSummary, 0)
	for _, sess := range s.sessions {
		if sess.UserID == userID && sess.RevokedAt == nil && sess.ExpiresAt.After(now) {
			out = append(out, identity.SessionSummary{
				ID:         sess.ID,
				DeviceInfo: sess.DeviceInfo,
				IPAddress:  sess.IPAddress,
				IsCurrent:  currentTokenHash != "" && sess.TokenHash == currentTokenHash,
				LastSeenAt: sess.LastSeenAt,
				ExpiresAt:  sess.ExpiresAt,
				CreatedAt:  sess.CreatedAt,
			})
		}
	}
	return out, nil
}

func (s *fakeUserStore) RevokeSessionByID(_ context.Context, userID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.ID == sessionID && sess.UserID == userID && sess.RevokedAt == nil {
			now := time.Now().UTC()
			sess.RevokedAt = &now
			return nil
		}
	}
	return identity.ErrSessionNotFound
}

func (s *fakeUserStore) RevokeOtherUserSessions(_ context.Context, userID, keepTokenHash string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	now := time.Now().UTC()
	for _, sess := range s.sessions {
		if sess.UserID == userID && sess.RevokedAt == nil && (keepTokenHash == "" || sess.TokenHash != keepTokenHash) {
			sess.RevokedAt = &now
			count++
		}
	}
	return count, nil
}

func (s *fakeUserStore) CreateAuthToken(_ context.Context, token *identity.AuthToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *token
	cp.CreatedAt = time.Now().UTC()
	s.tokens[token.TokenHash] = &cp
	return nil
}

func (s *fakeUserStore) ConsumeAuthToken(_ context.Context, tokenHash, tokenType string) (*identity.AuthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.tokens[tokenHash]
	if !ok || tok.TokenType != tokenType || tok.ConsumedAt != nil || !tok.ExpiresAt.After(time.Now().UTC()) {
		return nil, identity.ErrTokenInvalid
	}
	now := time.Now().UTC()
	tok.ConsumedAt = &now
	cp := *tok
	return &cp, nil
}

type fakeBizProvisioner struct {
	mu         sync.Mutex
	businesses []*businesses.Business
}

func (p *fakeBizProvisioner) CreateBusinessWithMember(_ context.Context, biz *businesses.Business, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := *biz
	p.businesses = append(p.businesses, &cp)
	return nil
}

type sentAuthEmail struct {
	kind  string
	to    string
	name  string
	url   string
	token string
}

type recordingAuthEmailSender struct {
	mu     sync.Mutex
	emails []sentAuthEmail
	err    error
}

func (r *recordingAuthEmailSender) SendVerificationEmail(_ context.Context, toEmail, fullName, verifyURL string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	parsed, _ := url.Parse(verifyURL)
	r.emails = append(r.emails, sentAuthEmail{
		kind:  "verification",
		to:    toEmail,
		name:  fullName,
		url:   verifyURL,
		token: parsed.Query().Get("token"),
	})
	return nil
}

func (r *recordingAuthEmailSender) SendPasswordResetEmail(_ context.Context, toEmail, fullName, resetURL string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	parsed, _ := url.Parse(resetURL)
	r.emails = append(r.emails, sentAuthEmail{
		kind:  "password_reset",
		to:    toEmail,
		name:  fullName,
		url:   resetURL,
		token: parsed.Query().Get("token"),
	})
	return nil
}

type recordingAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *recordingAudit) Log(_ context.Context, entry audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, entry)
	return nil
}

type stubNotificationEmailSender struct {
	mu       sync.Mutex
	calls    int
	messages []notifications.EmailMessage
	failFunc func(call int) error
}

func (s *stubNotificationEmailSender) SendEmail(_ context.Context, msg notifications.EmailMessage) (notifications.SendResult, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.messages = append(s.messages, msg)
	fn := s.failFunc
	s.mu.Unlock()

	if fn != nil {
		if err := fn(call); err != nil {
			return notifications.SendResult{}, err
		}
	}
	return notifications.SendResult{Provider: "resend", ProviderMessageID: "msg-" + uuid.NewString()}, nil
}

func TestIdentityServiceLifecycleAndEmails(t *testing.T) {
	t.Parallel()

	jwtSecret := []byte("identity-service-test-secret-32-bytes!!")

	t.Run("Register provisions business as unverified, blocks Login until VerifyEmail, and supports ResendVerificationByEmail", func(t *testing.T) {
		t.Parallel()
		store := newFakeUserStore()
		bizProv := &fakeBizProvisioner{}
		mailer := &recordingAuthEmailSender{}
		aud := &recordingAudit{}

		svc := identity.NewService(store, bizProv, aud, jwtSecret, 15*time.Minute, 24*time.Hour, identity.ServiceOptions{
			EmailSender: mailer,
			FrontendURL: "https://app.aibos.test/",
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})

		if _, err := svc.Register(context.Background(), identity.RegisterInput{
			Email:    "short@example.com",
			Password: "123",
			FullName: "Short",
		}, identity.RequestMeta{}); !errors.Is(err, identity.ErrPasswordTooShort) {
			t.Fatalf("expected ErrPasswordTooShort, got %v", err)
		}

		reg, err := svc.Register(context.Background(), identity.RegisterInput{
			Email:        "  Alice@Example.com ",
			Password:     "StrongPass!123",
			FullName:     "Alice Baker",
			BusinessName: "Alice Bakery",
		}, identity.RequestMeta{RequestID: "req-reg"})
		if err != nil {
			t.Fatalf("Register error: %v", err)
		}
		if !reg.VerificationRequired || reg.User == nil || reg.User.Email != "alice@example.com" || reg.User.Status != "unverified" || reg.User.VerifiedAt != nil {
			t.Fatalf("unexpected register result: %+v", reg)
		}
		if len(bizProv.businesses) != 1 || bizProv.businesses[0].Name != "Alice Bakery" {
			t.Fatalf("unexpected provisioned businesses: %+v", bizProv.businesses)
		}
		if len(mailer.emails) != 1 || mailer.emails[0].kind != "verification" || !strings.HasPrefix(mailer.emails[0].url, "https://app.aibos.test/verify-email?token=") {
			t.Fatalf("expected verification email, got %+v", mailer.emails)
		}

		// Login must be blocked while unverified (correct password) and return ErrInvalidCredentials on wrong password
		if _, err := svc.Login(context.Background(), identity.LoginInput{Email: "alice@example.com", Password: "WrongPassword!"}, identity.RequestMeta{}); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("expected ErrInvalidCredentials before verification check, got %v", err)
		}
		if _, err := svc.Login(context.Background(), identity.LoginInput{Email: "alice@example.com", Password: "StrongPass!123"}, identity.RequestMeta{}); !errors.Is(err, identity.ErrEmailNotVerified) {
			t.Fatalf("expected ErrEmailNotVerified before VerifyEmail, got %v", err)
		}

		// Unauthenticated resend by email issues fresh token and ignores unknown emails
		if err := svc.ResendVerificationByEmail(context.Background(), "nobody@example.com", identity.RequestMeta{}); err != nil {
			t.Fatalf("ResendVerificationByEmail unknown email error: %v", err)
		}
		if err := svc.ResendVerificationByEmail(context.Background(), "ALICE@example.com", identity.RequestMeta{}); err != nil {
			t.Fatalf("ResendVerificationByEmail error: %v", err)
		}
		if len(mailer.emails) != 2 {
			t.Fatalf("expected 2 verification emails after resend, got %d", len(mailer.emails))
		}

		verifyToken := mailer.emails[1].token
		if err := svc.VerifyEmail(context.Background(), verifyToken, identity.RequestMeta{}); err != nil {
			t.Fatalf("VerifyEmail error: %v", err)
		}
		// Reusing consumed token must fail
		if err := svc.VerifyEmail(context.Background(), verifyToken, identity.RequestMeta{}); !errors.Is(err, identity.ErrTokenInvalid) {
			t.Fatalf("expected ErrTokenInvalid on token reuse, got %v", err)
		}

		updatedUser, _ := svc.GetCurrentUser(context.Background(), reg.User.ID)
		if updatedUser.VerifiedAt == nil || updatedUser.Status != "active" {
			t.Fatalf("expected VerifiedAt populated and active status after VerifyEmail, got status=%q verifiedAt=%v", updatedUser.Status, updatedUser.VerifiedAt)
		}
		if ok, verifyErr := security.VerifyPassword("StrongPass!123", updatedUser.PasswordHash); verifyErr != nil || !ok {
			t.Fatalf("stored PasswordHash failed Argon2id verification: ok=%v err=%v", ok, verifyErr)
		}

		// Login succeeds after verification
		tokens, err := svc.Login(context.Background(), identity.LoginInput{Email: "alice@example.com", Password: "StrongPass!123"}, identity.RequestMeta{})
		if err != nil || tokens.AccessToken == "" || tokens.RefreshToken == "" {
			t.Fatalf("Login after verification failed: tokens=%+v err=%v", tokens, err)
		}

		// ResendVerification is a no-op once verified
		if err := svc.ResendVerification(context.Background(), reg.User.ID, identity.RequestMeta{}); err != nil {
			t.Fatalf("ResendVerification error: %v", err)
		}
		if len(mailer.emails) != 2 {
			t.Fatalf("expected no extra verification email when already verified, got %d", len(mailer.emails))
		}
	})

	t.Run("ResendVerification sends fresh token for unverified user even if registration queue failed", func(t *testing.T) {
		t.Parallel()
		store := newFakeUserStore()
		mailer := &recordingAuthEmailSender{err: identity.ErrEmailQueueFull}
		svc := identity.NewService(store, nil, nil, jwtSecret, 15*time.Minute, 24*time.Hour, identity.ServiceOptions{
			EmailSender: mailer,
			FrontendURL: "https://app.aibos.test",
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})

		reg, err := svc.Register(context.Background(), identity.RegisterInput{
			Email:    "bob@example.com",
			Password: "StrongPass!123",
			FullName: "Bob",
		}, identity.RequestMeta{})
		if err != nil {
			t.Fatalf("Register should not fail when mailer queue fails: %v", err)
		}

		mailer.mu.Lock()
		mailer.err = nil
		mailer.mu.Unlock()

		if err := svc.ResendVerification(context.Background(), reg.User.ID, identity.RequestMeta{}); err != nil {
			t.Fatalf("ResendVerification error: %v", err)
		}
		if len(mailer.emails) != 1 || mailer.emails[0].kind != "verification" {
			t.Fatalf("expected resent verification email, got %+v", mailer.emails)
		}
		if err := svc.VerifyEmail(context.Background(), mailer.emails[0].token, identity.RequestMeta{}); err != nil {
			t.Fatalf("VerifyEmail with resent token failed: %v", err)
		}
	})

	t.Run("ForgotPassword prevents enumeration and dispatches reset email; ResetPassword revokes sessions", func(t *testing.T) {
		t.Parallel()
		store := newFakeUserStore()
		mailer := &recordingAuthEmailSender{}
		svc := identity.NewService(store, nil, &recordingAudit{}, jwtSecret, 15*time.Minute, 24*time.Hour, identity.ServiceOptions{
			EmailSender: mailer,
			FrontendURL: "https://app.aibos.test",
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})

		if _, err := svc.Register(context.Background(), identity.RegisterInput{
			Email:    "carol@example.com",
			Password: "InitialPassword!1",
			FullName: "Carol",
		}, identity.RequestMeta{}); err != nil {
			t.Fatalf("Register error: %v", err)
		}
		if err := svc.VerifyEmail(context.Background(), mailer.emails[0].token, identity.RequestMeta{}); err != nil {
			t.Fatalf("VerifyEmail error: %v", err)
		}
		loginTokens, err := svc.Login(context.Background(), identity.LoginInput{
			Email:    "carol@example.com",
			Password: "InitialPassword!1",
		}, identity.RequestMeta{})
		if err != nil {
			t.Fatalf("Login error: %v", err)
		}

		// Unknown email returns empty token without error and sends no email
		unknownTok, err := svc.ForgotPassword(context.Background(), "nobody@example.com", identity.RequestMeta{})
		if err != nil || unknownTok != "" {
			t.Fatalf("unexpected unknown forgot-password result: tok=%q err=%v", unknownTok, err)
		}
		if len(mailer.emails) != 1 {
			t.Fatalf("expected only registration email so far, got %d", len(mailer.emails))
		}

		resetTok, err := svc.ForgotPassword(context.Background(), "carol@example.com", identity.RequestMeta{})
		if err != nil || resetTok == "" {
			t.Fatalf("ForgotPassword error=%v tok=%q", err, resetTok)
		}
		if len(mailer.emails) != 2 || mailer.emails[1].kind != "password_reset" || mailer.emails[1].token != resetTok {
			t.Fatalf("unexpected reset email: %+v", mailer.emails)
		}

		if err := svc.ResetPassword(context.Background(), resetTok, "NewPassword!2", identity.RequestMeta{}); err != nil {
			t.Fatalf("ResetPassword error: %v", err)
		}
		// Existing refresh session must be revoked
		if _, err := svc.Refresh(context.Background(), loginTokens.RefreshToken, identity.RequestMeta{}); !errors.Is(err, identity.ErrSessionNotFound) {
			t.Fatalf("expected ErrSessionNotFound after password reset, got %v", err)
		}
		// New password works for login
		if _, err := svc.Login(context.Background(), identity.LoginInput{Email: "carol@example.com", Password: "NewPassword!2"}, identity.RequestMeta{}); err != nil {
			t.Fatalf("Login with reset password failed: %v", err)
		}
	})

	t.Run("ChangePassword preserves current session and revokes others", func(t *testing.T) {
		t.Parallel()
		store := newFakeUserStore()
		mailer := &recordingAuthEmailSender{}
		svc := identity.NewService(store, nil, nil, jwtSecret, 15*time.Minute, 24*time.Hour, identity.ServiceOptions{
			EmailSender: mailer,
			FrontendURL: "https://app.aibos.test",
		})
		reg, err := svc.Register(context.Background(), identity.RegisterInput{
			Email:    "dave@example.com",
			Password: "InitialPassword!1",
			FullName: "Dave",
		}, identity.RequestMeta{})
		if err != nil {
			t.Fatalf("Register error: %v", err)
		}
		if err := svc.VerifyEmail(context.Background(), mailer.emails[0].token, identity.RequestMeta{}); err != nil {
			t.Fatalf("VerifyEmail error: %v", err)
		}
		s1, err := svc.Login(context.Background(), identity.LoginInput{
			Email:    "dave@example.com",
			Password: "InitialPassword!1",
		}, identity.RequestMeta{})
		if err != nil {
			t.Fatalf("Login 1 error: %v", err)
		}
		s2, err := svc.Login(context.Background(), identity.LoginInput{
			Email:    "dave@example.com",
			Password: "InitialPassword!1",
		}, identity.RequestMeta{})
		if err != nil {
			t.Fatalf("Login 2 error: %v", err)
		}

		if err := svc.ChangePassword(context.Background(), reg.User.ID, "InitialPassword!1", "UpdatedPassword!2", s2.RefreshToken, identity.RequestMeta{}); err != nil {
			t.Fatalf("ChangePassword error: %v", err)
		}
		if _, err := svc.Refresh(context.Background(), s1.RefreshToken, identity.RequestMeta{}); !errors.Is(err, identity.ErrSessionNotFound) {
			t.Fatalf("expected other session revoked, got %v", err)
		}
		if _, err := svc.Refresh(context.Background(), s2.RefreshToken, identity.RequestMeta{}); err != nil {
			t.Fatalf("expected current session preserved, got %v", err)
		}
	})
}

func TestAsyncAuthMailer(t *testing.T) {
	t.Parallel()

	t.Run("Sends HTML-escaped verification and reset emails, retries transient errors, and masks logs", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

		sender := &stubNotificationEmailSender{
			failFunc: func(call int) error {
				if call == 1 {
					return &notifications.ProviderError{Provider: "resend", Status: 503, Message: "temporary", Permanent: false}
				}
				return nil
			},
		}
		mailer := identity.NewAsyncAuthMailer(sender, logger, 8)
		ctx, cancel := context.WithCancel(context.Background())
		mailer.Start(ctx)

		err := mailer.SendVerificationEmail(context.Background(), "alice@example.com", `<script>Alice</script>`, "https://app.example.com/verify-email?token=super-secret-verify-tok")
		if err != nil {
			t.Fatalf("SendVerificationEmail error: %v", err)
		}
		err = mailer.SendPasswordResetEmail(context.Background(), "alice@example.com", "Alice", "https://app.example.com/reset-password?token=super-secret-reset-tok")
		if err != nil {
			t.Fatalf("SendPasswordResetEmail error: %v", err)
		}

		mailer.Close()
		cancel()

		sender.mu.Lock()
		calls := sender.calls
		msgs := append([]notifications.EmailMessage(nil), sender.messages...)
		sender.mu.Unlock()

		if calls != 3 || len(msgs) != 3 {
			t.Fatalf("expected 3 total attempts (1 transient failure + 2 successes), got calls=%d", calls)
		}
		if strings.Contains(msgs[0].HTMLBody, "<script>") || !strings.Contains(msgs[0].HTMLBody, "&lt;script&gt;Alice&lt;/script&gt;") {
			t.Fatalf("HTML body not safely escaped: %s", msgs[0].HTMLBody)
		}
		if strings.Contains(logBuf.String(), "super-secret-verify-tok") || strings.Contains(logBuf.String(), "super-secret-reset-tok") {
			t.Fatal("raw auth token leaked to logs")
		}
	})

	t.Run("Returns ErrEmailQueueFull when queue is saturated", func(t *testing.T) {
		t.Parallel()
		sender := &stubNotificationEmailSender{}
		mailer := identity.NewAsyncAuthMailer(sender, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
		// Not started yet so queue capacity 1 fills deterministically
		if err := mailer.SendVerificationEmail(context.Background(), "a@example.com", "A", "https://example.com/v?token=1"); err != nil {
			t.Fatalf("first enqueue failed: %v", err)
		}
		if err := mailer.SendVerificationEmail(context.Background(), "b@example.com", "B", "https://example.com/v?token=2"); !errors.Is(err, identity.ErrEmailQueueFull) {
			t.Fatalf("expected ErrEmailQueueFull, got %v", err)
		}
		mailer.Close()
	})

	t.Run("Logs permanent provider errors with status and reason without leaking tokens", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		sender := &stubNotificationEmailSender{
			failFunc: func(_ int) error {
				return &notifications.ProviderError{
					Provider:  "resend",
					Status:    403,
					Message:   "HTTP 403 (validation_error): domain not verified",
					Permanent: true,
				}
			},
		}
		mailer := identity.NewAsyncAuthMailer(sender, logger, 4)
		ctx, cancel := context.WithCancel(context.Background())
		mailer.Start(ctx)
		if err := mailer.SendVerificationEmail(context.Background(), "alice@example.com", "Alice", "https://app.example.com/verify-email?token=top-secret-tok"); err != nil {
			t.Fatalf("enqueue error: %v", err)
		}
		mailer.Close()
		cancel()

		logs := logBuf.String()
		if !strings.Contains(logs, "validation_error") || !strings.Contains(logs, `"status":403`) {
			t.Fatalf("expected permanent provider error status and message in logs, got %s", logs)
		}
		if strings.Contains(logs, "top-secret-tok") {
			t.Fatal("raw token leaked to logs")
		}
	})
}

func TestIdentityHandlerCookiesAndCSRF(t *testing.T) {
	t.Parallel()

	jwtSecret := []byte("identity-handler-test-secret-32-bytes!")
	store := newFakeUserStore()
	mailer := &recordingAuthEmailSender{}
	svc := identity.NewService(store, &fakeBizProvisioner{}, &recordingAudit{}, jwtSecret, 15*time.Minute, 24*time.Hour, identity.ServiceOptions{
		EmailSender: mailer,
		FrontendURL: "https://app.aibos.test",
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	h := identity.NewHandler(svc, nil, nil, false)

	r := chi.NewRouter()
	r.Mount("/api/v1/auth", h.Routes(jwtSecret))
	r.Group(func(me chi.Router) {
		me.Use(httpserver.Authenticate(jwtSecret))
		me.Use(httpserver.RequireAuth)
		me.Use(httpserver.RequireCSRFForCookies)
		me.Mount("/api/v1/me", h.MeRoutes())
	})

	// 1. GET /csrf issues cookie, header, and JSON body
	csrfReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/csrf", nil)
	csrfRec := httptest.NewRecorder()
	r.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusOK {
		t.Fatalf("GET /csrf status = %d, want 200", csrfRec.Code)
	}
	csrfHeader := csrfRec.Header().Get(httpserver.CSRFHeaderName)
	var csrfCookie *http.Cookie
	for _, c := range csrfRec.Result().Cookies() {
		if c.Name == httpserver.CSRFCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || csrfCookie.Value == "" || csrfCookie.Value != csrfHeader || csrfCookie.HttpOnly {
		t.Fatalf("unexpected csrf cookie/header: cookie=%+v header=%q", csrfCookie, csrfHeader)
	}

	// 2. Register creates an unverified account without setting session cookies
	regBody, _ := json.Marshal(map[string]string{
		"email":    "eve@example.com",
		"password": "StrongPassword!1",
		"fullName": "Eve",
	})
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewReader(regBody))
	regRec := httptest.NewRecorder()
	r.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("POST /register status = %d, want 201; body=%s", regRec.Code, regRec.Body.String())
	}
	for _, c := range regRec.Result().Cookies() {
		if (c.Name == httpserver.AccessCookieName || c.Name == httpserver.RefreshCookieName) && c.Value != "" {
			t.Fatalf("expected no active session cookies on unverified register, got %+v", c)
		}
	}

	// 2b. Login before verification returns 403 email_not_verified
	loginPayloadBytes, _ := json.Marshal(map[string]string{
		"email":    "eve@example.com",
		"password": "StrongPassword!1",
	})
	unverifiedLoginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginPayloadBytes))
	unverifiedLoginRec := httptest.NewRecorder()
	r.ServeHTTP(unverifiedLoginRec, unverifiedLoginReq)
	if unverifiedLoginRec.Code != http.StatusForbidden {
		t.Fatalf("POST /login before verify status = %d, want 403; body=%s", unverifiedLoginRec.Code, unverifiedLoginRec.Body.String())
	}
	if !strings.Contains(unverifiedLoginRec.Body.String(), "email_not_verified") {
		t.Fatalf("expected email_not_verified error code, got %s", unverifiedLoginRec.Body.String())
	}

	// 2c. Unauthenticated POST /auth/resend-verification works with email payload
	unauthResendReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/resend-verification", strings.NewReader(`{"email":"eve@example.com"}`))
	unauthResendRec := httptest.NewRecorder()
	r.ServeHTTP(unauthResendRec, unauthResendReq)
	if unauthResendRec.Code != http.StatusOK {
		t.Fatalf("unauth resend-verification status = %d, want 200; body=%s", unauthResendRec.Code, unauthResendRec.Body.String())
	}

	// 2d. Verify email, then login to receive access, refresh, and csrf cookies
	mailer.mu.Lock()
	verifyToken := mailer.emails[len(mailer.emails)-1].token
	mailer.mu.Unlock()
	verifyBody, _ := json.Marshal(map[string]string{"token": verifyToken})
	verifyRec := httptest.NewRecorder()
	r.ServeHTTP(verifyRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/verify-email", bytes.NewReader(verifyBody)))
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("POST /verify-email status = %d, want 200; body=%s", verifyRec.Code, verifyRec.Body.String())
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginPayloadBytes))
	loginRec := httptest.NewRecorder()
	r.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /login after verify status = %d, want 200; body=%s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	cookieMap := make(map[string]*http.Cookie)
	for _, c := range cookies {
		cookieMap[c.Name] = c
	}
	if cookieMap[httpserver.AccessCookieName] == nil || cookieMap[httpserver.RefreshCookieName] == nil || cookieMap[httpserver.CSRFCookieName] == nil {
		t.Fatalf("expected access, refresh, and csrf cookies on login; got %+v", cookieMap)
	}

	// 3. Cookie-only PATCH /me fails without X-CSRF-Token and succeeds with X-CSRF-Token
	patchNoCSRF := httptest.NewRequest(http.MethodPatch, "/api/v1/me", strings.NewReader(`{"fullName":"Eve Updated"}`))
	for _, c := range cookies {
		patchNoCSRF.AddCookie(c)
	}
	recNoCSRF := httptest.NewRecorder()
	r.ServeHTTP(recNoCSRF, patchNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie PATCH /me without CSRF status = %d, want 403", recNoCSRF.Code)
	}

	patchWithCSRF := httptest.NewRequest(http.MethodPatch, "/api/v1/me", strings.NewReader(`{"fullName":"Eve Updated"}`))
	for _, c := range cookies {
		patchWithCSRF.AddCookie(c)
	}
	patchWithCSRF.Header.Set(httpserver.CSRFHeaderName, cookieMap[httpserver.CSRFCookieName].Value)
	recWithCSRF := httptest.NewRecorder()
	r.ServeHTTP(recWithCSRF, patchWithCSRF)
	if recWithCSRF.Code != http.StatusOK {
		t.Fatalf("cookie PATCH /me with CSRF status = %d, want 200; body=%s", recWithCSRF.Code, recWithCSRF.Body.String())
	}

	// 4. Cookie-only POST /auth/resend-verification enforces CSRF and dispatches email when valid
	resendNoCSRF := httptest.NewRequest(http.MethodPost, "/api/v1/auth/resend-verification", nil)
	for _, c := range cookies {
		resendNoCSRF.AddCookie(c)
	}
	recResendNoCSRF := httptest.NewRecorder()
	r.ServeHTTP(recResendNoCSRF, resendNoCSRF)
	if recResendNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie resend-verification without CSRF status = %d, want 403", recResendNoCSRF.Code)
	}

	resendOK := httptest.NewRequest(http.MethodPost, "/api/v1/auth/resend-verification", nil)
	for _, c := range cookies {
		resendOK.AddCookie(c)
	}
	resendOK.Header.Set(httpserver.CSRFHeaderName, cookieMap[httpserver.CSRFCookieName].Value)
	recResendOK := httptest.NewRecorder()
	r.ServeHTTP(recResendOK, resendOK)
	if recResendOK.Code != http.StatusOK {
		t.Fatalf("cookie resend-verification with CSRF status = %d, want 200; body=%s", recResendOK.Code, recResendOK.Body.String())
	}

	// 5. Cookie-based POST /auth/refresh rejects missing CSRF and rotates cookies when valid
	refreshNoCSRF := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	for _, c := range cookies {
		refreshNoCSRF.AddCookie(c)
	}
	recRefreshNoCSRF := httptest.NewRecorder()
	r.ServeHTTP(recRefreshNoCSRF, refreshNoCSRF)
	if recRefreshNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie refresh without CSRF status = %d, want 403; body=%s", recRefreshNoCSRF.Code, recRefreshNoCSRF.Body.String())
	}

	refreshOK := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	for _, c := range cookies {
		refreshOK.AddCookie(c)
	}
	refreshOK.Header.Set(httpserver.CSRFHeaderName, cookieMap[httpserver.CSRFCookieName].Value)
	recRefreshOK := httptest.NewRecorder()
	r.ServeHTTP(recRefreshOK, refreshOK)
	if recRefreshOK.Code != http.StatusOK {
		t.Fatalf("cookie refresh with CSRF status = %d, want 200; body=%s", recRefreshOK.Code, recRefreshOK.Body.String())
	}

	// 6. Logout clears access, refresh, and csrf cookies
	refreshedCookies := recRefreshOK.Result().Cookies()
	var refreshedCSRF string
	for _, c := range refreshedCookies {
		if c.Name == httpserver.CSRFCookieName {
			refreshedCSRF = c.Value
		}
	}
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	for _, c := range refreshedCookies {
		logoutReq.AddCookie(c)
	}
	logoutReq.Header.Set(httpserver.CSRFHeaderName, refreshedCSRF)
	logoutRec := httptest.NewRecorder()
	r.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("cookie logout status = %d, want 200; body=%s", logoutRec.Code, logoutRec.Body.String())
	}
	clearedCount := 0
	for _, c := range logoutRec.Result().Cookies() {
		if (c.Name == httpserver.AccessCookieName || c.Name == httpserver.RefreshCookieName || c.Name == httpserver.CSRFCookieName) && c.MaxAge < 0 {
			clearedCount++
		}
	}
	if clearedCount != 3 {
		t.Fatalf("expected all 3 auth/csrf cookies cleared on logout, cleared=%d", clearedCount)
	}
}

type fakeBizInviteStore struct {
	listBizFn   func(ctx context.Context, userID string) ([]businesses.UserBusinessSummary, error)
	listInvFn   func(ctx context.Context, userID string) ([]businesses.PendingInvitation, error)
	acceptInvFn func(ctx context.Context, userID, invitationID string, idempotencyKey *string, meta businesses.RequestMeta) (*businesses.MemberDetail, error)
}

func (f *fakeBizInviteStore) CheckUserEmailVerified(context.Context, string) error {
	return nil
}
func (f *fakeBizInviteStore) CreateBusinessWithMember(context.Context, *businesses.Business, string) error {
	return nil
}
func (f *fakeBizInviteStore) GetBusinessByID(context.Context, string, string) (*businesses.Business, string, error) {
	return nil, "", businesses.ErrBusinessNotFound
}
func (f *fakeBizInviteStore) UpdateBusiness(context.Context, string, string, businesses.UpdateBusinessInput) (*businesses.Business, error) {
	return nil, nil
}
func (f *fakeBizInviteStore) ListBusinessesForUser(ctx context.Context, userID string) ([]businesses.UserBusinessSummary, error) {
	if f.listBizFn != nil {
		return f.listBizFn(ctx, userID)
	}
	return nil, nil
}
func (f *fakeBizInviteStore) ListPendingInvitationsForUser(ctx context.Context, userID string) ([]businesses.PendingInvitation, error) {
	if f.listInvFn != nil {
		return f.listInvFn(ctx, userID)
	}
	return nil, nil
}
func (f *fakeBizInviteStore) AcceptInvitation(ctx context.Context, userID, invitationID string, idempotencyKey *string, meta businesses.RequestMeta) (*businesses.MemberDetail, error) {
	if f.acceptInvFn != nil {
		return f.acceptInvFn(ctx, userID, invitationID, idempotencyKey, meta)
	}
	return nil, businesses.ErrInvitationNotFound
}
func (f *fakeBizInviteStore) ListMembers(context.Context, string, string) ([]businesses.MemberDetail, error) {
	return nil, nil
}
func (f *fakeBizInviteStore) InviteMember(context.Context, string, string, string, string) (*businesses.MemberDetail, error) {
	return nil, nil
}
func (f *fakeBizInviteStore) UpdateMember(context.Context, string, string, string, *string, *string) (*businesses.MemberDetail, error) {
	return nil, nil
}
func (f *fakeBizInviteStore) RemoveMember(context.Context, string, string, string) error {
	return nil
}

func TestMeInvitationsHandlerAndErrorMapping(t *testing.T) {
	t.Parallel()

	jwtSecret := []byte("identity-invitations-test-secret-32-bytes")
	userID := uuid.NewString()
	bizID := uuid.NewString()
	invID := uuid.NewString()
	otherInvID := uuid.NewString()
	suspendedInvID := uuid.NewString()
	acceptedInvID := uuid.NewString()

	userToken, err := security.GenerateAccessToken(userID, "carol@example.com", jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	bizStore := &fakeBizInviteStore{
		listInvFn: func(_ context.Context, uid string) ([]businesses.PendingInvitation, error) {
			if uid != userID {
				return nil, nil
			}
			now := time.Now().UTC()
			return []businesses.PendingInvitation{{
				ID:           invID,
				BusinessID:   bizID,
				BusinessName: "Alice Bakery",
				Role:         "staff",
				Status:       "invited",
				InvitedAt:    &now,
				CreatedAt:    now,
			}}, nil
		},
		acceptInvFn: func(_ context.Context, uid, invitationID string, idempotencyKey *string, _ businesses.RequestMeta) (*businesses.MemberDetail, error) {
			if uid != userID {
				return nil, businesses.ErrInvitationNotFound
			}
			switch invitationID {
			case invID:
				return &businesses.MemberDetail{
					ID:         invID,
					BusinessID: bizID,
					UserID:     userID,
					Role:       "staff",
					Status:     "active",
					User:       businesses.UserSummary{ID: userID, Email: "carol@example.com", FullName: "Carol", Status: "active"},
				}, nil
			case suspendedInvID:
				return nil, businesses.ErrBusinessSuspended
			case acceptedInvID:
				return nil, businesses.ErrInvitationNotPending
			case otherInvID:
				return nil, businesses.ErrInvitationNotFound
			default:
				return nil, businesses.ErrInvitationNotFound
			}
		},
	}

	userStore := newFakeUserStore()
	idSvc := identity.NewService(userStore, bizStore, &recordingAudit{}, jwtSecret, 15*time.Minute, 24*time.Hour)
	bizSvc := businesses.NewService(bizStore, &recordingAudit{})
	h := identity.NewHandler(idSvc, bizSvc, nil, false)

	r := chi.NewRouter()
	r.Group(func(me chi.Router) {
		me.Use(httpserver.Authenticate(jwtSecret))
		me.Use(httpserver.RequireAuth)
		me.Use(httpserver.RequireCSRFForCookies)
		me.Mount("/api/v1/me", h.MeRoutes())
	})

	// Unauthenticated blocked
	unauthRec := httptest.NewRecorder()
	r.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/me/invitations", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list invitations = %d, want 401", unauthRec.Code)
	}

	// List invitations
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/me/invitations", nil)
	listReq.Header.Set("Authorization", "Bearer "+userToken)
	listRec := httptest.NewRecorder()
	r.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list invitations = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listEnv struct {
		Data struct {
			Invitations []businesses.PendingInvitation `json:"invitations"`
		} `json:"data"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listEnv)
	if len(listEnv.Data.Invitations) != 1 || listEnv.Data.Invitations[0].ID != invID {
		t.Fatalf("unexpected invitations response: %+v", listEnv.Data.Invitations)
	}

	// Cookie mutation without CSRF blocked
	cookieNoCSRF := httptest.NewRequest(http.MethodPost, "/api/v1/me/invitations/"+invID+"/accept", nil)
	cookieNoCSRF.AddCookie(&http.Cookie{Name: httpserver.AccessCookieName, Value: userToken})
	recNoCSRF := httptest.NewRecorder()
	r.ServeHTTP(recNoCSRF, cookieNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie accept without CSRF = %d, want 403", recNoCSRF.Code)
	}

	// Accept invitation succeeds
	acceptReq := httptest.NewRequest(http.MethodPost, "/api/v1/me/invitations/"+invID+"/accept", nil)
	acceptReq.Header.Set("Authorization", "Bearer "+userToken)
	acceptReq.Header.Set("Idempotency-Key", "idem-accept-1")
	acceptRec := httptest.NewRecorder()
	r.ServeHTTP(acceptRec, acceptReq)
	if acceptRec.Code != http.StatusOK {
		t.Fatalf("accept invitation = %d: %s", acceptRec.Code, acceptRec.Body.String())
	}
	var memEnv struct {
		Data businesses.MemberDetail `json:"data"`
	}
	_ = json.Unmarshal(acceptRec.Body.Bytes(), &memEnv)
	if memEnv.Data.Status != "active" || memEnv.Data.BusinessID != bizID {
		t.Fatalf("unexpected accepted member: %+v", memEnv.Data)
	}

	// Error mappings: 404, 403 suspended, 409 already handled, 400 bad idempotency key
	for _, tc := range []struct {
		id     string
		idem   string
		status int
	}{
		{otherInvID, "", http.StatusNotFound},
		{"not-a-uuid", "", http.StatusNotFound},
		{suspendedInvID, "", http.StatusForbidden},
		{acceptedInvID, "", http.StatusConflict},
		{invID, strings.Repeat("x", 129), http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/me/invitations/"+tc.id+"/accept", nil)
		req.Header.Set("Authorization", "Bearer "+userToken)
		if tc.idem != "" {
			req.Header.Set("Idempotency-Key", tc.idem)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("accept(%s) status = %d, want %d; body=%s", tc.id, rec.Code, tc.status, rec.Body.String())
		}
	}
}
