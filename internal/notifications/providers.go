package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

func NewProviderBundle(cfg config.NotificationConfig, isLocalOrTest bool) ProviderBundle {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}

	var emailSender EmailSender
	if strings.TrimSpace(cfg.ResendAPIKey) != "" {
		emailSender = NewResendEmailSender(cfg.ResendBaseURL, cfg.ResendAPIKey, cfg.EmailFrom, httpClient)
	} else if isLocalOrTest {
		emailSender = LocalNoopSender{}
	} else {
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
		resp.StatusCode == http.StatusUnprocessableEntity ||
		resp.StatusCode == http.StatusForbidden
	return SendResult{}, &ProviderError{
		Provider:  "resend",
		Status:    resp.StatusCode,
		Message:   fmt.Sprintf("HTTP %d", resp.StatusCode),
		Permanent: permanent,
	}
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
