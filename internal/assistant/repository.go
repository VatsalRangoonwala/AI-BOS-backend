package assistant

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const idempotencyTTL = 24 * time.Hour

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

func (r *Repository) CreateConversation(ctx context.Context, businessID, userID, title, model string, meta RequestMeta) (*AIConversation, error) {
	now := time.Now().UTC()
	id := uuid.NewString()
	trimmedTitle := TruncateForTitle(title, 160)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create conversation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		INSERT INTO conversations (id, business_id, user_id, title, model, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6)
	`, id, businessID, userID, trimmedTitle, model, now)
	if err != nil {
		return nil, fmt.Errorf("insert conversation: %w", err)
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        &userID,
		Action:        "assistant.conversation.created",
		AggregateType: "conversation",
		AggregateID:   &id,
		Metadata:      map[string]any{"model": model},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create conversation: %w", err)
	}

	return &AIConversation{
		ID:            id,
		BusinessID:    businessID,
		UserID:        userID,
		Title:         trimmedTitle,
		Model:         model,
		Messages:      []AIMessage{},
		Confirmations: []AssistantConfirmation{},
		CreatedAt:     now,
		UpdatedAt:     now,
		ArchivedAt:    nil,
	}, nil
}

func (r *Repository) ListConversations(ctx context.Context, businessID, userID string, q ListConversationsQuery) ([]AIConversationSummary, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	var cursorUpdatedAt time.Time
	var cursorID string
	if q.Cursor != "" {
		if decoded, err := base64.StdEncoding.DecodeString(q.Cursor); err == nil {
			parts := strings.Split(string(decoded), "#")
			if len(parts) == 2 {
				if parsed, err := time.Parse(time.RFC3339Nano, parts[0]); err == nil && uuid.Validate(parts[1]) == nil {
					cursorUpdatedAt = parsed
					cursorID = parts[1]
				}
			}
		}
	}

	args := []any{businessID, userID}
	var sb strings.Builder
	sb.WriteString(`
		SELECT id, business_id, user_id, title, model, last_message_at, created_at, updated_at, archived_at
		FROM conversations
		WHERE business_id = $1 AND user_id = $2 AND archived_at IS NULL
	`)

	if strings.TrimSpace(q.Query) != "" {
		args = append(args, "%"+strings.TrimSpace(q.Query)+"%")
		fmt.Fprintf(&sb, " AND title ILIKE $%d", len(args))
	}
	if !cursorUpdatedAt.IsZero() && cursorID != "" {
		args = append(args, cursorUpdatedAt, cursorID)
		p := len(args)
		fmt.Fprintf(&sb, " AND (updated_at, id) < ($%d, $%d)", p-1, p)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&sb, " ORDER BY updated_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list conversations: %w", err)
	}
	defer rows.Close()

	items := make([]AIConversationSummary, 0, limit)
	for rows.Next() {
		var c AIConversationSummary
		if err := rows.Scan(&c.ID, &c.BusinessID, &c.UserID, &c.Title, &c.Model, &c.LastMessageAt, &c.CreatedAt, &c.UpdatedAt, &c.ArchivedAt); err != nil {
			return nil, "", fmt.Errorf("scan conversation summary: %w", err)
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate conversations: %w", err)
	}

	nextCursor := ""
	if len(items) > limit {
		last := items[limit-1]
		items = items[:limit]
		nextCursor = base64.StdEncoding.EncodeToString([]byte(last.UpdatedAt.Format(time.RFC3339Nano) + "#" + last.ID))
	}
	return items, nextCursor, nil
}

func (r *Repository) GetConversation(ctx context.Context, businessID, userID, conversationID string) (*AIConversation, error) {
	var conv AIConversation
	err := r.pool.QueryRow(ctx, `
		SELECT id, business_id, user_id, title, model, last_message_at, created_at, updated_at, archived_at
		FROM conversations
		WHERE id = $1 AND business_id = $2 AND user_id = $3 AND archived_at IS NULL
	`, conversationID, businessID, userID).Scan(
		&conv.ID, &conv.BusinessID, &conv.UserID, &conv.Title, &conv.Model,
		&conv.LastMessageAt, &conv.CreatedAt, &conv.UpdatedAt, &conv.ArchivedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConversationNotFound
		}
		return nil, fmt.Errorf("get conversation: %w", err)
	}

	// Lazily expire stale pending confirmations in this conversation.
	_, _ = r.pool.Exec(ctx, `
		UPDATE assistant_confirmations
		SET status = 'expired', failure_reason = COALESCE(failure_reason, 'Confirmation expired'), updated_at = NOW()
		WHERE business_id = $1 AND conversation_id = $2 AND status = 'pending' AND expires_at <= NOW()
	`, businessID, conversationID)

	toolCallsByMsg, err := r.listToolCallsForConversation(ctx, businessID, conversationID)
	if err != nil {
		return nil, err
	}

	msgRows, err := r.pool.Query(ctx, `
		SELECT id, conversation_id, role, content, status, created_at,
		       model, provider_request_id, input_tokens, output_tokens, estimated_cost_micros,
		       latency_ms, tool_count, actions, result_card, feedback, error_code, error_message
		FROM messages
		WHERE business_id = $1 AND conversation_id = $2
		ORDER BY created_at ASC, id ASC
	`, businessID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("list conversation messages: %w", err)
	}
	defer msgRows.Close()

	conv.Messages = make([]AIMessage, 0)
	for msgRows.Next() {
		var (
			m             AIMessage
			actionsRaw    []byte
			resultCardRaw []byte
		)
		if err := msgRows.Scan(
			&m.ID, &m.ConversationID, &m.Role, &m.Content, &m.Status, &m.Timestamp,
			&m.Model, &m.ProviderRequestID, &m.InputTokens, &m.OutputTokens, &m.EstimatedCostMicros,
			&m.LatencyMs, &m.ToolCount, &actionsRaw, &resultCardRaw, &m.Feedback, &m.ErrorCode, &m.ErrorMessage,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if len(actionsRaw) > 0 {
			_ = json.Unmarshal(actionsRaw, &m.Actions)
		}
		if len(resultCardRaw) > 0 && string(resultCardRaw) != "null" {
			var card AIResultCard
			if json.Unmarshal(resultCardRaw, &card) == nil {
				m.ResultCard = &card
			}
		}
		if calls, ok := toolCallsByMsg[m.ID]; ok {
			m.ToolCalls = calls
		}
		conv.Messages = append(conv.Messages, m)
	}
	if err := msgRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	confs, err := r.listConfirmationsForConversation(ctx, businessID, userID, conversationID)
	if err != nil {
		return nil, err
	}
	conv.Confirmations = confs
	return &conv, nil
}

func (r *Repository) listToolCallsForConversation(ctx context.Context, businessID, conversationID string) (map[string][]AssistantToolCallSummary, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, message_id, tool_name, mode, authorization_status, confirmation_status,
		       execution_status, duration_ms, error_code, created_at
		FROM assistant_tool_calls
		WHERE business_id = $1 AND conversation_id = $2
		ORDER BY created_at ASC, id ASC
	`, businessID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("list assistant tool calls: %w", err)
	}
	defer rows.Close()

	grouped := make(map[string][]AssistantToolCallSummary)
	for rows.Next() {
		var (
			msgID string
			tc    AssistantToolCallSummary
		)
		if err := rows.Scan(
			&tc.ID, &msgID, &tc.ToolName, &tc.Mode, &tc.AuthorizationStatus,
			&tc.ConfirmationStatus, &tc.ExecutionStatus, &tc.DurationMs, &tc.ErrorCode, &tc.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan tool call: %w", err)
		}
		grouped[msgID] = append(grouped[msgID], tc)
	}
	return grouped, rows.Err()
}

func (r *Repository) listConfirmationsForConversation(ctx context.Context, businessID, userID, conversationID string) ([]AssistantConfirmation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, conversation_id, message_id, tool_name, entity_type, entity_id, expected_version,
		       summary, preview_card, status, expires_at, confirmed_at, cancelled_at,
		       result_entity_type, result_entity_id, result_card, failure_reason, created_at, updated_at
		FROM assistant_confirmations
		WHERE business_id = $1 AND user_id = $2 AND conversation_id = $3
		ORDER BY created_at DESC, id DESC
	`, businessID, userID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("list confirmations: %w", err)
	}
	defer rows.Close()

	out := make([]AssistantConfirmation, 0)
	for rows.Next() {
		var (
			c             AssistantConfirmation
			previewRaw    []byte
			resultCardRaw []byte
		)
		if err := rows.Scan(
			&c.ID, &c.ConversationID, &c.MessageID, &c.ToolName, &c.EntityType, &c.EntityID, &c.ExpectedVersion,
			&c.Summary, &previewRaw, &c.Status, &c.ExpiresAt, &c.ConfirmedAt, &c.CancelledAt,
			&c.ResultEntityType, &c.ResultEntityID, &resultCardRaw, &c.FailureReason, &c.CreatedAt, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan confirmation: %w", err)
		}
		if c.Status == "executing" {
			c.Status = ConfirmPending
		}
		if len(previewRaw) > 0 {
			_ = json.Unmarshal(previewRaw, &c.PreviewCard)
		}
		if len(resultCardRaw) > 0 && string(resultCardRaw) != "null" {
			var card AIResultCard
			if json.Unmarshal(resultCardRaw, &card) == nil {
				c.ResultCard = &card
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *Repository) ArchiveConversation(ctx context.Context, businessID, userID, conversationID string, meta RequestMeta) (time.Time, error) {
	now := time.Now().UTC()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin archive conversation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	tag, err := tx.Exec(ctx, `
		UPDATE conversations
		SET archived_at = $1, updated_at = $1
		WHERE id = $2 AND business_id = $3 AND user_id = $4 AND archived_at IS NULL
	`, now, conversationID, businessID, userID)
	if err != nil {
		return time.Time{}, fmt.Errorf("archive conversation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return time.Time{}, ErrConversationNotFound
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        &userID,
		Action:        "assistant.conversation.archived",
		AggregateType: "conversation",
		AggregateID:   &conversationID,
		Metadata:      map[string]any{},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, fmt.Errorf("commit archive conversation: %w", err)
	}
	return now, nil
}

func (r *Repository) UpdateMessageFeedback(ctx context.Context, businessID, userID, conversationID, messageID string, feedback *string) (*AIMessage, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE messages m
		SET feedback = $1, updated_at = NOW()
		FROM conversations c
		WHERE m.id = $2
		  AND m.conversation_id = $3
		  AND m.business_id = $4
		  AND m.role = 'assistant'
		  AND c.id = m.conversation_id
		  AND c.business_id = m.business_id
		  AND c.user_id = $5
		  AND c.archived_at IS NULL
	`, feedback, messageID, conversationID, businessID, userID)
	if err != nil {
		return nil, fmt.Errorf("update message feedback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrMessageNotFound
	}

	conv, err := r.GetConversation(ctx, businessID, userID, conversationID)
	if err != nil {
		return nil, err
	}
	for i := range conv.Messages {
		if conv.Messages[i].ID == messageID {
			return &conv.Messages[i], nil
		}
	}
	return nil, ErrMessageNotFound
}

func (r *Repository) EnsureAndGetUsage(ctx context.Context, businessID string, quota PlanQuota, now time.Time) (*AssistantUsage, error) {
	periodKey, periodStart, periodEnd := CurrentPeriodWindow(now)
	var (
		u AssistantUsage
	)
	err := r.pool.QueryRow(ctx, `
		INSERT INTO assistant_usage_periods (
			business_id, period_key, period_start, period_end, plan_key, action_limit
		) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (business_id, period_key) DO UPDATE
		SET plan_key = EXCLUDED.plan_key,
		    action_limit = EXCLUDED.action_limit,
		    updated_at = NOW()
		RETURNING business_id, period_key, period_start, period_end, plan_key,
		          action_limit, actions_used, calls_count, input_tokens, output_tokens,
		          estimated_cost_micros, tool_calls_count, errors_count, last_error_at
	`, businessID, periodKey, periodStart, periodEnd, quota.PlanKey, quota.ActionLimit).Scan(
		&u.BusinessID, &u.PeriodKey, &u.PeriodStart, &u.PeriodEnd, &u.PlanKey,
		&u.ActionLimit, &u.ActionsUsed, &u.CallsCount, &u.InputTokens, &u.OutputTokens,
		&u.EstimatedCostMicros, &u.ToolCallsCount, &u.ErrorsCount, &u.LastErrorAt,
	)
	if err != nil {
		return nil, fmt.Errorf("ensure assistant usage period: %w", err)
	}
	u.RemainingActions = max(0, u.ActionLimit-u.ActionsUsed)
	return &u, nil
}

func (r *Repository) ReserveActionSlot(ctx context.Context, businessID string, quota PlanQuota, now time.Time) (*AssistantUsage, error) {
	usage, err := r.EnsureAndGetUsage(ctx, businessID, quota, now)
	if err != nil {
		return nil, err
	}
	if quota.CostCapMicros > 0 && usage.EstimatedCostMicros >= quota.CostCapMicros {
		return usage, ErrQuotaExceeded
	}
	periodKey, _, _ := CurrentPeriodWindow(now)
	var updated AssistantUsage
	err = r.pool.QueryRow(ctx, `
		UPDATE assistant_usage_periods
		SET actions_used = actions_used + 1, updated_at = NOW()
		WHERE business_id = $1 AND period_key = $2 AND actions_used < action_limit
		RETURNING business_id, period_key, period_start, period_end, plan_key,
		          action_limit, actions_used, calls_count, input_tokens, output_tokens,
		          estimated_cost_micros, tool_calls_count, errors_count, last_error_at
	`, businessID, periodKey).Scan(
		&updated.BusinessID, &updated.PeriodKey, &updated.PeriodStart, &updated.PeriodEnd, &updated.PlanKey,
		&updated.ActionLimit, &updated.ActionsUsed, &updated.CallsCount, &updated.InputTokens, &updated.OutputTokens,
		&updated.EstimatedCostMicros, &updated.ToolCallsCount, &updated.ErrorsCount, &updated.LastErrorAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return usage, ErrQuotaExceeded
		}
		return nil, fmt.Errorf("reserve action slot: %w", err)
	}
	updated.RemainingActions = max(0, updated.ActionLimit-updated.ActionsUsed)
	return &updated, nil
}

func (r *Repository) ReleaseReservedActionAndRecordError(ctx context.Context, businessID string, now time.Time) {
	periodKey, _, _ := CurrentPeriodWindow(now)
	_, _ = r.pool.Exec(ctx, `
		UPDATE assistant_usage_periods
		SET actions_used = GREATEST(actions_used - 1, 0),
		    errors_count = errors_count + 1,
		    last_error_at = $3,
		    updated_at = $3
		WHERE business_id = $1 AND period_key = $2
	`, businessID, periodKey, now)
}

func (r *Repository) RecordTurnTelemetry(
	ctx context.Context,
	businessID string,
	now time.Time,
	callsCount int,
	inputTokens int,
	outputTokens int,
	costMicros int64,
	toolCallsCount int,
	latencyMs int,
) (*AssistantUsage, error) {
	periodKey, _, _ := CurrentPeriodWindow(now)
	var u AssistantUsage
	err := r.pool.QueryRow(ctx, `
		UPDATE assistant_usage_periods
		SET calls_count = calls_count + $3,
		    input_tokens = input_tokens + $4,
		    output_tokens = output_tokens + $5,
		    estimated_cost_micros = estimated_cost_micros + $6,
		    tool_calls_count = tool_calls_count + $7,
		    total_latency_ms = total_latency_ms + $8,
		    updated_at = $9
		WHERE business_id = $1 AND period_key = $2
		RETURNING business_id, period_key, period_start, period_end, plan_key,
		          action_limit, actions_used, calls_count, input_tokens, output_tokens,
		          estimated_cost_micros, tool_calls_count, errors_count, last_error_at
	`, businessID, periodKey, callsCount, inputTokens, outputTokens, costMicros, toolCallsCount, latencyMs, now).Scan(
		&u.BusinessID, &u.PeriodKey, &u.PeriodStart, &u.PeriodEnd, &u.PlanKey,
		&u.ActionLimit, &u.ActionsUsed, &u.CallsCount, &u.InputTokens, &u.OutputTokens,
		&u.EstimatedCostMicros, &u.ToolCallsCount, &u.ErrorsCount, &u.LastErrorAt,
	)
	if err != nil {
		return nil, fmt.Errorf("record assistant telemetry: %w", err)
	}
	u.RemainingActions = max(0, u.ActionLimit-u.ActionsUsed)
	return &u, nil
}

func (r *Repository) CheckMessageIdempotency(ctx context.Context, businessID, conversationID, key, reqHash string) ([]SSEEvent, bool, error) {
	endpoint := fmt.Sprintf("assistant.conversations.%s.messages", conversationID)
	var (
		storedHash string
		bodyRaw    []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT request_hash, response_body
		FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
	`, businessID, endpoint, key).Scan(&storedHash, &bodyRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("check message idempotency: %w", err)
	}
	if storedHash != reqHash {
		return nil, false, ErrIdempotencyConflict
	}
	var events []SSEEvent
	if err := json.Unmarshal(bodyRaw, &events); err != nil {
		return nil, false, fmt.Errorf("decode idempotent SSE replay: %w", err)
	}
	return events, true, nil
}

func (r *Repository) SaveMessageIdempotency(ctx context.Context, businessID, userID, conversationID, key, reqHash string, events []SSEEvent) error {
	endpoint := fmt.Sprintf("assistant.conversations.%s.messages", conversationID)
	raw, err := json.Marshal(events)
	if err != nil {
		return fmt.Errorf("marshal idempotent SSE replay: %w", err)
	}
	var userPtr *string
	if userID != "" {
		userPtr = &userID
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO idempotency_keys (
			business_id, user_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at
		) VALUES ($1, $2, $3, $4, $5, 200, $6, $7)
		ON CONFLICT (business_id, endpoint, idempotency_key) DO NOTHING
	`, businessID, userPtr, key, endpoint, reqHash, raw, time.Now().UTC().Add(idempotencyTTL))
	return err
}

func (r *Repository) CreateUserAndPendingAssistantMessages(
	ctx context.Context,
	businessID, userID, conversationID, content, model string,
	idempotencyKey *string,
	requestID string,
	updateTitle bool,
) (userMsg AIMessage, assistantMsg AIMessage, err error) {
	now := time.Now().UTC()
	userMsgID := uuid.NewString()
	assistantMsgID := uuid.NewString()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AIMessage{}, AIMessage{}, fmt.Errorf("begin turn messages tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		INSERT INTO messages (
			id, business_id, conversation_id, user_id, role, content, status,
			idempotency_key, request_id, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 'user', $5, 'success', $6, $7, $8, $8)
	`, userMsgID, businessID, conversationID, userID, content, idempotencyKey, requestID, now)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return AIMessage{}, AIMessage{}, ErrIdempotencyConflict
		}
		return AIMessage{}, AIMessage{}, fmt.Errorf("insert user message: %w", err)
	}

	assistantTime := now.Add(time.Millisecond)
	_, err = tx.Exec(ctx, `
		INSERT INTO messages (
			id, business_id, conversation_id, user_id, role, content, status,
			model, request_id, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 'assistant', '', 'thinking', $5, $6, $7, $7)
	`, assistantMsgID, businessID, conversationID, userID, model, requestID, assistantTime)
	if err != nil {
		return AIMessage{}, AIMessage{}, fmt.Errorf("insert assistant placeholder message: %w", err)
	}

	if updateTitle {
		_, err = tx.Exec(ctx, `
			UPDATE conversations
			SET title = $1, last_message_at = $2, updated_at = $2
			WHERE id = $3 AND business_id = $4 AND user_id = $5
		`, TruncateForTitle(content, 80), assistantTime, conversationID, businessID, userID)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE conversations
			SET last_message_at = $1, updated_at = $1
			WHERE id = $2 AND business_id = $3 AND user_id = $4
		`, assistantTime, conversationID, businessID, userID)
	}
	if err != nil {
		return AIMessage{}, AIMessage{}, fmt.Errorf("update conversation timestamp: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return AIMessage{}, AIMessage{}, fmt.Errorf("commit turn messages: %w", err)
	}

	userMsg = AIMessage{
		ID:             userMsgID,
		ConversationID: conversationID,
		Role:           RoleUser,
		Content:        content,
		Status:         StatusSuccess,
		Timestamp:      now,
	}
	modelCopy := model
	assistantMsg = AIMessage{
		ID:             assistantMsgID,
		ConversationID: conversationID,
		Role:           RoleAssistant,
		Content:        "",
		Status:         StatusThinking,
		Timestamp:      assistantTime,
		Model:          &modelCopy,
	}
	return userMsg, assistantMsg, nil
}

type PersistedToolCallInput struct {
	ID                  string
	BusinessID          string
	ConversationID      string
	MessageID           string
	UserID              string
	ProviderCallID      string
	ToolName            string
	Mode                ToolMode
	ValidatedArgs       json.RawMessage
	SanitizedResult     json.RawMessage
	AuthorizationStatus AuthorizationStatus
	ConfirmationStatus  ConfirmationStatus
	ExecutionStatus     ToolExecutionStatus
	DurationMs          int
	ErrorCode           *string
}

func (r *Repository) RecordToolCallAndOptionalConfirmation(
	ctx context.Context,
	tc PersistedToolCallInput,
	preview *ToolPreviewData,
	confirmTTL time.Duration,
) (*AssistantToolCallSummary, *AssistantConfirmation, error) {
	now := time.Now().UTC()
	if tc.ID == "" {
		tc.ID = uuid.NewString()
	}
	if len(tc.ValidatedArgs) == 0 {
		tc.ValidatedArgs = json.RawMessage("{}")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin tool call tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		INSERT INTO assistant_tool_calls (
			id, business_id, conversation_id, message_id, user_id, provider_call_id,
			tool_name, mode, validated_args, sanitized_result,
			authorization_status, confirmation_status, execution_status, duration_ms, error_code,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $16)
	`, tc.ID, tc.BusinessID, tc.ConversationID, tc.MessageID, tc.UserID, tc.ProviderCallID,
		tc.ToolName, string(tc.Mode), tc.ValidatedArgs, nullableBytes(tc.SanitizedResult),
		string(tc.AuthorizationStatus), string(tc.ConfirmationStatus), string(tc.ExecutionStatus),
		tc.DurationMs, tc.ErrorCode, now)
	if err != nil {
		return nil, nil, fmt.Errorf("insert assistant tool call: %w", err)
	}

	var conf *AssistantConfirmation
	if preview != nil {
		confID := uuid.NewString()
		expiresAt := now.Add(confirmTTL)
		snapJSON, _ := json.Marshal(preview.VersionSnapshot)
		cardJSON, _ := json.Marshal(preview.PreviewCard)

		_, err = tx.Exec(ctx, `
			INSERT INTO assistant_confirmations (
				id, business_id, user_id, conversation_id, message_id, tool_call_id,
				tool_name, arguments_json, arguments_hash, entity_type, entity_id, expected_version,
				version_snapshot, summary, preview_card, status, expires_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'pending', $16, $17, $17)
		`, confID, tc.BusinessID, tc.UserID, tc.ConversationID, tc.MessageID, tc.ID,
			tc.ToolName, preview.CanonicalArgs, preview.ArgumentsHash, preview.EntityType, preview.EntityID,
			preview.ExpectedVersion, snapJSON, preview.Summary, cardJSON, expiresAt, now)
		if err != nil {
			return nil, nil, fmt.Errorf("insert assistant confirmation: %w", err)
		}

		conf = &AssistantConfirmation{
			ID:              confID,
			BusinessID:      tc.BusinessID,
			UserID:          tc.UserID,
			ConversationID:  tc.ConversationID,
			MessageID:       tc.MessageID,
			ToolCallID:      tc.ID,
			ToolName:        tc.ToolName,
			ArgumentsJSON:   preview.CanonicalArgs,
			ArgumentsHash:   preview.ArgumentsHash,
			EntityType:      preview.EntityType,
			EntityID:        preview.EntityID,
			ExpectedVersion: preview.ExpectedVersion,
			VersionSnapshot: preview.VersionSnapshot,
			Summary:         preview.Summary,
			PreviewCard:     preview.PreviewCard,
			Status:          ConfirmPending,
			ExpiresAt:       expiresAt,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit tool call: %w", err)
	}

	summary := &AssistantToolCallSummary{
		ID:                  tc.ID,
		ToolName:            tc.ToolName,
		Mode:                tc.Mode,
		AuthorizationStatus: tc.AuthorizationStatus,
		ConfirmationStatus:  tc.ConfirmationStatus,
		ExecutionStatus:     tc.ExecutionStatus,
		DurationMs:          tc.DurationMs,
		ErrorCode:           tc.ErrorCode,
		CreatedAt:           now,
	}
	return summary, conf, nil
}

func (r *Repository) FinalizeAssistantMessage(
	ctx context.Context,
	businessID string,
	userID string,
	conversationID string,
	msg *AIMessage,
	meta RequestMeta,
) error {
	now := time.Now().UTC()
	actionsJSON, _ := json.Marshal(msg.Actions)
	var cardJSON []byte
	if msg.ResultCard != nil {
		cardJSON, _ = json.Marshal(msg.ResultCard)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin finalize assistant message tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		UPDATE messages
		SET content = $1,
		    status = $2,
		    model = $3,
		    provider_request_id = $4,
		    input_tokens = $5,
		    output_tokens = $6,
		    estimated_cost_micros = $7,
		    latency_ms = $8,
		    tool_count = $9,
		    actions = $10,
		    result_card = $11,
		    error_code = $12,
		    error_message = $13,
		    updated_at = $14
		WHERE id = $15 AND business_id = $16 AND conversation_id = $17
	`, msg.Content, string(msg.Status), msg.Model, msg.ProviderRequestID,
		msg.InputTokens, msg.OutputTokens, msg.EstimatedCostMicros,
		msg.LatencyMs, msg.ToolCount, nullableBytes(actionsJSON), nullableBytes(cardJSON),
		msg.ErrorCode, msg.ErrorMessage, now, msg.ID, businessID, conversationID)
	if err != nil {
		return fmt.Errorf("update assistant message: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE conversations
		SET last_message_at = $1, updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, conversationID, businessID)
	if err != nil {
		return fmt.Errorf("touch conversation: %w", err)
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        &userID,
		Action:        "assistant.message.completed",
		AggregateType: "message",
		AggregateID:   &msg.ID,
		Metadata: map[string]any{
			"conversationId":    conversationID,
			"status":            msg.Status,
			"model":             msg.Model,
			"providerRequestId": msg.ProviderRequestID,
			"inputTokens":       msg.InputTokens,
			"outputTokens":      msg.OutputTokens,
			"latencyMs":         msg.LatencyMs,
			"toolCount":         msg.ToolCount,
			"errorCode":         msg.ErrorCode,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// ClaimConfirmationForExecution verifies idempotency, ownership, status, and expiry and claims the row for single-use execution.
func (r *Repository) ClaimConfirmationForExecution(
	ctx context.Context,
	businessID string,
	userID string,
	actionID string,
	idempotencyKey *string,
) (conf *AssistantConfirmation, replay *AssistantActionExecutionResult, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin claim confirmation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	endpoint := fmt.Sprintf("assistant.actions.%s.confirm", actionID)
	reqHash := hashValues(actionID, userID)
	if idempotencyKey != nil && *idempotencyKey != "" {
		var (
			storedHash string
			bodyRaw    []byte
		)
		err := tx.QueryRow(ctx, `
			SELECT request_hash, response_body
			FROM idempotency_keys
			WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
		`, businessID, endpoint, *idempotencyKey).Scan(&storedHash, &bodyRaw)
		if err == nil {
			if storedHash != reqHash {
				return nil, nil, ErrIdempotencyConflict
			}
			var res AssistantActionExecutionResult
			if json.Unmarshal(bodyRaw, &res) == nil {
				return nil, &res, nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, fmt.Errorf("check action idempotency: %w", err)
		}
	}

	var (
		c          AssistantConfirmation
		snapRaw    []byte
		previewRaw []byte
		rawStatus  string
	)
	err = tx.QueryRow(ctx, `
		SELECT id, business_id, user_id, conversation_id, message_id, tool_call_id,
		       tool_name, arguments_json, arguments_hash, entity_type, entity_id, expected_version,
		       version_snapshot, summary, preview_card, status, expires_at, confirmed_at, cancelled_at,
		       result_entity_type, result_entity_id, failure_reason, created_at, updated_at
		FROM assistant_confirmations
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, actionID, businessID).Scan(
		&c.ID, &c.BusinessID, &c.UserID, &c.ConversationID, &c.MessageID, &c.ToolCallID,
		&c.ToolName, &c.ArgumentsJSON, &c.ArgumentsHash, &c.EntityType, &c.EntityID, &c.ExpectedVersion,
		&snapRaw, &c.Summary, &previewRaw, &rawStatus, &c.ExpiresAt, &c.ConfirmedAt, &c.CancelledAt,
		&c.ResultEntityType, &c.ResultEntityID, &c.FailureReason, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrConfirmationNotFound
		}
		return nil, nil, fmt.Errorf("lock confirmation: %w", err)
	}

	if c.UserID != userID {
		return nil, nil, ErrConfirmationForbidden
	}

	switch rawStatus {
	case string(ConfirmConfirmed):
		return nil, nil, ErrConfirmationAlreadyHandled
	case string(ConfirmCancelled):
		return nil, nil, ErrConfirmationCancelled
	case string(ConfirmExpired):
		return nil, nil, ErrConfirmationExpired
	case "executing", string(ConfirmFailed):
		return nil, nil, ErrInvalidActionState
	case string(ConfirmPending):
	default:
		return nil, nil, ErrInvalidActionState
	}

	now := time.Now().UTC()
	if !c.ExpiresAt.After(now) {
		_, _ = tx.Exec(ctx, `
			UPDATE assistant_confirmations
			SET status = 'expired', failure_reason = 'Confirmation expired before approval', updated_at = $1
			WHERE id = $2 AND business_id = $3
		`, now, c.ID, businessID)
		_, _ = tx.Exec(ctx, `
			UPDATE assistant_tool_calls
			SET confirmation_status = 'expired', execution_status = 'failed', updated_at = $1
			WHERE id = $2 AND business_id = $3
		`, now, c.ToolCallID, businessID)
		_ = tx.Commit(ctx)
		return nil, nil, ErrConfirmationExpired
	}

	if len(snapRaw) > 0 {
		_ = json.Unmarshal(snapRaw, &c.VersionSnapshot)
	}
	if len(previewRaw) > 0 {
		_ = json.Unmarshal(previewRaw, &c.PreviewCard)
	}

	_, err = tx.Exec(ctx, `
		UPDATE assistant_confirmations
		SET status = 'executing', updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, c.ID, businessID)
	if err != nil {
		return nil, nil, fmt.Errorf("mark confirmation executing: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit claim confirmation: %w", err)
	}
	c.Status = ConfirmPending
	return &c, nil, nil
}

func (r *Repository) CompleteConfirmationSuccess(
	ctx context.Context,
	conf AssistantConfirmation,
	execRes AssistantActionExecutionResult,
	idempotencyKey *string,
	meta RequestMeta,
) (AssistantActionExecutionResult, error) {
	now := time.Now().UTC()
	cardJSON, _ := json.Marshal(execRes.ResultCard)
	resJSON, _ := json.Marshal(execRes)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AssistantActionExecutionResult{}, fmt.Errorf("begin complete confirmation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		UPDATE assistant_confirmations
		SET status = 'confirmed',
		    confirmed_at = $1,
		    result_entity_type = $2,
		    result_entity_id = $3,
		    result_card = $4,
		    result_payload = $5,
		    updated_at = $1
		WHERE id = $6 AND business_id = $7
	`, now, execRes.EntityType, execRes.EntityID, nullableBytes(cardJSON), resJSON, conf.ID, conf.BusinessID)
	if err != nil {
		return AssistantActionExecutionResult{}, fmt.Errorf("update confirmed action: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE assistant_tool_calls
		SET confirmation_status = 'confirmed', execution_status = 'completed', updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, conf.ToolCallID, conf.BusinessID)
	if err != nil {
		return AssistantActionExecutionResult{}, fmt.Errorf("update confirmed tool call: %w", err)
	}

	if err := updateMessageActionStatusTx(ctx, tx, conf.BusinessID, conf.MessageID, conf.ID, string(ConfirmConfirmed), StatusSuccess, execRes.ResultCard, now); err != nil {
		return AssistantActionExecutionResult{}, err
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &conf.BusinessID,
		UserID:        &conf.UserID,
		Action:        "assistant.action.confirmed",
		AggregateType: "assistant_confirmation",
		AggregateID:   &conf.ID,
		Metadata: map[string]any{
			"conversationId":   conf.ConversationID,
			"toolName":         conf.ToolName,
			"resultEntityType": execRes.EntityType,
			"resultEntityId":   execRes.EntityID,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return AssistantActionExecutionResult{}, err
	}

	conf.Status = ConfirmConfirmed
	conf.ConfirmedAt = &now
	conf.UpdatedAt = now
	conf.ResultEntityType = execRes.EntityType
	conf.ResultEntityID = execRes.EntityID
	conf.ResultCard = execRes.ResultCard
	execRes.Action = conf

	if idempotencyKey != nil && *idempotencyKey != "" {
		endpoint := fmt.Sprintf("assistant.actions.%s.confirm", conf.ID)
		reqHash := hashValues(conf.ID, conf.UserID)
		respRaw, _ := json.Marshal(execRes)
		_, err = tx.Exec(ctx, `
			INSERT INTO idempotency_keys (
				business_id, user_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at
			) VALUES ($1, $2, $3, $4, $5, 200, $6, $7)
			ON CONFLICT (business_id, endpoint, idempotency_key) DO NOTHING
		`, conf.BusinessID, conf.UserID, *idempotencyKey, endpoint, reqHash, respRaw, now.Add(idempotencyTTL))
		if err != nil {
			return AssistantActionExecutionResult{}, fmt.Errorf("save action idempotency: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return AssistantActionExecutionResult{}, fmt.Errorf("commit complete confirmation: %w", err)
	}
	return execRes, nil
}

func (r *Repository) CompleteConfirmationFailure(
	ctx context.Context,
	conf AssistantConfirmation,
	targetStatus ConfirmationStatus,
	reason string,
	meta RequestMeta,
) error {
	now := time.Now().UTC()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin fail confirmation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	_, err = tx.Exec(ctx, `
		UPDATE assistant_confirmations
		SET status = $1, failure_reason = $2, updated_at = $3
		WHERE id = $4 AND business_id = $5
	`, string(targetStatus), reason, now, conf.ID, conf.BusinessID)
	if err != nil {
		return fmt.Errorf("update failed confirmation: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE assistant_tool_calls
		SET confirmation_status = $1, execution_status = 'failed', error_code = $2, updated_at = $3
		WHERE id = $4 AND business_id = $5
	`, string(targetStatus), string(targetStatus), now, conf.ToolCallID, conf.BusinessID)
	if err != nil {
		return fmt.Errorf("update failed tool call: %w", err)
	}

	_ = updateMessageActionStatusTx(ctx, tx, conf.BusinessID, conf.MessageID, conf.ID, string(targetStatus), StatusFailed, nil, now)

	_ = audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &conf.BusinessID,
		UserID:        &conf.UserID,
		Action:        "assistant.action.failed",
		AggregateType: "assistant_confirmation",
		AggregateID:   &conf.ID,
		Metadata: map[string]any{
			"toolName": conf.ToolName,
			"status":   targetStatus,
			"reason":   reason,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	})

	return tx.Commit(ctx)
}

func (r *Repository) CancelConfirmation(
	ctx context.Context,
	businessID string,
	userID string,
	actionID string,
	meta RequestMeta,
) (*AssistantActionExecutionResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin cancel confirmation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var (
		c          AssistantConfirmation
		previewRaw []byte
		rawStatus  string
	)
	err = tx.QueryRow(ctx, `
		SELECT id, business_id, user_id, conversation_id, message_id, tool_call_id,
		       tool_name, entity_type, entity_id, expected_version,
		       summary, preview_card, status, expires_at, confirmed_at, cancelled_at,
		       result_entity_type, result_entity_id, failure_reason, created_at, updated_at
		FROM assistant_confirmations
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, actionID, businessID).Scan(
		&c.ID, &c.BusinessID, &c.UserID, &c.ConversationID, &c.MessageID, &c.ToolCallID,
		&c.ToolName, &c.EntityType, &c.EntityID, &c.ExpectedVersion,
		&c.Summary, &previewRaw, &rawStatus, &c.ExpiresAt, &c.ConfirmedAt, &c.CancelledAt,
		&c.ResultEntityType, &c.ResultEntityID, &c.FailureReason, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConfirmationNotFound
		}
		return nil, fmt.Errorf("lock confirmation for cancel: %w", err)
	}
	if c.UserID != userID {
		return nil, ErrConfirmationForbidden
	}
	if len(previewRaw) > 0 {
		_ = json.Unmarshal(previewRaw, &c.PreviewCard)
	}

	switch rawStatus {
	case string(ConfirmConfirmed):
		return nil, ErrConfirmationAlreadyHandled
	case string(ConfirmCancelled):
		return nil, ErrConfirmationCancelled
	case string(ConfirmExpired):
		return nil, ErrConfirmationExpired
	case string(ConfirmPending):
	default:
		return nil, ErrInvalidActionState
	}

	now := time.Now().UTC()
	_, err = tx.Exec(ctx, `
		UPDATE assistant_confirmations
		SET status = 'cancelled', cancelled_at = $1, updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, c.ID, businessID)
	if err != nil {
		return nil, fmt.Errorf("cancel confirmation: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE assistant_tool_calls
		SET confirmation_status = 'cancelled', execution_status = 'denied', updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, c.ToolCallID, businessID)
	if err != nil {
		return nil, fmt.Errorf("cancel tool call: %w", err)
	}

	if err := updateMessageActionStatusTx(ctx, tx, businessID, c.MessageID, c.ID, string(ConfirmCancelled), StatusSuccess, nil, now); err != nil {
		return nil, err
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        &userID,
		Action:        "assistant.action.cancelled",
		AggregateType: "assistant_confirmation",
		AggregateID:   &c.ID,
		Metadata: map[string]any{
			"conversationId": c.ConversationID,
			"toolName":       c.ToolName,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit cancel confirmation: %w", err)
	}

	c.Status = ConfirmCancelled
	c.CancelledAt = &now
	c.UpdatedAt = now
	return &AssistantActionExecutionResult{
		Action:     c,
		EntityType: c.EntityType,
		EntityID:   c.EntityID,
	}, nil
}

func updateMessageActionStatusTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	messageID string,
	actionID string,
	actionStatus string,
	msgStatus MessageStatus,
	newResultCard *AIResultCard,
	now time.Time,
) error {
	var actionsRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT actions FROM messages
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, messageID, businessID).Scan(&actionsRaw)
	if err != nil {
		return fmt.Errorf("lock assistant message for action update: %w", err)
	}

	var actions []AIAction
	if len(actionsRaw) > 0 {
		_ = json.Unmarshal(actionsRaw, &actions)
	}
	for i := range actions {
		if actions[i].ActionID != nil && *actions[i].ActionID == actionID {
			st := actionStatus
			actions[i].Status = &st
			actions[i].RequiresConfirmation = false
		}
	}
	updatedActionsRaw, _ := json.Marshal(actions)

	if newResultCard != nil {
		cardRaw, _ := json.Marshal(newResultCard)
		_, err = tx.Exec(ctx, `
			UPDATE messages
			SET status = $1, actions = $2, result_card = $3, updated_at = $4
			WHERE id = $5 AND business_id = $6
		`, string(msgStatus), nullableBytes(updatedActionsRaw), cardRaw, now, messageID, businessID)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE messages
			SET status = $1, actions = $2, updated_at = $3
			WHERE id = $4 AND business_id = $5
		`, string(msgStatus), nullableBytes(updatedActionsRaw), now, messageID, businessID)
	}
	if err != nil {
		return fmt.Errorf("update message actions: %w", err)
	}
	return nil
}

func hashValues(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func nullableBytes(b []byte) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return b
}
