package identity

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/google/uuid"
)

const (
	defaultMailerQueueSize   = 256
	defaultMailerSendTimeout = 15 * time.Second
	defaultMailerMaxAttempts = 3
)

// ErrEmailQueueFull is returned when the async auth email queue is saturated.
var ErrEmailQueueFull = errors.New("auth email dispatch queue is full")

type authEmailJob struct {
	kind    string
	message notifications.EmailMessage
}

// AsyncAuthMailer dispatches verification and password reset emails asynchronously
// through notifications.EmailSender without blocking HTTP requests or storing raw tokens in DB/logs.
type AsyncAuthMailer struct {
	sender      notifications.EmailSender
	logger      *slog.Logger
	jobs        chan authEmailJob
	sendTimeout time.Duration
	maxAttempts int
	retryDelay  time.Duration

	mu      sync.RWMutex
	started bool
	closed  bool
	wg      sync.WaitGroup
}

// NewAsyncAuthMailer creates a bounded non-blocking auth email dispatcher.
func NewAsyncAuthMailer(sender notifications.EmailSender, logger *slog.Logger, queueSize int) *AsyncAuthMailer {
	if logger == nil {
		logger = slog.Default()
	}
	if queueSize <= 0 {
		queueSize = defaultMailerQueueSize
	}
	return &AsyncAuthMailer{
		sender:      sender,
		logger:      logger,
		jobs:        make(chan authEmailJob, queueSize),
		sendTimeout: defaultMailerSendTimeout,
		maxAttempts: defaultMailerMaxAttempts,
		retryDelay:  time.Second,
	}
}

// Start launches the background dispatch loop and drains queued jobs when ctx is cancelled.
func (m *AsyncAuthMailer) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		for {
			select {
			case job, ok := <-m.jobs:
				if !ok {
					return
				}
				m.deliverWithRetry(ctx, job)
			case <-ctx.Done():
				m.drainPending()
				return
			}
		}
	}()
}

// Close stops accepting new jobs, waits for the background loop, and drains any jobs queued during HTTP shutdown.
func (m *AsyncAuthMailer) Close() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.jobs)
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.drainPending()
}

// SendVerificationEmail enqueues an account email verification message.
func (m *AsyncAuthMailer) SendVerificationEmail(_ context.Context, toEmail, fullName, verifyURL string) error {
	name := strings.TrimSpace(fullName)
	if name == "" {
		name = "there"
	}
	subject := "Verify your AI-BOS email address"
	textBody := fmt.Sprintf("Hi %s,\n\nVerify your AI-BOS email address by opening this link:\n%s\n\nThis link expires in 24 hours. If you did not create an AI-BOS account, you can ignore this message.", name, verifyURL)
	htmlBody := fmt.Sprintf("<p>Hi %s,</p><p>Verify your AI-BOS email address by clicking the link below:</p><p><a href=\"%s\">Verify email address</a></p><p>This link expires in 24 hours. If you did not create an AI-BOS account, you can ignore this message.</p>",
		html.EscapeString(name), html.EscapeString(verifyURL))

	return m.enqueue(authEmailJob{
		kind: "email_verification",
		message: notifications.EmailMessage{
			To:             toEmail,
			Subject:        subject,
			TextBody:       textBody,
			HTMLBody:       htmlBody,
			IdempotencyKey: "auth-verify-" + uuid.NewString(),
		},
	})
}

// SendPasswordResetEmail enqueues a password reset message.
func (m *AsyncAuthMailer) SendPasswordResetEmail(_ context.Context, toEmail, fullName, resetURL string) error {
	name := strings.TrimSpace(fullName)
	if name == "" {
		name = "there"
	}
	subject := "Reset your AI-BOS password"
	textBody := fmt.Sprintf("Hi %s,\n\nReset your AI-BOS password using this link:\n%s\n\nThis link expires in 1 hour. If you did not request a password reset, you can safely ignore this message.", name, resetURL)
	htmlBody := fmt.Sprintf("<p>Hi %s,</p><p>Reset your AI-BOS password using the link below:</p><p><a href=\"%s\">Reset password</a></p><p>This link expires in 1 hour. If you did not request a password reset, you can safely ignore this message.</p>",
		html.EscapeString(name), html.EscapeString(resetURL))

	return m.enqueue(authEmailJob{
		kind: "password_reset",
		message: notifications.EmailMessage{
			To:             toEmail,
			Subject:        subject,
			TextBody:       textBody,
			HTMLBody:       htmlBody,
			IdempotencyKey: "auth-reset-" + uuid.NewString(),
		},
	})
}

func (m *AsyncAuthMailer) enqueue(job authEmailJob) error {
	if m.sender == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return errors.New("auth mailer is closed")
	}
	select {
	case m.jobs <- job:
		return nil
	default:
		return ErrEmailQueueFull
	}
}

func (m *AsyncAuthMailer) drainPending() {
	for {
		select {
		case job, ok := <-m.jobs:
			if !ok {
				return
			}
			m.deliverWithRetry(context.Background(), job)
		default:
			return
		}
	}
}

func (m *AsyncAuthMailer) deliverWithRetry(parentCtx context.Context, job authEmailJob) {
	for attempt := 1; attempt <= m.maxAttempts; attempt++ {
		baseCtx := parentCtx
		if baseCtx == nil || baseCtx.Err() != nil {
			baseCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(baseCtx, m.sendTimeout)
		_, err := m.sender.SendEmail(ctx, job.message)
		cancel()
		if err == nil {
			return
		}
		if notifications.IsPermanentProviderError(err) || attempt == m.maxAttempts {
			attrs := []any{
				"kind", job.kind,
				"destination", notifications.MaskDestination(notifications.ChannelEmail, job.message.To),
				"attempt", attempt,
				"permanent", notifications.IsPermanentProviderError(err),
				"error", err.Error(),
			}
			var pErr *notifications.ProviderError
			if errors.As(err, &pErr) && pErr.Status > 0 {
				attrs = append(attrs, "status", pErr.Status, "provider", pErr.Provider)
			}
			m.logger.Warn("auth email delivery failed", attrs...)
			return
		}
		timer := time.NewTimer(time.Duration(attempt) * m.retryDelay)
		select {
		case <-timer.C:
		case <-baseCtx.Done():
			timer.Stop()
			return
		}
	}
}
