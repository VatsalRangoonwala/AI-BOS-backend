package assistant

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
)

type InputItem struct {
	Type             string `json:"type,omitempty"`
	Role             string `json:"role,omitempty"`
	Content          string `json:"content,omitempty"`
	CallID           string `json:"call_id,omitempty"`
	Name             string `json:"name,omitempty"`
	Arguments        string `json:"arguments,omitempty"`
	Output           string `json:"output,omitempty"`
	ThoughtSignature string `json:"-"`
}

type ModelToolCall struct {
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ModelRequest struct {
	Model           string
	Instructions    string
	Input           []InputItem
	Tools           []ToolDefinition
	MaxOutputTokens int
	Turn            int
}

type ModelResponse struct {
	ResponseID   string
	Model        string
	Text         string
	ToolCalls    []ModelToolCall
	InputTokens  int
	OutputTokens int
	RawItems     []InputItem
}

type ProviderError struct {
	Provider  string
	Status    int
	Code      string
	Message   string
	Retryable bool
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

// ModelClient abstracts AI provider calls (Gemini, OpenAI Responses, or local deterministic stub).
type ModelClient interface {
	StreamTurn(ctx context.Context, req ModelRequest, onDelta func(string) error) (ModelResponse, error)
}

func NewModelClient(cfg config.AIConfig, isLocalOrTest bool) ModelClient {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		if strings.TrimSpace(cfg.GeminiAPIKey) == "" && strings.TrimSpace(cfg.OpenAIAPIKey) != "" {
			provider = "openai"
		} else {
			provider = "gemini"
		}
	}

	switch provider {
	case "openai":
		if strings.TrimSpace(cfg.OpenAIAPIKey) != "" {
			return NewOpenAIResponsesClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, cfg.RequestTimeout, nil)
		}
	default:
		provider = "gemini"
		if strings.TrimSpace(cfg.GeminiAPIKey) != "" {
			return NewGeminiClient(cfg.GeminiBaseURL, cfg.GeminiAPIKey, cfg.RequestTimeout, nil)
		}
	}

	if isLocalOrTest {
		return LocalAssistantProvider{}
	}
	return UnconfiguredModelClient{Provider: provider}
}

type UnconfiguredModelClient struct {
	Provider string
}

func (c UnconfiguredModelClient) StreamTurn(_ context.Context, _ ModelRequest, _ func(string) error) (ModelResponse, error) {
	prov := c.Provider
	if prov == "" {
		prov = "gemini"
	}
	msg := "Gemini API key is not configured"
	if prov == "openai" {
		msg = "OpenAI API key is not configured"
	}
	return ModelResponse{}, &ProviderError{
		Provider:  prov,
		Status:    http.StatusServiceUnavailable,
		Code:      "assistant_provider_unconfigured",
		Message:   msg,
		Retryable: false,
	}
}

// OpenAIResponsesClient invokes the OpenAI Responses API using function-calling tools and SSE streaming.
type OpenAIResponsesClient struct {
	baseURL string
	apiKey  string
	timeout time.Duration
	client  *http.Client
}

func NewOpenAIResponsesClient(baseURL, apiKey string, timeout time.Duration, httpClient *http.Client) *OpenAIResponsesClient {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout + 5*time.Second}
	}
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedBase == "" {
		trimmedBase = "https://api.openai.com/v1"
	}
	return &OpenAIResponsesClient{
		baseURL: trimmedBase,
		apiKey:  strings.TrimSpace(apiKey),
		timeout: timeout,
		client:  httpClient,
	}
}

type openAIResponseTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Strict      bool           `json:"strict"`
}

type openAIResponsesPayload struct {
	Model             string               `json:"model"`
	Instructions      string               `json:"instructions,omitempty"`
	Input             []InputItem          `json:"input"`
	Tools             []openAIResponseTool `json:"tools,omitempty"`
	ToolChoice        string               `json:"tool_choice,omitempty"`
	ParallelToolCalls bool                 `json:"parallel_tool_calls,omitempty"`
	MaxOutputTokens   int                  `json:"max_output_tokens,omitempty"`
	Stream            bool                 `json:"stream"`
	Store             bool                 `json:"store"`
}

func (c *OpenAIResponsesClient) StreamTurn(ctx context.Context, req ModelRequest, onDelta func(string) error) (ModelResponse, error) {
	tools := make([]openAIResponseTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, openAIResponseTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.Parameters,
			Strict:      false,
		})
	}

	toolChoice := ""
	if len(tools) > 0 {
		toolChoice = "auto"
	}
	maxTokens := req.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = 1200
	}

	payload := openAIResponsesPayload{
		Model:             req.Model,
		Instructions:      req.Instructions,
		Input:             req.Input,
		Tools:             tools,
		ToolChoice:        toolChoice,
		ParallelToolCalls: len(tools) > 0,
		MaxOutputTokens:   maxTokens,
		Stream:            true,
		Store:             false,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, fmt.Errorf("marshal openai responses payload: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 250 * time.Millisecond
			select {
			case <-ctx.Done():
				return ModelResponse{}, &ProviderError{
					Provider:  "openai",
					Status:    http.StatusGatewayTimeout,
					Code:      "assistant_timeout",
					Message:   "Assistant request timed out",
					Retryable: true,
					Err:       ctx.Err(),
				}
			case <-time.After(backoff):
			}
		}

		emittedDelta := false
		resp, err := c.doSingleRequest(ctx, bodyBytes, func(delta string) error {
			emittedDelta = true
			if onDelta != nil {
				return onDelta(delta)
			}
			return nil
		})
		if err == nil {
			return resp, nil
		}
		lastErr = err
		var pErr *ProviderError
		if emittedDelta || !errors.As(err, &pErr) || !pErr.Retryable {
			return ModelResponse{}, err
		}
	}
	return ModelResponse{}, lastErr
}

func (c *OpenAIResponsesClient) doSingleRequest(ctx context.Context, bodyBytes []byte, onDelta func(string) error) (ModelResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/responses", bytes.NewReader(bodyBytes))
	if err != nil {
		return ModelResponse{}, fmt.Errorf("build openai request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		retryable := true
		code := "assistant_provider_error"
		msg := "Failed to reach AI provider"
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			code = "assistant_timeout"
			msg = "AI provider request timed out"
		} else if errors.Is(err, context.Canceled) {
			retryable = false
			code = "request_cancelled"
			msg = "Assistant request was cancelled"
		}
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    http.StatusServiceUnavailable,
			Code:      code,
			Message:   msg,
			Retryable: retryable,
			Err:       err,
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    resp.StatusCode,
			Code:      "assistant_provider_error",
			Message:   extractOpenAIErrorMessage(resp.StatusCode, rawBody),
			Retryable: retryable,
		}
	}

	reqID := strings.TrimSpace(resp.Header.Get("X-Request-Id"))
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return parseOpenAISSEStream(resp.Body, reqID, onDelta)
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Failed reading AI provider response",
			Retryable: true,
			Err:       err,
		}
	}
	return parseOpenAIJSONResponse(rawBody, reqID, onDelta)
}

type openAIResponseObject struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	Status     string `json:"status"`
	OutputText string `json:"output_text"`
	Output     []struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Role      string `json:"role"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseOpenAISSEStream(body io.Reader, headerReqID string, onDelta func(string) error) (ModelResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var (
		eventName string
		dataLines []string
		res       = ModelResponse{ResponseID: headerReqID}
		textBuf   strings.Builder
		callsByID = make(map[string]ModelToolCall)
		callOrder []string
	)

	flushEvent := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		if payload == "[DONE]" {
			eventName = ""
			return nil
		}

		var envelope struct {
			Type     string                `json:"type"`
			Delta    string                `json:"delta"`
			ItemID   string                `json:"item_id"`
			CallID   string                `json:"call_id"`
			Name     string                `json:"name"`
			Response *openAIResponseObject `json:"response"`
			Item     *struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
			Code    string `json:"code"`
		}
		if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
			eventName = ""
			return nil
		}
		evType := envelope.Type
		if evType == "" {
			evType = eventName
		}
		eventName = ""

		switch evType {
		case "response.created":
			if envelope.Response != nil {
				if envelope.Response.ID != "" {
					res.ResponseID = envelope.Response.ID
				}
				if envelope.Response.Model != "" {
					res.Model = envelope.Response.Model
				}
			}
		case "response.output_text.delta":
			if envelope.Delta != "" {
				textBuf.WriteString(envelope.Delta)
				if onDelta != nil {
					if err := onDelta(envelope.Delta); err != nil {
						return err
					}
				}
			}
		case "response.output_item.done":
			if envelope.Item != nil && envelope.Item.Type == "function_call" {
				callID := envelope.Item.CallID
				if callID == "" {
					callID = envelope.Item.ID
				}
				if callID != "" {
					if _, exists := callsByID[callID]; !exists {
						callOrder = append(callOrder, callID)
					}
					callsByID[callID] = ModelToolCall{
						CallID:    callID,
						Name:      envelope.Item.Name,
						Arguments: envelope.Item.Arguments,
					}
				}
			}
		case "response.completed":
			if envelope.Response != nil {
				applyCompletedObject(&res, *envelope.Response, &textBuf, callsByID, &callOrder, onDelta)
			}
		case "response.failed", "error":
			msg := envelope.Message
			code := envelope.Code
			if envelope.Error != nil {
				if envelope.Error.Message != "" {
					msg = envelope.Error.Message
				}
				if envelope.Error.Code != "" {
					code = envelope.Error.Code
				}
			}
			if envelope.Response != nil && envelope.Response.Error != nil {
				if envelope.Response.Error.Message != "" {
					msg = envelope.Response.Error.Message
				}
				if envelope.Response.Error.Code != "" {
					code = envelope.Response.Error.Code
				}
			}
			if msg == "" {
				msg = "AI provider reported a stream error"
			}
			if code == "" {
				code = "assistant_provider_error"
			}
			return &ProviderError{
				Provider:  "openai",
				Status:    http.StatusBadGateway,
				Code:      code,
				Message:   msg,
				Retryable: true,
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flushEvent(); err != nil {
				return ModelResponse{}, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Interrupted reading AI provider stream",
			Retryable: textBuf.Len() == 0,
			Err:       err,
		}
	}
	if err := flushEvent(); err != nil {
		return ModelResponse{}, err
	}

	res.Text = textBuf.String()
	for _, callID := range callOrder {
		tc := callsByID[callID]
		res.ToolCalls = append(res.ToolCalls, tc)
		res.RawItems = append(res.RawItems, InputItem{
			Type:      "function_call",
			CallID:    tc.CallID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		})
	}
	return res, nil
}

func parseOpenAIJSONResponse(rawBody []byte, headerReqID string, onDelta func(string) error) (ModelResponse, error) {
	var obj openAIResponseObject
	if err := json.Unmarshal(rawBody, &obj); err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Invalid JSON response from AI provider",
			Retryable: false,
			Err:       err,
		}
	}
	if obj.Error != nil && obj.Error.Message != "" {
		return ModelResponse{}, &ProviderError{
			Provider:  "openai",
			Status:    http.StatusBadGateway,
			Code:      obj.Error.Code,
			Message:   obj.Error.Message,
			Retryable: false,
		}
	}

	res := ModelResponse{ResponseID: headerReqID}
	var textBuf strings.Builder
	callsByID := make(map[string]ModelToolCall)
	var callOrder []string
	applyCompletedObject(&res, obj, &textBuf, callsByID, &callOrder, onDelta)

	res.Text = textBuf.String()
	for _, callID := range callOrder {
		tc := callsByID[callID]
		res.ToolCalls = append(res.ToolCalls, tc)
		res.RawItems = append(res.RawItems, InputItem{
			Type:      "function_call",
			CallID:    tc.CallID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		})
	}
	return res, nil
}

func applyCompletedObject(
	res *ModelResponse,
	obj openAIResponseObject,
	textBuf *strings.Builder,
	callsByID map[string]ModelToolCall,
	callOrder *[]string,
	onDelta func(string) error,
) {
	if obj.ID != "" {
		res.ResponseID = obj.ID
	}
	if obj.Model != "" {
		res.Model = obj.Model
	}
	res.InputTokens = obj.Usage.InputTokens
	res.OutputTokens = obj.Usage.OutputTokens

	var collected strings.Builder
	for _, out := range obj.Output {
		switch out.Type {
		case "message":
			for _, part := range out.Content {
				if (part.Type == "output_text" || part.Type == "text") && part.Text != "" {
					collected.WriteString(part.Text)
				}
			}
		case "function_call":
			callID := out.CallID
			if callID == "" {
				callID = out.ID
			}
			if callID != "" {
				if _, exists := callsByID[callID]; !exists {
					*callOrder = append(*callOrder, callID)
				}
				callsByID[callID] = ModelToolCall{
					CallID:    callID,
					Name:      out.Name,
					Arguments: out.Arguments,
				}
			}
		}
	}
	if collected.Len() == 0 && obj.OutputText != "" {
		collected.WriteString(obj.OutputText)
	}
	if textBuf.Len() == 0 && collected.Len() > 0 {
		fullText := collected.String()
		textBuf.WriteString(fullText)
		if onDelta != nil {
			_ = onDelta(fullText)
		}
	}
}

func extractOpenAIErrorMessage(status int, rawBody []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(rawBody, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return fmt.Sprintf("AI provider returned HTTP %d", status)
}

// LocalAssistantProvider provides deterministic local tool-calling behavior when OPENAI_API_KEY is unset in local/test.
type LocalAssistantProvider struct{}

func (LocalAssistantProvider) StreamTurn(_ context.Context, req ModelRequest, onDelta func(string) error) (ModelResponse, error) {
	lastUser := ""
	var toolOutputs []InputItem
	for i := len(req.Input) - 1; i >= 0; i-- {
		if req.Input[i].Type == "function_call_output" {
			toolOutputs = append([]InputItem{req.Input[i]}, toolOutputs...)
			continue
		}
		if req.Input[i].Role == string(RoleUser) {
			lastUser = req.Input[i].Content
			break
		}
	}

	if len(toolOutputs) > 0 {
		text := summarizeLocalToolOutputs(toolOutputs)
		if onDelta != nil {
			for _, chunk := range splitWordsForDelta(text) {
				if err := onDelta(chunk); err != nil {
					return ModelResponse{}, err
				}
			}
		}
		return ModelResponse{
			ResponseID:   "local-resp-" + uuid.NewString(),
			Model:        req.Model,
			Text:         text,
			InputTokens:  180,
			OutputTokens: 70,
		}, nil
	}

	lower := strings.ToLower(strings.TrimSpace(lastUser))
	if isLocalGreeting(lower) {
		text := "Hello! I am your AI-BOS business assistant. Ask me about unpaid dues, low stock, sales summaries, recent orders, or preparing invoices and payment reminders."
		if onDelta != nil {
			for _, chunk := range splitWordsForDelta(text) {
				if err := onDelta(chunk); err != nil {
					return ModelResponse{}, err
				}
			}
		}
		return ModelResponse{
			ResponseID:   "local-resp-" + uuid.NewString(),
			Model:        req.Model,
			Text:         text,
			InputTokens:  60,
			OutputTokens: 32,
		}, nil
	}
	if len(req.Tools) == 0 {
		text := "Business data access is currently paused for this conversation. Re-enable business data to inspect customers, inventory, orders, invoices, or sales."
		if onDelta != nil {
			_ = onDelta(text)
		}
		return ModelResponse{
			ResponseID:   "local-resp-" + uuid.NewString(),
			Model:        req.Model,
			Text:         text,
			InputTokens:  90,
			OutputTokens: 35,
		}, nil
	}

	var calls []ModelToolCall
	switch {
	case strings.Contains(lower, "low") || strings.Contains(lower, "stock") || strings.Contains(lower, "inventory"):
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolGetInventoryStatus,
			Arguments: `{"lowStockOnly":true,"limit":10}`,
		})
	case strings.Contains(lower, "unpaid") || strings.Contains(lower, "not paid") || strings.Contains(lower, "overdue") || strings.Contains(lower, "due") || strings.Contains(lower, "owes"):
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolGetOutstandingDues,
			Arguments: `{"limit":10}`,
		})
	case strings.Contains(lower, "order"):
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolGetRecentOrders,
			Arguments: `{"limit":10}`,
		})
	case strings.Contains(lower, "customer"):
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolSearchCustomers,
			Arguments: `{"limit":10}`,
		})
	case strings.Contains(lower, "product"):
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolFindProducts,
			Arguments: `{"limit":10}`,
		})
	default:
		calls = append(calls, ModelToolCall{
			CallID:    "local-call-1",
			Name:      ToolGetSalesSummary,
			Arguments: `{"granularity":"day"}`,
		})
	}

	raw := make([]InputItem, 0, len(calls))
	for _, c := range calls {
		raw = append(raw, InputItem{
			Type:      "function_call",
			CallID:    c.CallID,
			Name:      c.Name,
			Arguments: c.Arguments,
		})
	}

	return ModelResponse{
		ResponseID:   "local-resp-" + uuid.NewString(),
		Model:        req.Model,
		ToolCalls:    calls,
		RawItems:     raw,
		InputTokens:  140,
		OutputTokens: 45,
	}, nil
}

func isLocalGreeting(lower string) bool {
	cleaned := strings.Trim(lower, "!?., \t\n")
	switch cleaned {
	case "hi", "hii", "hello", "hey", "good morning", "good afternoon", "good evening", "help":
		return true
	default:
		return false
	}
}

func summarizeLocalToolOutputs(outputs []InputItem) string {
	for _, out := range outputs {
		var parsed map[string]any
		if json.Unmarshal([]byte(out.Output), &parsed) != nil {
			continue
		}
		if summary, ok := parsed["humanSummary"].(string); ok && summary != "" {
			return summary
		}
	}
	return "I checked your business records and updated the workspace view."
}

func splitWordsForDelta(text string) []string {
	parts := strings.Fields(text)
	if len(parts) <= 1 {
		return []string{text}
	}
	chunks := make([]string, 0, len(parts))
	for i, part := range parts {
		if i > 0 {
			chunks = append(chunks, " "+part)
		} else {
			chunks = append(chunks, part)
		}
	}
	return chunks
}
