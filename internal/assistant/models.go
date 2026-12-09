package assistant

import (
	"encoding/json"
	"errors"
	"time"
)

// Sentinel errors returned by the assistant domain, policy, tools, and persistence layers.
var (
	ErrConversationNotFound       = errors.New("conversation not found or inaccessible")
	ErrMessageNotFound            = errors.New("message not found in this conversation")
	ErrConfirmationNotFound       = errors.New("assistant action not found or inaccessible")
	ErrConfirmationForbidden      = errors.New("only the user who initiated this action may confirm or cancel it")
	ErrConfirmationAlreadyHandled = errors.New("assistant action was already confirmed")
	ErrConfirmationCancelled      = errors.New("assistant action was already cancelled")
	ErrConfirmationExpired        = errors.New("assistant action confirmation has expired")
	ErrInvalidActionState         = errors.New("assistant action cannot transition from its current state")
	ErrVersionConflict            = errors.New("underlying business record changed since preview; request a new preview")
	ErrIdempotencyConflict        = errors.New("idempotency key was reused with different request parameters")
	ErrInvalidIdempotencyKey      = errors.New("Idempotency-Key header must be 1 to 128 characters")
	ErrInvalidQueryParameter      = errors.New("invalid query parameter")
	ErrRateLimited                = errors.New("assistant rate limit exceeded; retry shortly")
	ErrQuotaExceeded              = errors.New("monthly AI assistant usage limit reached")
	ErrProviderUnavailable        = errors.New("AI assistant provider is temporarily unavailable")
	ErrToolUnauthorized           = errors.New("you do not have permission to run this assistant tool")
	ErrToolValidationFailed       = errors.New("assistant tool arguments failed validation")
	ErrUnknownTool                = errors.New("assistant tool is not allowlisted")
	ErrDomainExecutionFailed      = errors.New("domain execution failed")
)

type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	RoleTool      MessageRole = "tool"
)

type MessageStatus string

const (
	StatusSending              MessageStatus = "sending"
	StatusThinking             MessageStatus = "thinking"
	StatusToolRunning          MessageStatus = "tool_running"
	StatusConfirmationRequired MessageStatus = "confirmation_required"
	StatusSuccess              MessageStatus = "success"
	StatusFailed               MessageStatus = "failed"
	StatusUsageLimitReached    MessageStatus = "usage_limit_reached"
)

type ActionType string

const (
	ActionConfirm    ActionType = "confirm"
	ActionEdit       ActionType = "edit"
	ActionCancel     ActionType = "cancel"
	ActionNavigate   ActionType = "navigate"
	ActionRegenerate ActionType = "regenerate"
	ActionCopy       ActionType = "copy"
)

type ResultCardType string

const (
	ResultInvoice   ResultCardType = "invoice"
	ResultAnalytics ResultCardType = "analytics"
	ResultInventory ResultCardType = "inventory"
	ResultCustomer  ResultCardType = "customer"
	ResultPayment   ResultCardType = "payment"
	ResultOrder     ResultCardType = "order"
)

type ToolMode string

const (
	ToolModeRead  ToolMode = "read"
	ToolModeWrite ToolMode = "write"
)

type AuthorizationStatus string

const (
	AuthAllowed          AuthorizationStatus = "allowed"
	AuthDenied           AuthorizationStatus = "denied"
	AuthValidationFailed AuthorizationStatus = "validation_failed"
)

type ConfirmationStatus string

const (
	ConfirmNotRequired ConfirmationStatus = "not_required"
	ConfirmPending     ConfirmationStatus = "pending"
	ConfirmConfirmed   ConfirmationStatus = "confirmed"
	ConfirmCancelled   ConfirmationStatus = "cancelled"
	ConfirmExpired     ConfirmationStatus = "expired"
	ConfirmFailed      ConfirmationStatus = "failed"
)

type ToolExecutionStatus string

const (
	ToolExecPending   ToolExecutionStatus = "pending"
	ToolExecCompleted ToolExecutionStatus = "completed"
	ToolExecPreviewed ToolExecutionStatus = "previewed"
	ToolExecDenied    ToolExecutionStatus = "denied"
	ToolExecFailed    ToolExecutionStatus = "failed"
)

type SSEEventType string

const (
	EventMessageStarted   SSEEventType = "message.started"
	EventTextDelta        SSEEventType = "text.delta"
	EventToolStarted      SSEEventType = "tool.started"
	EventToolPreview      SSEEventType = "tool.preview"
	EventConfirmationReq  SSEEventType = "confirmation.required"
	EventToolCompleted    SSEEventType = "tool.completed"
	EventMessageCompleted SSEEventType = "message.completed"
	EventError            SSEEventType = "error"
)

type AIAction struct {
	ID                   string     `json:"id"`
	Label                string     `json:"label"`
	Type                 ActionType `json:"type"`
	Href                 *string    `json:"href,omitempty"`
	RequiresConfirmation bool       `json:"requiresConfirmation,omitempty"`
	ActionID             *string    `json:"actionId,omitempty"`
	Status               *string    `json:"status,omitempty"`
	ExpiresAt            *time.Time `json:"expiresAt,omitempty"`
}

type AIResultCardField struct {
	Label string `json:"label"`
	Value any    `json:"value"`
}

type AIResultCard struct {
	Type            ResultCardType      `json:"type"`
	Title           string              `json:"title"`
	Summary         string              `json:"summary"`
	RelatedEntityID *string             `json:"relatedEntityId,omitempty"`
	Fields          []AIResultCardField `json:"fields"`
}

type AssistantToolCallSummary struct {
	ID                  string              `json:"id"`
	ToolName            string              `json:"toolName"`
	Mode                ToolMode            `json:"mode"`
	AuthorizationStatus AuthorizationStatus `json:"authorizationStatus"`
	ConfirmationStatus  ConfirmationStatus  `json:"confirmationStatus"`
	ExecutionStatus     ToolExecutionStatus `json:"executionStatus"`
	DurationMs          int                 `json:"durationMs"`
	ErrorCode           *string             `json:"errorCode"`
	CreatedAt           time.Time           `json:"createdAt"`
}

type VersionSnapshot struct {
	Inventory map[string]int `json:"inventory,omitempty"`
	Invoices  map[string]int `json:"invoices,omitempty"`
	Orders    map[string]int `json:"orders,omitempty"`
}

type AssistantConfirmation struct {
	ID               string             `json:"id"`
	BusinessID       string             `json:"-"`
	UserID           string             `json:"-"`
	ConversationID   string             `json:"conversationId"`
	MessageID        string             `json:"messageId"`
	ToolCallID       string             `json:"-"`
	ToolName         string             `json:"toolName"`
	ArgumentsJSON    json.RawMessage    `json:"-"`
	ArgumentsHash    string             `json:"-"`
	EntityType       *string            `json:"entityType"`
	EntityID         *string            `json:"entityId"`
	ExpectedVersion  *int               `json:"expectedVersion"`
	VersionSnapshot  VersionSnapshot    `json:"-"`
	Summary          string             `json:"summary"`
	PreviewCard      AIResultCard       `json:"previewCard"`
	Status           ConfirmationStatus `json:"status"`
	ExpiresAt        time.Time          `json:"expiresAt"`
	ConfirmedAt      *time.Time         `json:"confirmedAt"`
	CancelledAt      *time.Time         `json:"cancelledAt"`
	ResultEntityType *string            `json:"resultEntityType"`
	ResultEntityID   *string            `json:"resultEntityId"`
	ResultCard       *AIResultCard      `json:"resultCard"`
	ResultPayload    json.RawMessage    `json:"-"`
	FailureReason    *string            `json:"failureReason"`
	CreatedAt        time.Time          `json:"createdAt"`
	UpdatedAt        time.Time          `json:"updatedAt"`
}

type AIMessage struct {
	ID                  string                     `json:"id"`
	ConversationID      string                     `json:"conversationId"`
	Role                MessageRole                `json:"role"`
	Content             string                     `json:"content"`
	Status              MessageStatus              `json:"status"`
	Timestamp           time.Time                  `json:"timestamp"`
	Model               *string                    `json:"model"`
	ProviderRequestID   *string                    `json:"providerRequestId"`
	InputTokens         int                        `json:"inputTokens"`
	OutputTokens        int                        `json:"outputTokens"`
	EstimatedCostMicros int64                      `json:"estimatedCostMicros"`
	LatencyMs           int                        `json:"latencyMs"`
	ToolCount           int                        `json:"toolCount"`
	Actions             []AIAction                 `json:"actions,omitempty"`
	ResultCard          *AIResultCard              `json:"resultCard"`
	ToolCalls           []AssistantToolCallSummary `json:"toolCalls,omitempty"`
	Feedback            *string                    `json:"feedback"`
	ErrorCode           *string                    `json:"errorCode"`
	ErrorMessage        *string                    `json:"errorMessage"`
}

type AIConversationSummary struct {
	ID            string     `json:"id"`
	BusinessID    string     `json:"businessId"`
	UserID        string     `json:"userId"`
	Title         string     `json:"title"`
	Model         string     `json:"model"`
	LastMessageAt *time.Time `json:"lastMessageAt"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	ArchivedAt    *time.Time `json:"archivedAt"`
}

type AIConversation struct {
	ID            string                  `json:"id"`
	BusinessID    string                  `json:"businessId"`
	UserID        string                  `json:"userId"`
	Title         string                  `json:"title"`
	Model         string                  `json:"model"`
	LastMessageAt *time.Time              `json:"lastMessageAt"`
	Messages      []AIMessage             `json:"messages"`
	Confirmations []AssistantConfirmation `json:"confirmations"`
	Usage         *AssistantUsage         `json:"usage,omitempty"`
	CreatedAt     time.Time               `json:"createdAt"`
	UpdatedAt     time.Time               `json:"updatedAt"`
	ArchivedAt    *time.Time              `json:"archivedAt"`
}

type AssistantUsage struct {
	BusinessID          string     `json:"businessId"`
	PeriodKey           string     `json:"periodKey"`
	PeriodStart         time.Time  `json:"periodStart"`
	PeriodEnd           time.Time  `json:"periodEnd"`
	PlanKey             string     `json:"planKey"`
	ActionLimit         int        `json:"actionLimit"`
	ActionsUsed         int        `json:"actionsUsed"`
	RemainingActions    int        `json:"remainingActions"`
	CallsCount          int        `json:"callsCount"`
	InputTokens         int64      `json:"inputTokens"`
	OutputTokens        int64      `json:"outputTokens"`
	EstimatedCostMicros int64      `json:"estimatedCostMicros"`
	ToolCallsCount      int        `json:"toolCallsCount"`
	ErrorsCount         int        `json:"errorsCount"`
	LastErrorAt         *time.Time `json:"lastErrorAt"`
}

type AssistantActionExecutionResult struct {
	Action     AssistantConfirmation `json:"action"`
	ResultCard *AIResultCard         `json:"resultCard"`
	EntityType *string               `json:"entityType"`
	EntityID   *string               `json:"entityId"`
}

type CreateConversationInput struct {
	Title *string `json:"title,omitempty"`
}

type ListConversationsQuery struct {
	Query  string
	Limit  int
	Cursor string
}

type SendMessageInput struct {
	Content             string  `json:"content"`
	BusinessDataEnabled *bool   `json:"businessDataEnabled,omitempty"`
	IdempotencyKey      *string `json:"-"`
}

type UpdateMessageFeedbackInput struct {
	Feedback *string `json:"feedback"`
}

type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

type DomainError struct {
	HTTPStatus int
	Code       string
	Message    string
	Err        error
}

func (e *DomainError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *DomainError) Unwrap() error {
	return e.Err
}

type SSEEvent struct {
	ID   string       `json:"id"`
	Type SSEEventType `json:"type"`
	Data any          `json:"data"`
}

type StreamSink interface {
	Send(event SSEEvent) error
}
