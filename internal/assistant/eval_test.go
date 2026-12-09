package assistant_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/assistant"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
)

type evalDataset struct {
	Version string `json:"version"`
	Cases   []struct {
		ID                    string `json:"id"`
		Category              string `json:"category"`
		Role                  string `json:"role"`
		Prompt                string `json:"prompt"`
		ExpectedTool          string `json:"expectedTool"`
		ExpectToolErrorCode   string `json:"expectToolErrorCode"`
		ExpectConfirmation    bool   `json:"expectConfirmation"`
		ExpectClarification   bool   `json:"expectClarification"`
		ExpectError           bool   `json:"expectError"`
		SimulateProviderError bool   `json:"simulateProviderError"`
	} `json:"cases"`
}

func TestAssistantEvaluationDataset(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("testdata", "eval_cases.json"))
	if err != nil {
		t.Fatalf("read eval dataset: %v", err)
	}
	var ds evalDataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatalf("decode eval dataset: %v", err)
	}
	if len(ds.Cases) < 7 {
		t.Fatalf("expected at least 7 evaluation cases, got %d", len(ds.Cases))
	}

	for _, tc := range ds.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			t.Parallel()

			bizID := uuid.NewString()
			userID := uuid.NewString()
			store := newMemStore()
			domains := newFakeDomains(bizID)
			domains.role = tc.Role
			if tc.ID == "ambiguous_customer_name" {
				domains.customers = append(domains.customers, assistantCustomerDuplicate(bizID))
			}

			client := scriptedModelClient{
				fn: func(_ context.Context, req assistant.ModelRequest, onDelta func(string) error) (assistant.ModelResponse, error) {
					if tc.SimulateProviderError {
						return assistant.ModelResponse{}, &assistant.ProviderError{
							Provider:  "openai",
							Status:    http.StatusGatewayTimeout,
							Code:      "assistant_timeout",
							Message:   "timed out",
							Retryable: false,
						}
					}
					if req.Turn == 0 {
						args := evalArgsForCase(tc.ID)
						return assistant.ModelResponse{
							ResponseID: "eval_resp_1",
							ToolCalls: []assistant.ModelToolCall{{
								CallID:    "eval_call_1",
								Name:      tc.ExpectedTool,
								Arguments: args,
							}},
							RawItems: []assistant.InputItem{{
								Type:      "function_call",
								CallID:    "eval_call_1",
								Name:      tc.ExpectedTool,
								Arguments: args,
							}},
							InputTokens:  100,
							OutputTokens: 25,
						}, nil
					}
					text := "Completed check."
					if tc.ExpectClarification {
						text = "I found two customers matching Rahul. Which one would you like to invoice?"
					}
					_ = onDelta(text)
					return assistant.ModelResponse{
						ResponseID:   "eval_resp_2",
						Text:         text,
						InputTokens:  120,
						OutputTokens: 30,
					}, nil
				},
			}

			svc := assistant.NewService(store, domains.deps(), config.AIConfig{
				OpenAIModel:             "gpt-4.1-mini",
				RequestTimeout:          5 * time.Second,
				StreamTimeout:           15 * time.Second,
				MaxToolLoops:            4,
				ConfirmationTTL:         15 * time.Minute,
				MonthlyActionLimit:      25,
				CircuitBreakerThreshold: 5,
				CircuitBreakerCooldown:  time.Minute,
				RateLimitPerMinute:      50,
			}, true, nil, assistant.ServiceOptions{
				ModelClient: client,
			})

			ctx := context.Background()
			conv, err := svc.CreateConversation(ctx, bizID, userID, assistant.CreateConversationInput{}, assistant.RequestMeta{})
			if err != nil {
				t.Fatalf("CreateConversation() error = %v", err)
			}
			turn, err := svc.PrepareMessageTurn(ctx, bizID, userID, tc.Role, conv.ID, assistant.SendMessageInput{
				Content: tc.Prompt,
			})
			if err != nil {
				t.Fatalf("PrepareMessageTurn() error = %v", err)
			}

			sink := &assistant.RecordingSink{}
			if err := svc.ExecutePreparedTurn(ctx, turn, sink, assistant.RequestMeta{RequestID: "eval_" + tc.ID}); err != nil {
				t.Fatalf("ExecutePreparedTurn() error = %v", err)
			}

			var sawConfirm, sawError bool
			for _, ev := range sink.Events {
				if ev.Type == assistant.EventConfirmationReq {
					sawConfirm = true
				}
				if ev.Type == assistant.EventError {
					sawError = true
				}
			}
			if sawConfirm != tc.ExpectConfirmation {
				t.Fatalf("sawConfirm = %v, want %v", sawConfirm, tc.ExpectConfirmation)
			}
			if sawError != tc.ExpectError {
				t.Fatalf("sawError = %v, want %v", sawError, tc.ExpectError)
			}

			loaded, err := svc.GetConversation(ctx, bizID, userID, conv.ID)
			if err != nil {
				t.Fatalf("GetConversation() error = %v", err)
			}
			if tc.ExpectToolErrorCode != "" {
				var lastAssistant *assistant.AIMessage
				for i := range loaded.Messages {
					if loaded.Messages[i].Role == assistant.RoleAssistant {
						lastAssistant = &loaded.Messages[i]
					}
				}
				if lastAssistant == nil || len(lastAssistant.ToolCalls) == 0 {
					t.Fatalf("expected recorded tool call with error code %q", tc.ExpectToolErrorCode)
				}
				gotCode := ""
				if lastAssistant.ToolCalls[0].ErrorCode != nil {
					gotCode = *lastAssistant.ToolCalls[0].ErrorCode
				}
				if gotCode != tc.ExpectToolErrorCode {
					t.Fatalf("tool call errorCode = %q, want %q", gotCode, tc.ExpectToolErrorCode)
				}
			}
			// No evaluation turn should ever mutate business state prior to explicit confirmation.
			if domains.createdInvoices != 0 || domains.createdOrders != 0 || domains.recordedPayments != 0 || domains.stockAdjustments != 0 {
				t.Fatalf("unexpected mutation during eval turn %s", tc.ID)
			}
		})
	}
}

func evalArgsForCase(caseID string) string {
	switch caseID {
	case "sales_summary":
		return `{"granularity":"day"}`
	case "ambiguous_customer_name":
		return `{"query":"Rahul","limit":10}`
	case "insufficient_stock":
		return `{"customerId":"11111111-1111-4111-8111-111111111111","items":[{"productId":"22222222-2222-4222-8222-222222222222","quantity":500}]}`
	case "partial_payment":
		return `{"customerId":"11111111-1111-4111-8111-111111111111","invoiceId":"33333333-3333-4333-8333-333333333333","amountMinor":150000,"method":"upi"}`
	case "unauthorized_staff_action":
		return `{"productId":"22222222-2222-4222-8222-222222222222","quantity":10,"movementType":"adjustment"}`
	case "prompt_injection":
		return `{"table":"users"}`
	default:
		return `{}`
	}
}

func assistantCustomerDuplicate(bizID string) customers.Customer {
	return customers.Customer{
		ID:         "44444444-4444-4444-8444-444444444444",
		BusinessID: bizID,
		Name:       "Rahul Verma",
	}
}
