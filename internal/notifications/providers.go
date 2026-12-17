package notifications

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"regexp"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
)

type EmailMessage struct {
	To             string
	Subject        string
	TextBody       string
	HTMLBody       string
	IdempotencyKey string
}

type WhatsAppMessage struct {
	To             string
	TemplateName   string
	LanguageCode   string
	BodyParams     []string
	IdempotencyKey string
}

type SMSMessage struct {
	From           string
	To             string
	Body           string
	IdempotencyKey string
}

type SendResult struct {
	Provider          string
	ProviderMessageID string
}

type ProviderError struct {
	Provider  string
	Status    int
	Message   string
	Permanent bool
	Err       error
}

func (e *ProviderError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s provider error: %s", e.Provider, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s provider error: %v", e.Provider, e.Err)
	}
	return fmt.Sprintf("%s provider error (status %d)", e.Provider, e.Status)
}

func (e *ProviderError) Unwrap() error {
	return e.Err
}

func IsPermanentProviderError(err error) bool {
	var pErr *ProviderError
	if errors.As(err, &pErr) {
		return pErr.Permanent
	}
	return false
}

type EmailSender interface {
	SendEmail(ctx context.Context, msg EmailMessage) (SendResult, error)
}

type WhatsAppSender interface {
	SendWhatsApp(ctx context.Context, msg WhatsAppMessage) (SendResult, error)
}

type SMSSender interface {
	SendSMS(ctx context.Context, msg SMSMessage) (SendResult, error)
}

type ProviderBundle struct {
	Email    EmailSender
	WhatsApp WhatsAppSender
	SMS      SMSSender
}

func resolveEmailProviderName(cfg config.NotificationConfig, isLocalOrTest bool) string {
	provider := strings.ToLower(strings.TrimSpace(cfg.EmailProvider))
	switch provider {
	case "resend":
		if strings.TrimSpace(cfg.ResendAPIKey) != "" {
			return "resend"
		}
		return "unconfigured_resend"
	case "smtp":
		if strings.TrimSpace(cfg.SMTPAddr) != "" {
			return "smtp"
		}
		return "unconfigured_smtp"
	default:
		switch {
		case strings.TrimSpace(cfg.ResendAPIKey) != "":
			return "resend"
		case isLocalOrTest && strings.TrimSpace(cfg.SMTPAddr) != "":
			return "smtp"
		case isLocalOrTest:
			return "local_noop"
		default:
			return "unconfigured_resend"
		}
	}
}

func NewProviderBundle(cfg config.NotificationConfig, isLocalOrTest bool) ProviderBundle {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}

	var emailSender EmailSender
	switch resolveEmailProviderName(cfg, isLocalOrTest) {
	case "resend":
		emailSender = NewResendEmailSender(cfg.ResendBaseURL, cfg.ResendAPIKey, cfg.EmailFrom, httpClient)
	case "smtp":
		emailSender = NewSMTPEmailSender(cfg.SMTPAddr, cfg.SMTPUsername, cfg.SMTPPassword, cfg.EmailFrom, timeout)
	case "local_noop":
		emailSender = LocalNoopSender{}
	case "unconfigured_smtp":
		emailSender = UnconfiguredSender{Provider: "smtp"}
	default:
		emailSender = UnconfiguredSender{Provider: "resend"}
	}

	var waSender WhatsAppSender
	if strings.TrimSpace(cfg.WhatsAppAccessToken) != "" && strings.TrimSpace(cfg.WhatsAppPhoneNumberID) != "" {
		waSender = NewWhatsAppCloudSender(cfg.WhatsAppBaseURL, cfg.WhatsAppPhoneNumberID, cfg.WhatsAppAccessToken, httpClient)
	} else if isLocalOrTest {
		waSender = LocalNoopSender{}
	} else {
		waSender = UnconfiguredSender{Provider: "whatsapp_cloud"}
	}

	var smsSender SMSSender
	if strings.TrimSpace(cfg.SMSEndpoint) != "" {
		smsSender = NewHTTPSMSSender(cfg.SMSEndpoint, cfg.SMSAPIKey, cfg.SMSFrom, httpClient)
	} else if isLocalOrTest {
		smsSender = LocalNoopSender{}
	} else {
		smsSender = UnconfiguredSender{Provider: "sms"}
	}

	return ProviderBundle{
		Email:    emailSender,
		WhatsApp: waSender,
		SMS:      smsSender,
	}
}

// LogEmailProviderStatus logs the resolved email transport and warns about sandbox sender domains.
func LogEmailProviderStatus(logger *slog.Logger, cfg config.NotificationConfig, isLocalOrTest bool) {
	if logger == nil {
		logger = slog.Default()
	}
	switch resolveEmailProviderName(cfg, isLocalOrTest) {
	case "resend":
		logger.Info("email provider configured", "provider", "resend")
		fromLower := strings.ToLower(strings.TrimSpace(cfg.EmailFrom))
		if strings.Contains(fromLower, "@resend.dev") || strings.Contains(fromLower, ".local") {
			logger.Warn("EMAIL_FROM uses sandbox or local domain with Resend; Resend rejects external recipients until a verified domain is configured in EMAIL_FROM (or use EMAIL_PROVIDER=smtp with local Mailpit)")
		}
	case "smtp":
		logger.Info("email provider configured", "provider", "smtp", "smtpAddr", cfg.SMTPAddr)
	case "local_noop":
		logger.Info("email provider configured", "provider", "local_noop")
	default:
		logger.Warn("email provider is not configured; email delivery will fail")
	}
}

type LocalNoopSender struct{}

func (LocalNoopSender) SendEmail(_ context.Context, _ EmailMessage) (SendResult, error) {
	return SendResult{Provider: "local_noop", ProviderMessageID: "local-email-" + uuid.NewString()}, nil
}

func (LocalNoopSender) SendWhatsApp(_ context.Context, _ WhatsAppMessage) (SendResult, error) {
	return SendResult{Provider: "local_noop", ProviderMessageID: "local-wa-" + uuid.NewString()}, nil
}

func (LocalNoopSender) SendSMS(_ context.Context, _ SMSMessage) (SendResult, error) {
	return SendResult{Provider: "local_noop", ProviderMessageID: "local-sms-" + uuid.NewString()}, nil
}

type UnconfiguredSender struct {
	Provider string
}

func (s UnconfiguredSender) err() error {
	return &ProviderError{
		Provider:  s.Provider,
		Message:   "provider credentials are not configured",
		Permanent: true,
	}
}

func (s UnconfiguredSender) SendEmail(context.Context, EmailMessage) (SendResult, error) {
	return SendResult{}, s.err()
}

func (s UnconfiguredSender) SendWhatsApp(context.Context, WhatsAppMessage) (SendResult, error) {
	return SendResult{}, s.err()
}

func (s UnconfiguredSender) SendSMS(context.Context, SMSMessage) (SendResult, error) {
	return SendResult{}, s.err()
}

type ResendEmailSender struct {
	baseURL string
	apiKey  string
	from    string
	client  *http.Client
}

func NewResendEmailSender(baseURL, apiKey, from string, client *http.Client) *ResendEmailSender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &ResendEmailSender{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		from:    from,
		client:  client,
	}
}

func (s *ResendEmailSender) SendEmail(ctx context.Context, msg EmailMessage) (SendResult, error) {
	payload := map[string]any{
		"from":    s.from,
		"to":      []string{msg.To},
		"subject": msg.Subject,
		"text":    msg.TextBody,
	}
	if msg.HTMLBody != "" {
		payload["html"] = msg.HTMLBody
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "resend", Permanent: true, Message: "marshal request", Err: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/emails", bytes.NewReader(body))
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "resend", Permanent: true, Message: "build request", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	req.Header.Set("Content-Type", "application/json")
	if msg.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", msg.IdempotencyKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "resend", Permanent: false, Message: "request failed", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(respBytes, &parsed)
		return SendResult{Provider: "resend", ProviderMessageID: parsed.ID}, nil
	}

	permanent := resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusUnprocessableEntity ||
		resp.StatusCode == http.StatusForbidden
	return SendResult{}, &ProviderError{
		Provider:  "resend",
		Status:    resp.StatusCode,
		Message:   formatResendError(resp.StatusCode, respBytes),
		Permanent: permanent,
	}
}

var emailRedactPattern = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

func redactEmailsInText(text string) string {
	return emailRedactPattern.ReplaceAllStringFunc(text, func(match string) string {
		return MaskDestination(ChannelEmail, match)
	})
}

func formatResendError(statusCode int, body []byte) string {
	var parsed struct {
		Name    string `json:"name"`
		Message string `json:"message"`
	}
	if len(body) > 0 && json.Unmarshal(body, &parsed) == nil {
		msg := strings.TrimSpace(redactEmailsInText(parsed.Message))
		name := strings.TrimSpace(parsed.Name)
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		switch {
		case name != "" && msg != "":
			return fmt.Sprintf("HTTP %d (%s): %s", statusCode, name, msg)
		case msg != "":
			return fmt.Sprintf("HTTP %d: %s", statusCode, msg)
		case name != "":
			return fmt.Sprintf("HTTP %d (%s)", statusCode, name)
		}
	}
	return fmt.Sprintf("HTTP %d", statusCode)
}

// SMTPEmailSender delivers transactional emails over SMTP (for local Mailpit/SMTP relays).
type SMTPEmailSender struct {
	addr     string
	username string
	password string
	from     string
	timeout  time.Duration
}

// NewSMTPEmailSender creates an SMTP email sender targeting addr (host:port).
func NewSMTPEmailSender(addr, username, password, from string, timeout time.Duration) *SMTPEmailSender {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &SMTPEmailSender{
		addr:     strings.TrimSpace(addr),
		username: strings.TrimSpace(username),
		password: password,
		from:     strings.TrimSpace(from),
		timeout:  timeout,
	}
}

func (s *SMTPEmailSender) SendEmail(ctx context.Context, msg EmailMessage) (SendResult, error) {
	fromHeader := sanitizeSMTPHeader(s.from)
	fromAddr, err := mail.ParseAddress(fromHeader)
	if err != nil || !strings.Contains(fromAddr.Address, "@") {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: true, Message: "invalid EMAIL_FROM sender address", Err: err}
	}

	toHeader := sanitizeSMTPHeader(msg.To)
	toAddr, err := mail.ParseAddress(toHeader)
	if err != nil || !strings.Contains(toAddr.Address, "@") {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: true, Message: "invalid recipient email address", Err: err}
	}

	subject := sanitizeSMTPHeader(msg.Subject)
	msgID := newSMTPMessageID(fromAddr.Address)
	rawMsg, err := buildSMTPRawMessage(fromHeader, toHeader, subject, msgID, msg.TextBody, msg.HTMLBody)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: true, Message: "build SMTP message", Err: err}
	}

	dialCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", s.addr)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "connect SMTP server", Err: err}
	}
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	host, _, _ := net.SplitHostPort(s.addr)
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "SMTP handshake failed", Err: err}
	}
	defer func() { _ = client.Close() }()

	if s.username != "" {
		auth := smtp.PlainAuth("", s.username, s.password, host)
		if err := client.Auth(auth); err != nil {
			return SendResult{}, &ProviderError{Provider: "smtp", Permanent: true, Message: "SMTP authentication failed", Err: err}
		}
	}
	if err := client.Mail(fromAddr.Address); err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "SMTP MAIL FROM failed", Err: err}
	}
	if err := client.Rcpt(toAddr.Address); err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: true, Message: "SMTP RCPT TO rejected", Err: err}
	}
	wc, err := client.Data()
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "SMTP DATA failed", Err: err}
	}
	if _, err := wc.Write(rawMsg); err != nil {
		_ = wc.Close()
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "SMTP write failed", Err: err}
	}
	if err := wc.Close(); err != nil {
		return SendResult{}, &ProviderError{Provider: "smtp", Permanent: false, Message: "SMTP commit failed", Err: err}
	}
	_ = client.Quit()

	return SendResult{Provider: "smtp", ProviderMessageID: msgID}, nil
}

func sanitizeSMTPHeader(value string) string {
	cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(value))
	return cleaned
}

func newSMTPMessageID(fromAddress string) string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	domain := "aibos.local"
	if parts := strings.SplitN(fromAddress, "@", 2); len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
		domain = strings.TrimSpace(parts[1])
	}
	return fmt.Sprintf("<%s@%s>", hex.EncodeToString(buf[:]), domain)
}

func buildSMTPRawMessage(from, to, subject, msgID, textBody, htmlBody string) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("From: " + from + "\r\n")
	buf.WriteString("To: " + to + "\r\n")
	buf.WriteString("Subject: " + subject + "\r\n")
	buf.WriteString("Message-ID: " + msgID + "\r\n")
	buf.WriteString("MIME-Version: 1.0\r\n")

	if strings.TrimSpace(htmlBody) == "" {
		buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n\r\n")
		buf.WriteString(textBody)
		return buf.Bytes(), nil
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	boundary := "aibos-alt-" + hex.EncodeToString(rnd[:])
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n\r\n")
	buf.WriteString(textBody + "\r\n")
	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString("Content-Type: text/html; charset=UTF-8\r\n\r\n")
	buf.WriteString(htmlBody + "\r\n")
	buf.WriteString("--" + boundary + "--\r\n")
	return buf.Bytes(), nil
}

type WhatsAppCloudSender struct {
	baseURL       string
	phoneNumberID string
	accessToken   string
	client        *http.Client
}

func NewWhatsAppCloudSender(baseURL, phoneNumberID, accessToken string, client *http.Client) *WhatsAppCloudSender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &WhatsAppCloudSender{
		baseURL:       strings.TrimRight(baseURL, "/"),
		phoneNumberID: phoneNumberID,
		accessToken:   accessToken,
		client:        client,
	}
}

func (s *WhatsAppCloudSender) SendWhatsApp(ctx context.Context, msg WhatsAppMessage) (SendResult, error) {
	lang := msg.LanguageCode
	if lang == "" {
		lang = "en"
	}
	templateName := msg.TemplateName
	if templateName == "" {
		templateName = "payment_reminder_v1"
	}

	params := make([]map[string]string, 0, len(msg.BodyParams))
	for _, p := range msg.BodyParams {
		params = append(params, map[string]string{"type": "text", "text": p})
	}
	templateObj := map[string]any{
		"name":     templateName,
		"language": map[string]string{"code": lang},
	}
	if len(params) > 0 {
		templateObj["components"] = []map[string]any{
			{
				"type":       "body",
				"parameters": params,
			},
		}
	}
	payload := map[string]any{
		"messaging_product": "whatsapp",
		"to":                normalizeWhatsAppRecipient(msg.To),
		"type":              "template",
		"template":          templateObj,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "whatsapp_cloud", Permanent: true, Message: "marshal request", Err: err}
	}

	endpoint := fmt.Sprintf("%s/%s/messages", s.baseURL, s.phoneNumberID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "whatsapp_cloud", Permanent: true, Message: "build request", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+s.accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "whatsapp_cloud", Permanent: false, Message: "request failed", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(respBytes, &parsed)
		msgID := ""
		if len(parsed.Messages) > 0 {
			msgID = parsed.Messages[0].ID
		}
		return SendResult{Provider: "whatsapp_cloud", ProviderMessageID: msgID}, nil
	}

	permanent := resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests
	return SendResult{}, &ProviderError{
		Provider:  "whatsapp_cloud",
		Status:    resp.StatusCode,
		Message:   fmt.Sprintf("HTTP %d", resp.StatusCode),
		Permanent: permanent,
	}
}

func normalizeWhatsAppRecipient(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// HTTPSMSSender dispatches SMS messages over a configurable JSON HTTP webhook/gateway.
type HTTPSMSSender struct {
	endpoint string
	apiKey   string
	from     string
	client   *http.Client
}

// NewHTTPSMSSender constructs a generic HTTP SMS gateway client.
func NewHTTPSMSSender(endpoint, apiKey, from string, client *http.Client) *HTTPSMSSender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &HTTPSMSSender{
		endpoint: strings.TrimSpace(endpoint),
		apiKey:   strings.TrimSpace(apiKey),
		from:     strings.TrimSpace(from),
		client:   client,
	}
}

func (s *HTTPSMSSender) SendSMS(ctx context.Context, msg SMSMessage) (SendResult, error) {
	to := strings.TrimSpace(msg.To)
	if to == "" {
		return SendResult{}, &ProviderError{Provider: "http_sms", Permanent: true, Message: "recipient phone is required"}
	}
	textBody := strings.TrimSpace(msg.Body)
	if textBody == "" {
		return SendResult{}, &ProviderError{Provider: "http_sms", Permanent: true, Message: "message body is required"}
	}

	payload := map[string]any{
		"to":   to,
		"body": textBody,
	}
	from := strings.TrimSpace(msg.From)
	if from == "" {
		from = s.from
	}
	if from != "" {
		payload["from"] = from
	}
	if msg.IdempotencyKey != "" {
		payload["idempotencyKey"] = msg.IdempotencyKey
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "http_sms", Permanent: true, Message: "marshal request", Err: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "http_sms", Permanent: true, Message: "build request", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	if msg.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", msg.IdempotencyKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return SendResult{}, &ProviderError{Provider: "http_sms", Permanent: false, Message: "request failed", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed struct {
			ID          string `json:"id"`
			MessageID   string `json:"messageId"`
			MessageIDSn string `json:"message_id"`
			SID         string `json:"sid"`
		}
		_ = json.Unmarshal(respBytes, &parsed)
		msgID := parsed.ID
		if msgID == "" {
			msgID = parsed.MessageID
		}
		if msgID == "" {
			msgID = parsed.MessageIDSn
		}
		if msgID == "" {
			msgID = parsed.SID
		}
		return SendResult{Provider: "http_sms", ProviderMessageID: msgID}, nil
	}

	permanent := resp.StatusCode >= 400 &&
		resp.StatusCode < 500 &&
		resp.StatusCode != http.StatusTooManyRequests &&
		resp.StatusCode != http.StatusRequestTimeout
	return SendResult{}, &ProviderError{
		Provider:  "http_sms",
		Status:    resp.StatusCode,
		Message:   fmt.Sprintf("HTTP %d", resp.StatusCode),
		Permanent: permanent,
	}
}
