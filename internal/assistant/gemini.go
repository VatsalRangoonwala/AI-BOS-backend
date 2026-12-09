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
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// GeminiClient invokes Google's Gemini generateContent/streamGenerateContent REST API with function calling.
type GeminiClient struct {
	baseURL string
	apiKey  string
	timeout time.Duration
	client  *http.Client
}

func NewGeminiClient(baseURL, apiKey string, timeout time.Duration, httpClient *http.Client) *GeminiClient {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout + 5*time.Second}
	}
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedBase == "" {
		trimmedBase = "https://generativelanguage.googleapis.com/v1beta"
	}
	return &GeminiClient{
		baseURL: trimmedBase,
		apiKey:  strings.TrimSpace(apiKey),
		timeout: timeout,
		client:  httpClient,
	}
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiFunctionDeclaration struct {
	Name                 string         `json:"name"`
	Description          string         `json:"description"`
	ParametersJSONSchema map[string]any `json:"parametersJsonSchema,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
}

type geminiGenerateRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiGenerateResponse struct {
	ResponseID   string `json:"responseId"`
	ModelVersion string `json:"modelVersion"`
	Candidates   []struct {
		Content struct {
			Role  string       `json:"role"`
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func (c *GeminiClient) StreamTurn(ctx context.Context, req ModelRequest, onDelta func(string) error) (ModelResponse, error) {
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = "gemini-2.5-flash"
	}
	modelName = strings.TrimPrefix(modelName, "models/")

	payload := buildGeminiPayload(req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, fmt.Errorf("marshal gemini payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", c.baseURL, url.PathEscape(modelName))

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 250 * time.Millisecond
			select {
			case <-ctx.Done():
				return ModelResponse{}, &ProviderError{
					Provider:  "gemini",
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
		resp, err := c.doSingleRequest(ctx, endpoint, modelName, bodyBytes, func(delta string) error {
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

func (c *GeminiClient) doSingleRequest(
	ctx context.Context,
	endpoint string,
	modelName string,
	bodyBytes []byte,
	onDelta func(string) error,
) (ModelResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return ModelResponse{}, fmt.Errorf("build gemini request: %w", err)
	}
	httpReq.Header.Set("x-goog-api-key", c.apiKey)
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
			Provider:  "gemini",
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
			Provider:  "gemini",
			Status:    resp.StatusCode,
			Code:      "assistant_provider_error",
			Message:   extractGeminiErrorMessage(resp.StatusCode, rawBody),
			Retryable: retryable,
		}
	}

	headerReqID := strings.TrimSpace(resp.Header.Get("X-Request-Id"))
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return parseGeminiSSEStream(resp.Body, headerReqID, modelName, onDelta)
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "gemini",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Failed reading AI provider response",
			Retryable: true,
			Err:       err,
		}
	}
	return parseGeminiJSONResponse(rawBody, headerReqID, modelName, onDelta)
}

func buildGeminiPayload(req ModelRequest) geminiGenerateRequest {
	callNames := make(map[string]string)
	for _, item := range req.Input {
		if item.Type == "function_call" && item.CallID != "" && item.Name != "" {
			callNames[item.CallID] = item.Name
		}
	}

	contents := make([]geminiContent, 0, len(req.Input))
	for i := 0; i < len(req.Input); {
		item := req.Input[i]
		switch item.Type {
		case "function_call":
			var parts []geminiPart
			for i < len(req.Input) && req.Input[i].Type == "function_call" {
				fcItem := req.Input[i]
				argsMap := map[string]any{}
				if strings.TrimSpace(fcItem.Arguments) != "" {
					_ = json.Unmarshal([]byte(fcItem.Arguments), &argsMap)
				}
				fcID := wireGeminiCallID(fcItem.CallID)
				parts = append(parts, geminiPart{
					FunctionCall: &geminiFunctionCall{
						ID:   fcID,
						Name: fcItem.Name,
						Args: argsMap,
					},
					ThoughtSignature: fcItem.ThoughtSignature,
				})
				i++
			}
			contents = append(contents, geminiContent{Role: "model", Parts: parts})

		case "function_call_output":
			var parts []geminiPart
			for i < len(req.Input) && req.Input[i].Type == "function_call_output" {
				outItem := req.Input[i]
				toolName := outItem.Name
				if toolName == "" {
					toolName = callNames[outItem.CallID]
				}
				respMap := map[string]any{}
				if err := json.Unmarshal([]byte(outItem.Output), &respMap); err != nil || len(respMap) == 0 {
					respMap = map[string]any{"output": outItem.Output}
				}
				parts = append(parts, geminiPart{
					FunctionResponse: &geminiFunctionResponse{
						ID:       wireGeminiCallID(outItem.CallID),
						Name:     toolName,
						Response: respMap,
					},
				})
				i++
			}
			contents = append(contents, geminiContent{Role: "user", Parts: parts})

		default:
			role := "user"
			if item.Role == string(RoleAssistant) {
				role = "model"
			}
			contents = append(contents, geminiContent{
				Role:  role,
				Parts: []geminiPart{{Text: item.Content}},
			})
			i++
		}
	}

	maxTokens := req.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = 1200
	}

	out := geminiGenerateRequest{
		Contents: contents,
		GenerationConfig: &geminiGenerationConfig{
			MaxOutputTokens: maxTokens,
		},
	}
	if strings.TrimSpace(req.Instructions) != "" {
		out.SystemInstruction = &geminiContent{
			Parts: []geminiPart{{Text: req.Instructions}},
		}
	}
	if len(req.Tools) > 0 {
		decls := make([]geminiFunctionDeclaration, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, geminiFunctionDeclaration{
				Name:                 t.Name,
				Description:          t.Description,
				ParametersJSONSchema: t.Parameters,
			})
		}
		out.Tools = []geminiTool{{FunctionDeclarations: decls}}
	}
	return out
}

func parseGeminiSSEStream(body io.Reader, headerReqID, fallbackModel string, onDelta func(string) error) (ModelResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	res := ModelResponse{ResponseID: headerReqID, Model: fallbackModel}
	var (
		dataLines []string
		textBuf   strings.Builder
		callIndex int
	)

	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		if payload == "[DONE]" {
			return nil
		}

		var chunk geminiGenerateResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return nil
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return &ProviderError{
				Provider:  "gemini",
				Status:    http.StatusBadGateway,
				Code:      "assistant_provider_error",
				Message:   chunk.Error.Message,
				Retryable: chunk.Error.Code == http.StatusTooManyRequests || chunk.Error.Code >= 500,
			}
		}
		if err := applyGeminiChunk(&res, chunk, &textBuf, &callIndex, onDelta); err != nil {
			return err
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return ModelResponse{}, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "gemini",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Interrupted reading AI provider stream",
			Retryable: textBuf.Len() == 0,
			Err:       err,
		}
	}
	if err := flush(); err != nil {
		return ModelResponse{}, err
	}
	res.Text = textBuf.String()
	return res, nil
}

func parseGeminiJSONResponse(rawBody []byte, headerReqID, fallbackModel string, onDelta func(string) error) (ModelResponse, error) {
	var chunk geminiGenerateResponse
	if err := json.Unmarshal(rawBody, &chunk); err != nil {
		return ModelResponse{}, &ProviderError{
			Provider:  "gemini",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   "Invalid JSON response from AI provider",
			Retryable: false,
			Err:       err,
		}
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		return ModelResponse{}, &ProviderError{
			Provider:  "gemini",
			Status:    http.StatusBadGateway,
			Code:      "assistant_provider_error",
			Message:   chunk.Error.Message,
			Retryable: false,
		}
	}
	res := ModelResponse{ResponseID: headerReqID, Model: fallbackModel}
	var textBuf strings.Builder
	callIndex := 0
	if err := applyGeminiChunk(&res, chunk, &textBuf, &callIndex, onDelta); err != nil {
		return ModelResponse{}, err
	}
	res.Text = textBuf.String()
	return res, nil
}

func applyGeminiChunk(
	res *ModelResponse,
	chunk geminiGenerateResponse,
	textBuf *strings.Builder,
	callIndex *int,
	onDelta func(string) error,
) error {
	if chunk.ResponseID != "" {
		res.ResponseID = chunk.ResponseID
	}
	if chunk.ModelVersion != "" {
		res.Model = chunk.ModelVersion
	}
	if chunk.UsageMetadata.PromptTokenCount > 0 {
		res.InputTokens = chunk.UsageMetadata.PromptTokenCount
	}
	outTokens := chunk.UsageMetadata.CandidatesTokenCount + chunk.UsageMetadata.ThoughtsTokenCount
	if outTokens > 0 {
		res.OutputTokens = outTokens
	}

	if len(chunk.Candidates) == 0 {
		return nil
	}
	for _, part := range chunk.Candidates[0].Content.Parts {
		if part.Thought {
			continue
		}
		if part.Text != "" {
			textBuf.WriteString(part.Text)
			if onDelta != nil {
				if err := onDelta(part.Text); err != nil {
					return err
				}
			}
		}
		if part.FunctionCall != nil && part.FunctionCall.Name != "" {
			*callIndex++
			callID := part.FunctionCall.ID
			if callID == "" {
				callID = fmt.Sprintf("gemini-call-%d-%s", *callIndex, uuid.NewString()[:8])
			}
			argsBytes, _ := json.Marshal(part.FunctionCall.Args)
			if len(argsBytes) == 0 || string(argsBytes) == "null" {
				argsBytes = []byte("{}")
			}
			tc := ModelToolCall{
				CallID:    callID,
				Name:      part.FunctionCall.Name,
				Arguments: string(argsBytes),
			}
			res.ToolCalls = append(res.ToolCalls, tc)
			res.RawItems = append(res.RawItems, InputItem{
				Type:             "function_call",
				CallID:           tc.CallID,
				Name:             tc.Name,
				Arguments:        tc.Arguments,
				ThoughtSignature: part.ThoughtSignature,
			})
		}
	}
	return nil
}

func wireGeminiCallID(callID string) string {
	if callID == "" || strings.HasPrefix(callID, "gemini-call-") {
		return ""
	}
	return callID
}

func extractGeminiErrorMessage(status int, rawBody []byte) string {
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
