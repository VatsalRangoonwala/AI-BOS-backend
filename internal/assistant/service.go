package assistant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type Store interface {
	CreateConversation(ctx context.Context, businessID, userID, title, model string, meta RequestMeta) (*AIConversation, error)
	ListConversations(ctx context.Context, businessID, userID string, q ListConversationsQuery) ([]AIConversationSummary, string, error)
	GetConversation(ctx context.Context, businessID, userID, conversationID string) (*AIConversation, error)
	ArchiveConversation(ctx context.Context, businessID, userID, conversationID string, meta RequestMeta) (time.Time, error)
	UpdateMessageFeedback(ctx context.Context, businessID, userID, conversationID, messageID string, feedback *string) (*AIMessage, error)
	EnsureAndGetUsage(ctx context.Context, businessID string, quota PlanQuota, now time.Time) (*AssistantUsage, error)
	ReserveActionSlot(ctx context.Context, businessID string, quota PlanQuota, now time.Time) (*AssistantUsage, error)
	ReleaseReservedActionAndRecordError(ctx context.Context, businessID string, now time.Time)
	RecordTurnTelemetry(ctx context.Context, businessID string, now time.Time, callsCount, inputTokens, outputTokens int, costMicros int64, toolCallsCount, latencyMs int) (*AssistantUsage, error)
	CheckMessageIdempotency(ctx context.Context, businessID, conversationID, key, reqHash string) ([]SSEEvent, bool, error)
	SaveMessageIdempotency(ctx context.Context, businessID, userID, conversationID, key, reqHash string, events []SSEEvent) error
	CreateUserAndPendingAssistantMessages(ctx context.Context, businessID, userID, conversationID, content, model string, idempotencyKey *string, requestID string, updateTitle bool) (AIMessage, AIMessage, error)
	RecordToolCallAndOptionalConfirmation(ctx context.Context, tc PersistedToolCallInput, preview *ToolPreviewData, confirmTTL time.Duration) (*AssistantToolCallSummary, *AssistantConfirmation, error)
	FinalizeAssistantMessage(ctx context.Context, businessID, userID, conversationID string, msg *AIMessage, meta RequestMeta) error
	ClaimConfirmationForExecution(ctx context.Context, businessID, userID, actionID string, idempotencyKey *string) (*AssistantConfirmation, *AssistantActionExecutionResult, error)
	CompleteConfirmationSuccess(ctx context.Context, conf AssistantConfirmation, execRes AssistantActionExecutionResult, idempotencyKey *string, meta RequestMeta) (AssistantActionExecutionResult, error)
	CompleteConfirmationFailure(ctx context.Context, conf AssistantConfirmation, targetStatus ConfirmationStatus, reason string, meta RequestMeta) error
	CancelConfirmation(ctx context.Context, businessID, userID, actionID string, meta RequestMeta) (*AssistantActionExecutionResult, error)
}

type RateLimiter interface {
	Allow(ctx context.Context, key string, maxAttempts int64, window time.Duration) (bool, error)
}

type AnalyticsInvalidator interface {
	InvalidateBusiness(ctx context.Context, businessID string)
}

type ServiceOptions struct {
	Policy               AssistantPolicy
	QuotaResolver        QuotaResolver
	ModelClient          ModelClient
	Registry             *ToolRegistry
	Executor             *ToolExecutor
	RateLimiter          RateLimiter
	CircuitBreaker       *CircuitBreaker
	AnalyticsInvalidator AnalyticsInvalidator
	Logger               *slog.Logger
}

type Service struct {
	repo           Store
	deps           DomainDependencies
	policy         AssistantPolicy
	quotaResolver  QuotaResolver
	modelClient    ModelClient
	registry       *ToolRegistry
	executor       *ToolExecutor
	promptBuilder  PromptBuilder
	rateLimiter    RateLimiter
	circuitBreaker *CircuitBreaker
	invalidator    AnalyticsInvalidator
	logger         *slog.Logger
}

func NewService(repo Store, deps DomainDependencies, cfg config.AIConfig, isLocalOrTest bool, redisClient *redis.Client, opts ...ServiceOptions) *Service {
	policy := NewPolicy(cfg)
	registry := NewToolRegistry()
	var opt ServiceOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.Policy.Model != "" {
		policy = opt.Policy
	}
	if opt.Registry != nil {
		registry = opt.Registry
	}
	quotaResolver := opt.QuotaResolver
	if quotaResolver == nil {
		quotaResolver = NewStaticQuotaResolver(cfg)
	}
	modelClient := opt.ModelClient
	if modelClient == nil {
		modelClient = NewModelClient(cfg, isLocalOrTest)
	}
	executor := opt.Executor
	if executor == nil {
		executor = NewToolExecutor(registry, policy, deps)
	}
	cb := opt.CircuitBreaker
	if cb == nil {
		cb = NewCircuitBreaker(cfg.CircuitBreakerThreshold, cfg.CircuitBreakerCooldown, redisClient)
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		repo:           repo,
		deps:           deps,
		policy:         policy,
		quotaResolver:  quotaResolver,
		modelClient:    modelClient,
		registry:       registry,
		executor:       executor,
		promptBuilder:  NewPromptBuilder(policy.MaxContextMessages),
		rateLimiter:    opt.RateLimiter,
		circuitBreaker: cb,
		invalidator:    opt.AnalyticsInvalidator,
		logger:         logger,
	}
}

func (s *Service) StreamTimeout() time.Duration {
	return s.policy.StreamTimeout
}

func (s *Service) CreateConversation(ctx context.Context, businessID, userID string, input CreateConversationInput, meta RequestMeta) (*AIConversation, error) {
	title := "New conversation"
	if input.Title != nil {
		trimmed := strings.TrimSpace(*input.Title)
		if len([]rune(trimmed)) > 160 {
			return nil, &ValidationError{
				Message:     "Conversation title is too long",
				FieldErrors: map[string]string{"title": "cannot exceed 160 characters"},
			}
		}
		if trimmed != "" {
			title = trimmed
		}
	}
	conv, err := s.repo.CreateConversation(ctx, businessID, userID, title, s.policy.Model, meta)
	if err != nil {
		return nil, err
	}
	quota := s.quotaResolver.ResolveQuota(ctx, businessID)
	usage, err := s.repo.EnsureAndGetUsage(ctx, businessID, quota, time.Now().UTC())
	if err == nil {
		conv.Usage = usage
	}
	return conv, nil
}

func (s *Service) ListConversations(ctx context.Context, businessID, userID string, query ListConversationsQuery) ([]AIConversationSummary, string, error) {
	if query.Limit < 0 || query.Limit > 100 {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListConversations(ctx, businessID, userID, query)
}

func (s *Service) GetConversation(ctx context.Context, businessID, userID, conversationID string) (*AIConversation, error) {
	if uuid.Validate(conversationID) != nil {
		return nil, ErrConversationNotFound
	}
	conv, err := s.repo.GetConversation(ctx, businessID, userID, conversationID)
	if err != nil {
		return nil, err
	}
	quota := s.quotaResolver.ResolveQuota(ctx, businessID)
	usage, err := s.repo.EnsureAndGetUsage(ctx, businessID, quota, time.Now().UTC())
	if err == nil {
		conv.Usage = usage
	}
	return conv, nil
}

func (s *Service) ArchiveConversation(ctx context.Context, businessID, userID, conversationID string, meta RequestMeta) (time.Time, error) {
	if uuid.Validate(conversationID) != nil {
		return time.Time{}, ErrConversationNotFound
	}
	return s.repo.ArchiveConversation(ctx, businessID, userID, conversationID, meta)
}

func (s *Service) UpdateMessageFeedback(ctx context.Context, businessID, userID, conversationID, messageID string, input UpdateMessageFeedbackInput) (*AIMessage, error) {
	if uuid.Validate(conversationID) != nil {
		return nil, ErrConversationNotFound
	}
	if uuid.Validate(messageID) != nil {
		return nil, ErrMessageNotFound
	}
	if input.Feedback != nil {
		trimmed := strings.ToLower(strings.TrimSpace(*input.Feedback))
		if trimmed != "up" && trimmed != "down" {
			return nil, &ValidationError{
				Message:     "Invalid feedback value",
				FieldErrors: map[string]string{"feedback": "must be up, down, or null"},
			}
		}
		input.Feedback = &trimmed
	}
	return s.repo.UpdateMessageFeedback(ctx, businessID, userID, conversationID, messageID, input.Feedback)
}

func (s *Service) GetUsage(ctx context.Context, businessID string) (*AssistantUsage, error) {
	quota := s.quotaResolver.ResolveQuota(ctx, businessID)
	return s.repo.EnsureAndGetUsage(ctx, businessID, quota, time.Now().UTC())
}

// PreparedTurn holds validated pre-stream turn context so HTTP handlers can validate before switching to text/event-stream.
type PreparedTurn struct {
	Conversation        *AIConversation
	ReplayEvents        []SSEEvent
	BusinessName        string
	Currency            string
	Timezone            string
	CallerRole          string
	BusinessDataEnabled bool
	Content             string
	IdempotencyKey      *string
	RequestHash         string
}

func (s *Service) PrepareMessageTurn(
	ctx context.Context,
	businessID string,
	userID string,
	callerRole string,
	conversationID string,
	input SendMessageInput,
) (*PreparedTurn, error) {
	if uuid.Validate(conversationID) != nil {
		return nil, ErrConversationNotFound
	}

	content := strings.TrimSpace(input.Content)
	if content == "" {
		return nil, &ValidationError{
			Message:     "Message content is required",
			FieldErrors: map[string]string{"content": "must not be empty"},
		}
	}
	if len([]rune(content)) > 4000 {
		return nil, &ValidationError{
			Message:     "Message content is too long",
			FieldErrors: map[string]string{"content": "cannot exceed 4000 characters"},
		}
	}

	idemKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}

	bizDataEnabled := true
	if input.BusinessDataEnabled != nil {
		bizDataEnabled = *input.BusinessDataEnabled
	}

	if s.rateLimiter != nil {
		allowed, _ := s.rateLimiter.Allow(ctx, "assistant:"+businessID+":"+userID, s.policy.RateLimitPerMinute, time.Minute)
		if !allowed {
			return nil, ErrRateLimited
		}
	}

	conv, err := s.repo.GetConversation(ctx, businessID, userID, conversationID)
	if err != nil {
		return nil, err
	}

	reqHash := hashValues(businessID, userID, conversationID, content, fmt.Sprintf("%t", bizDataEnabled))
	if idemKey != nil {
		replay, found, err := s.repo.CheckMessageIdempotency(ctx, businessID, conversationID, *idemKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return &PreparedTurn{
				Conversation:        conv,
				ReplayEvents:        replay,
				BusinessDataEnabled: bizDataEnabled,
				Content:             content,
				IdempotencyKey:      idemKey,
				RequestHash:         reqHash,
			}, nil
		}
	}

	if s.circuitBreaker != nil && s.circuitBreaker.IsOpen(ctx) {
		return nil, ErrProviderUnavailable
	}

	biz, verifiedRole, err := s.deps.Businesses.GetBusiness(ctx, businessID, userID)
	if err != nil {
		return nil, err
	}

	quota := s.quotaResolver.ResolveQuota(ctx, businessID)
	if _, err := s.repo.ReserveActionSlot(ctx, businessID, quota, time.Now().UTC()); err != nil {
		return nil, err
	}

	return &PreparedTurn{
		Conversation:        conv,
		BusinessName:        biz.Name,
		Currency:            biz.Currency,
		Timezone:            biz.Timezone,
		CallerRole:          verifiedRole,
		BusinessDataEnabled: bizDataEnabled,
		Content:             content,
		IdempotencyKey:      idemKey,
		RequestHash:         reqHash,
	}, nil
}

func (s *Service) ExecutePreparedTurn(
	ctx context.Context,
	turn *PreparedTurn,
	sink StreamSink,
	meta RequestMeta,
) error {
	if len(turn.ReplayEvents) > 0 {
		for _, ev := range turn.ReplayEvents {
			if err := sink.Send(ev); err != nil {
				return err
			}
		}
		return nil
	}

	now := time.Now().UTC()
	conv := turn.Conversation
	updateTitle := len(conv.Messages) == 0 && (conv.Title == "" || conv.Title == "New conversation")
	userMsg, assistantMsg, err := s.repo.CreateUserAndPendingAssistantMessages(
		ctx,
		conv.BusinessID,
		conv.UserID,
		conv.ID,
		turn.Content,
		s.policy.Model,
		turn.IdempotencyKey,
		meta.RequestID,
		updateTitle,
	)
	if err != nil {
		s.repo.ReleaseReservedActionAndRecordError(context.Background(), conv.BusinessID, time.Now().UTC())
		return err
	}

	recorder := &RecordingSink{}
	eventSeq := 0
	emit := func(evType SSEEventType, data map[string]any) {
		eventSeq++
		eventID := fmt.Sprintf("evt:%d", eventSeq)
		if meta.RequestID != "" {
			eventID = fmt.Sprintf("%s:%d", meta.RequestID, eventSeq)
		}
		data["conversationId"] = conv.ID
		data["messageId"] = assistantMsg.ID
		data["requestId"] = meta.RequestID
		data["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
		ev := SSEEvent{ID: eventID, Type: evType, Data: data}
		_ = recorder.Send(ev)
		if sink != nil {
			_ = sink.Send(ev)
		}
	}

	emit(EventMessageStarted, map[string]any{
		"userMessageId": userMsg.ID,
		"model":         s.policy.Model,
	})

	instructions := s.promptBuilder.BuildSystemInstructions(BusinessPromptContext{
		BusinessID:          conv.BusinessID,
		BusinessName:        turn.BusinessName,
		Currency:            turn.Currency,
		Timezone:            turn.Timezone,
		CallerRole:          turn.CallerRole,
		BusinessDataEnabled: turn.BusinessDataEnabled,
		Now:                 now,
	})
	history := s.promptBuilder.BuildHistory(conv.Messages)
	inputItems := make([]InputItem, 0, len(history)+1)
	for _, h := range history {
		inputItems = append(inputItems, InputItem{
			Type:    "message",
			Role:    string(h.Role),
			Content: h.Content,
		})
	}
	inputItems = append(inputItems, InputItem{
		Type:    "message",
		Role:    string(RoleUser),
		Content: turn.Content,
	})

	allowedTools := s.registry.ToolsForRole(s.policy, turn.CallerRole, turn.BusinessDataEnabled)

	var (
		turnStarted          = time.Now()
		callsCount           int
		totalInputTokens     int
		totalOutputTokens    int
		totalToolCount       int
		lastProviderReqID    string
		finalText            strings.Builder
		lastCard             *AIResultCard
		toolSummaries        []AssistantToolCallSummary
		pendingActions       []AIAction
		pendingConfirmations []*AssistantConfirmation
	)

	var streamErr error
	for loop := 0; loop < s.policy.MaxToolLoops; loop++ {
		callsCount++
		resp, err := s.modelClient.StreamTurn(ctx, ModelRequest{
			Model:        s.policy.Model,
			Instructions: instructions,
			Input:        inputItems,
			Tools:        allowedTools,
			Turn:         loop,
		}, func(delta string) error {
			if delta == "" {
				return nil
			}
			finalText.WriteString(delta)
			emit(EventTextDelta, map[string]any{"delta": delta})
			return nil
		})
		if err != nil {
			streamErr = err
			break
		}

		if resp.ResponseID != "" {
			lastProviderReqID = resp.ResponseID
		}
		totalInputTokens += resp.InputTokens
		totalOutputTokens += resp.OutputTokens
		if len(resp.ToolCalls) == 0 {
			if finalText.Len() == 0 && resp.Text != "" {
				finalText.WriteString(resp.Text)
				emit(EventTextDelta, map[string]any{"delta": resp.Text})
			}
			break
		}

		inputItems = append(inputItems, resp.RawItems...)
		for _, tc := range resp.ToolCalls {
			totalToolCount++
			def, _ := s.registry.Get(tc.Name)
			mode := def.Mode
			if mode == "" {
				mode = ToolModeRead
			}

			emit(EventToolStarted, map[string]any{
				"toolCallId": tc.CallID,
				"toolName":   tc.Name,
				"mode":       mode,
			})

			toolStarted := time.Now()
			execOut := s.executor.Execute(ctx, conv.BusinessID, conv.UserID, turn.CallerRole, turn.Currency, tc.Name, tc.Arguments)
			durationMs := int(time.Since(toolStarted).Milliseconds())

			summary, conf, recErr := s.repo.RecordToolCallAndOptionalConfirmation(ctx, PersistedToolCallInput{
				BusinessID:          conv.BusinessID,
				ConversationID:      conv.ID,
				MessageID:           assistantMsg.ID,
				UserID:              conv.UserID,
				ProviderCallID:      tc.CallID,
				ToolName:            tc.Name,
				Mode:                mode,
				ValidatedArgs:       execOut.ValidatedArgs,
				SanitizedResult:     execOut.SanitizedData,
				AuthorizationStatus: execOut.Authorization,
				ConfirmationStatus:  execOut.Confirmation,
				ExecutionStatus:     execOut.ExecutionState,
				DurationMs:          durationMs,
				ErrorCode:           execOut.ErrorCode,
			}, execOut.Preview, s.policy.ConfirmationTTL)
			if recErr != nil {
				streamErr = recErr
				break
			}
			if summary != nil {
				toolSummaries = append(toolSummaries, *summary)
			}
			if execOut.ResultCard != nil {
				lastCard = execOut.ResultCard
			}

			if conf != nil {
				pendingConfirmations = append(pendingConfirmations, conf)
				statusPending := string(ConfirmPending)
				exp := conf.ExpiresAt
				confirmAct := AIAction{
					ID:                   "confirm-" + conf.ID,
					Label:                "Confirm action",
					Type:                 ActionConfirm,
					RequiresConfirmation: true,
					ActionID:             &conf.ID,
					Status:               &statusPending,
					ExpiresAt:            &exp,
				}
				cancelAct := AIAction{
					ID:                   "cancel-" + conf.ID,
					Label:                "Cancel",
					Type:                 ActionCancel,
					RequiresConfirmation: false,
					ActionID:             &conf.ID,
					Status:               &statusPending,
					ExpiresAt:            &exp,
				}
				pendingActions = append(pendingActions, confirmAct, cancelAct)

				emit(EventToolPreview, map[string]any{
					"toolCallId": tc.CallID,
					"toolName":   tc.Name,
					"actionId":   conf.ID,
					"summary":    conf.Summary,
					"resultCard": conf.PreviewCard,
					"expiresAt":  conf.ExpiresAt.Format(time.RFC3339),
				})
				emit(EventConfirmationReq, map[string]any{
					"actionId":   conf.ID,
					"toolName":   tc.Name,
					"summary":    conf.Summary,
					"resultCard": conf.PreviewCard,
					"actions":    []AIAction{confirmAct, cancelAct},
					"expiresAt":  conf.ExpiresAt.Format(time.RFC3339),
				})
			}

			completedPayload := map[string]any{
				"toolCallId": tc.CallID,
				"toolName":   tc.Name,
				"status":     execOut.ExecutionState,
				"durationMs": durationMs,
			}
			if execOut.ResultCard != nil {
				completedPayload["resultCard"] = execOut.ResultCard
			}
			emit(EventToolCompleted, completedPayload)

			inputItems = append(inputItems, InputItem{
				Type:   "function_call_output",
				CallID: tc.CallID,
				Output: execOut.ModelOutput,
			})
		}
		if streamErr != nil {
			break
		}
	}

	latencyMs := int(time.Since(turnStarted).Milliseconds())
	costMicros := EstimateCostMicros(s.policy.Model, totalInputTokens, totalOutputTokens)
	if lastProviderReqID != "" {
		assistantMsg.ProviderRequestID = &lastProviderReqID
	}
	assistantMsg.InputTokens = totalInputTokens
	assistantMsg.OutputTokens = totalOutputTokens
	assistantMsg.EstimatedCostMicros = costMicros
	assistantMsg.LatencyMs = latencyMs
	assistantMsg.ToolCount = totalToolCount
	assistantMsg.ResultCard = lastCard
	assistantMsg.ToolCalls = toolSummaries
	assistantMsg.Actions = pendingActions

	if streamErr != nil {
		if s.circuitBreaker != nil {
			s.circuitBreaker.RecordFailure(context.Background())
		}
		s.repo.ReleaseReservedActionAndRecordError(context.Background(), conv.BusinessID, time.Now().UTC())

		errCode, errMsg, retryable := classifyProviderFailure(streamErr)
		assistantMsg.Status = StatusFailed
		assistantMsg.Content = "I couldn't complete that request because the AI service encountered an error. No business records were modified."
		assistantMsg.ErrorCode = &errCode
		assistantMsg.ErrorMessage = &errMsg

		persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.repo.FinalizeAssistantMessage(persistCtx, conv.BusinessID, conv.UserID, conv.ID, &assistantMsg, meta)

		s.logger.Warn("assistant turn failed",
			"business_id", conv.BusinessID,
			"user_id", conv.UserID,
			"conversation_id", conv.ID,
			"message_id", assistantMsg.ID,
			"model", s.policy.Model,
			"error_code", errCode,
			"latency_ms", latencyMs,
		)

		emit(EventError, map[string]any{
			"code":       errCode,
			"message":    errMsg,
			"retryable":  retryable,
			"messageObj": assistantMsg,
		})
		return nil
	}

	if s.circuitBreaker != nil {
		s.circuitBreaker.RecordSuccess(context.Background())
	}

	textOut := strings.TrimSpace(finalText.String())
	if textOut == "" {
		if len(pendingConfirmations) > 0 {
			textOut = pendingConfirmations[0].Summary + ". Please confirm before I apply this change."
		} else {
			textOut = "I checked your business data and updated the result summary."
		}
		emit(EventTextDelta, map[string]any{"delta": textOut})
	}
	assistantMsg.Content = textOut
	if len(pendingConfirmations) > 0 {
		assistantMsg.Status = StatusConfirmationRequired
	} else {
		assistantMsg.Status = StatusSuccess
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.repo.FinalizeAssistantMessage(persistCtx, conv.BusinessID, conv.UserID, conv.ID, &assistantMsg, meta); err != nil {
		return err
	}
	usage, _ := s.repo.RecordTurnTelemetry(
		persistCtx,
		conv.BusinessID,
		time.Now().UTC(),
		callsCount,
		totalInputTokens,
		totalOutputTokens,
		costMicros,
		totalToolCount,
		latencyMs,
	)

	s.logger.Info("assistant turn completed",
		"business_id", conv.BusinessID,
		"user_id", conv.UserID,
		"conversation_id", conv.ID,
		"message_id", assistantMsg.ID,
		"model", s.policy.Model,
		"provider_request_id", lastProviderReqID,
		"input_tokens", totalInputTokens,
		"output_tokens", totalOutputTokens,
		"tool_count", totalToolCount,
		"latency_ms", latencyMs,
		"status", assistantMsg.Status,
	)

	emit(EventMessageCompleted, map[string]any{
		"message": assistantMsg,
		"usage":   usage,
	})

	if turn.IdempotencyKey != nil {
		_ = s.repo.SaveMessageIdempotency(persistCtx, conv.BusinessID, conv.UserID, conv.ID, *turn.IdempotencyKey, turn.RequestHash, recorder.Events)
	}
	return nil
}

func (s *Service) ConfirmAction(
	ctx context.Context,
	businessID string,
	userID string,
	callerRole string,
	actionID string,
	idempotencyKey *string,
	meta RequestMeta,
) (*AssistantActionExecutionResult, error) {
	if uuid.Validate(actionID) != nil {
		return nil, ErrConfirmationNotFound
	}
	normKey, err := normalizeIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}

	// Re-verify active membership & role against tenant repository directly before execution.
	_, verifiedRole, err := s.deps.Businesses.GetBusiness(ctx, businessID, userID)
	if err != nil {
		return nil, err
	}
	if verifiedRole == "" {
		verifiedRole = callerRole
	}

	conf, replay, err := s.repo.ClaimConfirmationForExecution(ctx, businessID, userID, actionID, normKey)
	if err != nil {
		return nil, err
	}
	if replay != nil {
		return replay, nil
	}

	def, ok := s.registry.Get(conf.ToolName)
	if !ok || !s.policy.CanExecuteTool(verifiedRole, def) {
		_ = s.repo.CompleteConfirmationFailure(context.Background(), *conf, ConfirmFailed, "role is not permitted to execute this action", meta)
		return nil, ErrToolUnauthorized
	}

	execRes, execErr := s.executor.VerifyAndExecuteConfirmed(ctx, *conf, meta)
	if execErr != nil {
		if errors.Is(execErr, ErrVersionConflict) {
			_ = s.repo.CompleteConfirmationFailure(context.Background(), *conf, ConfirmExpired, execErr.Error(), meta)
			return nil, ErrVersionConflict
		}
		_ = s.repo.CompleteConfirmationFailure(context.Background(), *conf, ConfirmFailed, execErr.Error(), meta)
		return nil, execErr
	}

	completed, err := s.repo.CompleteConfirmationSuccess(ctx, *conf, execRes, normKey, meta)
	if err != nil {
		return nil, err
	}
	if s.invalidator != nil {
		s.invalidator.InvalidateBusiness(ctx, businessID)
	}
	return &completed, nil
}

func (s *Service) CancelAction(ctx context.Context, businessID, userID, actionID string, meta RequestMeta) (*AssistantActionExecutionResult, error) {
	if uuid.Validate(actionID) != nil {
		return nil, ErrConfirmationNotFound
	}
	return s.repo.CancelConfirmation(ctx, businessID, userID, actionID, meta)
}

func classifyProviderFailure(err error) (code string, msg string, retryable bool) {
	var pErr *ProviderError
	if errors.As(err, &pErr) {
		c := pErr.Code
		if c == "" {
			c = "assistant_provider_error"
		}
		m := "The AI service is temporarily unavailable. Please try again."
		switch c {
		case "assistant_timeout":
			m = "The AI service timed out before finishing. Please retry."
		case "assistant_provider_unconfigured":
			m = "The AI provider is not configured in this environment."
		}
		return c, m, pErr.Retryable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "assistant_timeout", "The assistant request timed out. Please retry.", true
	}
	return "assistant_error", "Failed to process assistant turn. Please retry.", true
}

func normalizeIdempotencyKey(key *string) (*string, error) {
	if key == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*key)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > 128 {
		return nil, ErrInvalidIdempotencyKey
	}
	return &trimmed, nil
}
