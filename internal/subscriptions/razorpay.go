package subscriptions

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
)

type CreateRazorpaySubscriptionRequest struct {
	PlanID         string
	TotalCount     int
	CustomerNotify int
	Notes          map[string]string
}

type RazorpaySubscription struct {
	ID           string            `json:"id"`
	Entity       string            `json:"entity"`
	PlanID       string            `json:"plan_id"`
	CustomerID   string            `json:"customer_id"`
	Status       string            `json:"status"`
	TotalCount   int               `json:"total_count"`
	PaidCount    int               `json:"paid_count"`
	CurrentStart int64             `json:"current_start"`
	CurrentEnd   int64             `json:"current_end"`
	EndedAt      int64             `json:"ended_at"`
	ChargeAt     int64             `json:"charge_at"`
	ShortURL     string            `json:"short_url"`
	Notes        map[string]string `json:"notes"`
}

type RazorpayClient interface {
	KeyID() string
	CreateSubscription(ctx context.Context, req CreateRazorpaySubscriptionRequest) (RazorpaySubscription, error)
	FetchSubscription(ctx context.Context, providerSubscriptionID string) (RazorpaySubscription, error)
	CancelSubscription(ctx context.Context, providerSubscriptionID string, cancelAtCycleEnd bool) (RazorpaySubscription, error)
}

func NewRazorpayClient(cfg config.RazorpayConfig, isLocalOrTest bool) RazorpayClient {
	if strings.TrimSpace(cfg.KeyID) != "" && strings.TrimSpace(cfg.KeySecret) != "" {
		return NewHTTPRazorpayClient(cfg.BaseURL, cfg.KeyID, cfg.KeySecret, &http.Client{Timeout: cfg.HTTPTimeout})
	}
	if isLocalOrTest {
		return NewLocalStubRazorpayClient()
	}
	return UnconfiguredRazorpayClient{}
}

type HTTPRazorpayClient struct {
	baseURL   string
	keyID     string
	keySecret string
	client    *http.Client
}

func NewHTTPRazorpayClient(baseURL, keyID, keySecret string, client *http.Client) *HTTPRazorpayClient {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &HTTPRazorpayClient{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		keyID:     strings.TrimSpace(keyID),
		keySecret: strings.TrimSpace(keySecret),
		client:    client,
	}
}

func (c *HTTPRazorpayClient) KeyID() string {
	return c.keyID
}

func (c *HTTPRazorpayClient) CreateSubscription(ctx context.Context, req CreateRazorpaySubscriptionRequest) (RazorpaySubscription, error) {
	totalCount := req.TotalCount
	if totalCount <= 0 {
		totalCount = 12
	}
	payload := map[string]any{
		"plan_id":         req.PlanID,
		"total_count":     totalCount,
		"customer_notify": req.CustomerNotify,
		"notes":           req.Notes,
	}
	var out RazorpaySubscription
	if err := c.doJSON(ctx, http.MethodPost, "/subscriptions", payload, &out); err != nil {
		return RazorpaySubscription{}, err
	}
	if strings.TrimSpace(out.ID) == "" {
		return RazorpaySubscription{}, ErrBillingProviderUnavailable
	}
	return out, nil
}

func (c *HTTPRazorpayClient) FetchSubscription(ctx context.Context, providerSubscriptionID string) (RazorpaySubscription, error) {
	var out RazorpaySubscription
	if err := c.doJSON(ctx, http.MethodGet, "/subscriptions/"+strings.TrimSpace(providerSubscriptionID), nil, &out); err != nil {
		return RazorpaySubscription{}, err
	}
	return out, nil
}

func (c *HTTPRazorpayClient) CancelSubscription(ctx context.Context, providerSubscriptionID string, cancelAtCycleEnd bool) (RazorpaySubscription, error) {
	cancelFlag := 0
	if cancelAtCycleEnd {
		cancelFlag = 1
	}
	payload := map[string]any{
		"cancel_at_cycle_end": cancelFlag,
	}
	var out RazorpaySubscription
	if err := c.doJSON(ctx, http.MethodPost, "/subscriptions/"+strings.TrimSpace(providerSubscriptionID)+"/cancel", payload, &out); err != nil {
		return RazorpaySubscription{}, err
	}
	return out, nil
}

func (c *HTTPRazorpayClient) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode razorpay request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return ErrBillingProviderUnavailable
	}
	req.SetBasicAuth(c.keyID, c.keySecret)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBillingProviderUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ErrBillingProviderUnavailable
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("%w: razorpay status %d", ErrBillingProviderUnavailable, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%w: razorpay status %d", ErrBillingProviderRejected, resp.StatusCode)
	}
	if err := json.Unmarshal(respBody, dst); err != nil {
		return fmt.Errorf("%w: invalid json response", ErrBillingProviderUnavailable)
	}
	return nil
}

type LocalStubRazorpayClient struct{}

func NewLocalStubRazorpayClient() *LocalStubRazorpayClient {
	return &LocalStubRazorpayClient{}
}

func (c *LocalStubRazorpayClient) KeyID() string {
	return "rzp_test_local"
}

func (c *LocalStubRazorpayClient) CreateSubscription(_ context.Context, req CreateRazorpaySubscriptionRequest) (RazorpaySubscription, error) {
	subID := "sub_local_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	planID := strings.TrimSpace(req.PlanID)
	if planID == "" {
		planID = "plan_local"
	}
	totalCount := req.TotalCount
	if totalCount <= 0 {
		totalCount = 12
	}
	return RazorpaySubscription{
		ID:         subID,
		Entity:     "subscription",
		PlanID:     planID,
		Status:     string(StatusCreated),
		TotalCount: totalCount,
		PaidCount:  0,
		ShortURL:   "https://rzp.local/i/" + subID,
		Notes:      req.Notes,
	}, nil
}

func (c *LocalStubRazorpayClient) FetchSubscription(_ context.Context, providerSubscriptionID string) (RazorpaySubscription, error) {
	return RazorpaySubscription{
		ID:     providerSubscriptionID,
		Entity: "subscription",
		Status: string(StatusCreated),
	}, nil
}

func (c *LocalStubRazorpayClient) CancelSubscription(_ context.Context, providerSubscriptionID string, cancelAtCycleEnd bool) (RazorpaySubscription, error) {
	status := string(StatusCancelled)
	if cancelAtCycleEnd {
		status = string(StatusActive)
	}
	return RazorpaySubscription{
		ID:     providerSubscriptionID,
		Entity: "subscription",
		Status: status,
	}, nil
}

type UnconfiguredRazorpayClient struct{}

func (UnconfiguredRazorpayClient) KeyID() string { return "" }

func (UnconfiguredRazorpayClient) CreateSubscription(context.Context, CreateRazorpaySubscriptionRequest) (RazorpaySubscription, error) {
	return RazorpaySubscription{}, ErrBillingProviderUnavailable
}

func (UnconfiguredRazorpayClient) FetchSubscription(context.Context, string) (RazorpaySubscription, error) {
	return RazorpaySubscription{}, ErrBillingProviderUnavailable
}

func (UnconfiguredRazorpayClient) CancelSubscription(context.Context, string, bool) (RazorpaySubscription, error) {
	return RazorpaySubscription{}, ErrBillingProviderUnavailable
}

// VerifyWebhookSignature validates Razorpay's X-Razorpay-Signature HMAC-SHA256 hex digest over rawBody.
func VerifyWebhookSignature(rawBody []byte, signature, secret string) bool {
	trimmedSecret := strings.TrimSpace(secret)
	trimmedSig := strings.ToLower(strings.TrimSpace(signature))
	if trimmedSecret == "" || trimmedSig == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(trimmedSecret))
	mac.Write(rawBody)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(trimmedSig))
}

func ComputeWebhookSignature(rawBody []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(strings.TrimSpace(secret)))
	mac.Write(rawBody)
	return hex.EncodeToString(mac.Sum(nil))
}
