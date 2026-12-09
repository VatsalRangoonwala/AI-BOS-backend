package assistant_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/assistant"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// --- In-memory stub store and domain services for deterministic unit & eval tests ---

type memStore struct {
	mu            sync.Mutex
	conversations map[string]*assistant.AIConversation
	confirmations map[string]*assistant.AssistantConfirmation
	usage         map[string]*assistant.AssistantUsage
	idempotency   map[string]memIdemEntry
	actionIdem    map[string]assistant.AssistantActionExecutionResult
}

type memIdemEntry struct {
	hash   string
	events []assistant.SSEEvent
}

func newMemStore() *memStore {
	return &memStore{
		conversations: make(map[string]*assistant.AIConversation),
		confirmations: make(map[string]*assistant.AssistantConfirmation),
		usage:         make(map[string]*assistant.AssistantUsage),
		idempotency:   make(map[string]memIdemEntry),
		actionIdem:    make(map[string]assistant.AssistantActionExecutionResult),
	}
}

func (s *memStore) CreateConversation(_ context.Context, businessID, userID, title, model string, _ assistant.RequestMeta) (*assistant.AIConversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	conv := &assistant.AIConversation{
		ID:            uuid.NewString(),
		BusinessID:    businessID,
		UserID:        userID,
		Title:         assistant.TruncateForTitle(title, 160),
		Model:         model,
		Messages:      []assistant.AIMessage{},
		Confirmations: []assistant.AssistantConfirmation{},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	s.conversations[conv.ID] = conv
	cp := *conv
	return &cp, nil
}

func (s *memStore) ListConversations(_ context.Context, businessID, userID string, q assistant.ListConversationsQuery) ([]assistant.AIConversationSummary, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []assistant.AIConversationSummary
	for _, c := range s.conversations {
		if c.BusinessID != businessID || c.UserID != userID || c.ArchivedAt != nil {
			continue
		}
		if q.Query != "" && !strings.Contains(strings.ToLower(c.Title), strings.ToLower(q.Query)) {
			continue
		}
		out = append(out, assistant.AIConversationSummary{
			ID:            c.ID,
			BusinessID:    c.BusinessID,
			UserID:        c.UserID,
			Title:         c.Title,
			Model:         c.Model,
			LastMessageAt: c.LastMessageAt,
			CreatedAt:     c.CreatedAt,
			UpdatedAt:     c.UpdatedAt,
		})
	}
	return out, "", nil
}

func (s *memStore) GetConversation(_ context.Context, businessID, userID, conversationID string) (*assistant.AIConversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conversations[conversationID]
	if !ok || c.BusinessID != businessID || c.UserID != userID || c.ArchivedAt != nil {
		return nil, assistant.ErrConversationNotFound
	}
	cp := *c
	cp.Messages = append([]assistant.AIMessage(nil), c.Messages...)
	cp.Confirmations = nil
	for _, conf := range s.confirmations {
		if conf.BusinessID == businessID && conf.UserID == userID && conf.ConversationID == conversationID {
			if conf.Status == assistant.ConfirmPending && !conf.ExpiresAt.After(time.Now().UTC()) {
				conf.Status = assistant.ConfirmExpired
			}
			cp.Confirmations = append(cp.Confirmations, *conf)
		}
	}
	return &cp, nil
}

func (s *memStore) ArchiveConversation(_ context.Context, businessID, userID, conversationID string, _ assistant.RequestMeta) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conversations[conversationID]
	if !ok || c.BusinessID != businessID || c.UserID != userID || c.ArchivedAt != nil {
		return time.Time{}, assistant.ErrConversationNotFound
	}
	now := time.Now().UTC()
	c.ArchivedAt = &now
	return now, nil
}

func (s *memStore) UpdateMessageFeedback(_ context.Context, businessID, userID, conversationID, messageID string, feedback *string) (*assistant.AIMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conversations[conversationID]
	if !ok || c.BusinessID != businessID || c.UserID != userID || c.ArchivedAt != nil {
		return nil, assistant.ErrMessageNotFound
	}
	for i := range c.Messages {
		if c.Messages[i].ID == messageID && c.Messages[i].Role == assistant.RoleAssistant {
			c.Messages[i].Feedback = feedback
			cp := c.Messages[i]
			return &cp, nil
		}
	}
	return nil, assistant.ErrMessageNotFound
}

func (s *memStore) EnsureAndGetUsage(_ context.Context, businessID string, quota assistant.PlanQuota, now time.Time) (*assistant.AssistantUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, start, end := assistant.CurrentPeriodWindow(now)
	u, ok := s.usage[businessID+":"+key]
	if !ok {
		u = &assistant.AssistantUsage{
			BusinessID:  businessID,
			PeriodKey:   key,
			PeriodStart: start,
			PeriodEnd:   end,
		}
		s.usage[businessID+":"+key] = u
	}
	u.PlanKey = quota.PlanKey
	u.ActionLimit = quota.ActionLimit
	u.RemainingActions = max(0, u.ActionLimit-u.ActionsUsed)
	cp := *u
	return &cp, nil
}

func (s *memStore) ReserveActionSlot(ctx context.Context, businessID string, quota assistant.PlanQuota, now time.Time) (*assistant.AssistantUsage, error) {
	u, err := s.EnsureAndGetUsage(ctx, businessID, quota, now)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, _, _ := assistant.CurrentPeriodWindow(now)
	stored := s.usage[businessID+":"+key]
	if quota.CostCapMicros > 0 && stored.EstimatedCostMicros >= quota.CostCapMicros {
		return u, assistant.ErrQuotaExceeded
	}
	if stored.ActionsUsed >= stored.ActionLimit {
		return u, assistant.ErrQuotaExceeded
	}
	stored.ActionsUsed++
	stored.RemainingActions = max(0, stored.ActionLimit-stored.ActionsUsed)
	cp := *stored
	return &cp, nil
}

func (s *memStore) ReleaseReservedActionAndRecordError(_ context.Context, businessID string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, _, _ := assistant.CurrentPeriodWindow(now)
	if stored, ok := s.usage[businessID+":"+key]; ok {
		if stored.ActionsUsed > 0 {
			stored.ActionsUsed--
		}
		stored.ErrorsCount++
		t := now
		stored.LastErrorAt = &t
		stored.RemainingActions = max(0, stored.ActionLimit-stored.ActionsUsed)
	}
}

func (s *memStore) RecordTurnTelemetry(_ context.Context, businessID string, now time.Time, callsCount, inputTokens, outputTokens int, costMicros int64, toolCallsCount, _ int) (*assistant.AssistantUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, _, _ := assistant.CurrentPeriodWindow(now)
	stored := s.usage[businessID+":"+key]
	stored.CallsCount += callsCount
	stored.InputTokens += int64(inputTokens)
	stored.OutputTokens += int64(outputTokens)
	stored.EstimatedCostMicros += costMicros
	stored.ToolCallsCount += toolCallsCount
	stored.RemainingActions = max(0, stored.ActionLimit-stored.ActionsUsed)
	cp := *stored
	return &cp, nil
}

func (s *memStore) CheckMessageIdempotency(_ context.Context, businessID, conversationID, key, reqHash string) ([]assistant.SSEEvent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.idempotency[businessID+":"+conversationID+":"+key]
	if !ok {
		return nil, false, nil
	}
	if entry.hash != reqHash {
		return nil, false, assistant.ErrIdempotencyConflict
	}
	return entry.events, true, nil
}

func (s *memStore) SaveMessageIdempotency(_ context.Context, businessID, _, conversationID, key, reqHash string, events []assistant.SSEEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idempotency[businessID+":"+conversationID+":"+key] = memIdemEntry{hash: reqHash, events: events}
	return nil
}

func (s *memStore) CreateUserAndPendingAssistantMessages(_ context.Context, businessID, userID, conversationID, content, model string, _ *string, _ string, updateTitle bool) (assistant.AIMessage, assistant.AIMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conversations[conversationID]
	if !ok || c.BusinessID != businessID || c.UserID != userID {
		return assistant.AIMessage{}, assistant.AIMessage{}, assistant.ErrConversationNotFound
	}
	now := time.Now().UTC()
	uMsg := assistant.AIMessage{
		ID:             uuid.NewString(),
		ConversationID: conversationID,
		Role:           assistant.RoleUser,
		Content:        content,
		Status:         assistant.StatusSuccess,
		Timestamp:      now,
	}
	mCopy := model
	aMsg := assistant.AIMessage{
		ID:             uuid.NewString(),
		ConversationID: conversationID,
		Role:           assistant.RoleAssistant,
		Status:         assistant.StatusThinking,
		Timestamp:      now.Add(time.Millisecond),
		Model:          &mCopy,
	}
	c.Messages = append(c.Messages, uMsg, aMsg)
	if updateTitle {
		c.Title = assistant.TruncateForTitle(content, 80)
	}
	c.LastMessageAt = &aMsg.Timestamp
	return uMsg, aMsg, nil
}

func (s *memStore) RecordToolCallAndOptionalConfirmation(_ context.Context, tc assistant.PersistedToolCallInput, preview *assistant.ToolPreviewData, confirmTTL time.Duration) (*assistant.AssistantToolCallSummary, *assistant.AssistantConfirmation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	id := uuid.NewString()
	summary := &assistant.AssistantToolCallSummary{
		ID:                  id,
		ToolName:            tc.ToolName,
		Mode:                tc.Mode,
		AuthorizationStatus: tc.AuthorizationStatus,
		ConfirmationStatus:  tc.ConfirmationStatus,
		ExecutionStatus:     tc.ExecutionStatus,
		DurationMs:          tc.DurationMs,
		ErrorCode:           tc.ErrorCode,
		CreatedAt:           now,
	}
	var conf *assistant.AssistantConfirmation
	if preview != nil {
		conf = &assistant.AssistantConfirmation{
			ID:              uuid.NewString(),
			BusinessID:      tc.BusinessID,
			UserID:          tc.UserID,
			ConversationID:  tc.ConversationID,
			MessageID:       tc.MessageID,
			ToolCallID:      id,
			ToolName:        tc.ToolName,
			ArgumentsJSON:   preview.CanonicalArgs,
			ArgumentsHash:   preview.ArgumentsHash,
			EntityType:      preview.EntityType,
			EntityID:        preview.EntityID,
			ExpectedVersion: preview.ExpectedVersion,
			VersionSnapshot: preview.VersionSnapshot,
			Summary:         preview.Summary,
			PreviewCard:     preview.PreviewCard,
			Status:          assistant.ConfirmPending,
			ExpiresAt:       now.Add(confirmTTL),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		s.confirmations[conf.ID] = conf
	}
	return summary, conf, nil
}

func (s *memStore) FinalizeAssistantMessage(_ context.Context, businessID, _, conversationID string, msg *assistant.AIMessage, _ assistant.RequestMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conversations[conversationID]
	if !ok || c.BusinessID != businessID {
		return assistant.ErrConversationNotFound
	}
	for i := range c.Messages {
		if c.Messages[i].ID == msg.ID {
			c.Messages[i] = *msg
			break
		}
	}
	return nil
}

func (s *memStore) ClaimConfirmationForExecution(_ context.Context, businessID, userID, actionID string, idempotencyKey *string) (*assistant.AssistantConfirmation, *assistant.AssistantActionExecutionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idempotencyKey != nil && *idempotencyKey != "" {
		if replay, ok := s.actionIdem[businessID+":"+actionID+":"+*idempotencyKey]; ok {
			cp := replay
			return nil, &cp, nil
		}
	}
	c, ok := s.confirmations[actionID]
	if !ok || c.BusinessID != businessID {
		return nil, nil, assistant.ErrConfirmationNotFound
	}
	if c.UserID != userID {
		return nil, nil, assistant.ErrConfirmationForbidden
	}
	switch c.Status {
	case assistant.ConfirmConfirmed:
		return nil, nil, assistant.ErrConfirmationAlreadyHandled
	case assistant.ConfirmCancelled:
		return nil, nil, assistant.ErrConfirmationCancelled
	case assistant.ConfirmExpired:
		return nil, nil, assistant.ErrConfirmationExpired
	case assistant.ConfirmPending:
	default:
		return nil, nil, assistant.ErrInvalidActionState
	}
	if !c.ExpiresAt.After(time.Now().UTC()) {
		c.Status = assistant.ConfirmExpired
		return nil, nil, assistant.ErrConfirmationExpired
	}
	c.Status = "executing"
	cp := *c
	return &cp, nil, nil
}

func (s *memStore) CompleteConfirmationSuccess(_ context.Context, conf assistant.AssistantConfirmation, execRes assistant.AssistantActionExecutionResult, idempotencyKey *string, _ assistant.RequestMeta) (assistant.AssistantActionExecutionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	stored := s.confirmations[conf.ID]
	stored.Status = assistant.ConfirmConfirmed
	stored.ConfirmedAt = &now
	stored.UpdatedAt = now
	stored.ResultEntityType = execRes.EntityType
	stored.ResultEntityID = execRes.EntityID
	stored.ResultCard = execRes.ResultCard
	execRes.Action = *stored
	if idempotencyKey != nil && *idempotencyKey != "" {
		s.actionIdem[conf.BusinessID+":"+conf.ID+":"+*idempotencyKey] = execRes
	}
	return execRes, nil
}

func (s *memStore) CompleteConfirmationFailure(_ context.Context, conf assistant.AssistantConfirmation, targetStatus assistant.ConfirmationStatus, reason string, _ assistant.RequestMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored, ok := s.confirmations[conf.ID]; ok {
		stored.Status = targetStatus
		stored.FailureReason = &reason
	}
	return nil
}

func (s *memStore) CancelConfirmation(_ context.Context, businessID, userID, actionID string, _ assistant.RequestMeta) (*assistant.AssistantActionExecutionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.confirmations[actionID]
	if !ok || c.BusinessID != businessID {
		return nil, assistant.ErrConfirmationNotFound
	}
	if c.UserID != userID {
		return nil, assistant.ErrConfirmationForbidden
	}
	if c.Status == assistant.ConfirmConfirmed {
		return nil, assistant.ErrConfirmationAlreadyHandled
	}
	if c.Status == assistant.ConfirmCancelled {
		return nil, assistant.ErrConfirmationCancelled
	}
	now := time.Now().UTC()
	c.Status = assistant.ConfirmCancelled
	c.CancelledAt = &now
	return &assistant.AssistantActionExecutionResult{Action: *c}, nil
}

type fakeDomains struct {
	mu               sync.Mutex
	role             string
	customers        []customers.Customer
	products         []catalog.Product
	invBalances      map[string]*catalog.InventoryBalance
	invoices         map[string]*invoices.Invoice
	orders           map[string]*orders.Order
	createdInvoices  int
	createdOrders    int
	recordedPayments int
	stockAdjustments int
	remindersCreated int
	invalidatedCount int
}

func newFakeDomains(bizID string) *fakeDomains {
	custID := "11111111-1111-4111-8111-111111111111"
	prodID := "22222222-2222-4222-8222-222222222222"
	invID := "33333333-3333-4333-8333-333333333333"
	phone := "+919876543210"
	email := "rahul@example.com"
	return &fakeDomains{
		role: "owner",
		customers: []customers.Customer{
			{ID: custID, BusinessID: bizID, Name: "Rahul Sharma", Phone: &phone, Email: &email, TotalBilledMinor: 299800, OutstandingMinor: 150000},
		},
		products: []catalog.Product{
			{ID: prodID, BusinessID: bizID, Name: "boAt Earphones", SKU: "BOAT-01", Unit: "pcs", SalePriceMinor: 149900, CostPriceMinor: 90000, Currency: "INR", ReorderLevel: 5, OnHand: 12, Reserved: 2},
		},
		invBalances: map[string]*catalog.InventoryBalance{
			prodID: {BusinessID: bizID, ProductID: prodID, OnHand: 12, Reserved: 2, Version: 1},
		},
		invoices: map[string]*invoices.Invoice{
			invID: {
				ID: invID, BusinessID: bizID, CustomerID: custID, InvoiceNumber: "INV-1001",
				Status: invoices.StatusSent, TotalMinor: 299800, AmountPaidMinor: 0, BalanceDueMinor: 299800,
				Currency: "INR", DueDate: time.Now().UTC().Add(7 * 24 * time.Hour), Version: 1,
			},
		},
		orders: map[string]*orders.Order{},
	}
}

func (f *fakeDomains) GetBusiness(_ context.Context, businessID, _ string) (*businesses.Business, string, error) {
	return &businesses.Business{ID: businessID, Name: "Sharma Electronics", Currency: "INR", Timezone: "Asia/Kolkata"}, f.role, nil
}
func (f *fakeDomains) ListCustomers(_ context.Context, _ string, q customers.ListCustomersQuery) ([]customers.Customer, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []customers.Customer
	for _, c := range f.customers {
		if q.Query == "" || strings.Contains(strings.ToLower(c.Name), strings.ToLower(q.Query)) {
			out = append(out, c)
		}
	}
	return out, "", nil
}
func (f *fakeDomains) GetCustomer(_ context.Context, _, customerID string) (*customers.Customer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.customers {
		if f.customers[i].ID == customerID {
			cp := f.customers[i]
			return &cp, nil
		}
	}
	return nil, customers.ErrCustomerNotFound
}
func (f *fakeDomains) GetCustomerLedger(_ context.Context, _, customerID string, _ int) (*customers.CustomerLedgerSummary, error) {
	return &customers.CustomerLedgerSummary{CustomerID: customerID, TotalBilledMinor: 299800, TotalPaidMinor: 149800, OutstandingMinor: 150000, OverdueMinor: 0, Currency: "INR"}, nil
}
func (f *fakeDomains) ListProducts(_ context.Context, _ string, q catalog.ListProductsQuery) ([]catalog.Product, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []catalog.Product
	for _, p := range f.products {
		if q.Query == "" || strings.Contains(strings.ToLower(p.Name), strings.ToLower(q.Query)) {
			out = append(out, p)
		}
	}
	return out, "", nil
}
func (f *fakeDomains) GetProduct(_ context.Context, _, productID string) (*catalog.Product, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.products {
		if f.products[i].ID == productID {
			cp := f.products[i]
			return &cp, nil
		}
	}
	return nil, catalog.ErrProductNotFound
}
func (f *fakeDomains) ListInventory(_ context.Context, _ string, _ catalog.ListInventoryQuery) ([]catalog.ProductInventoryItem, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []catalog.ProductInventoryItem
	for _, p := range f.products {
		b := f.invBalances[p.ID]
		avail := b.OnHand - b.Reserved
		out = append(out, catalog.ProductInventoryItem{
			ProductID: p.ID, ProductName: p.Name, SKU: p.SKU, Unit: p.Unit,
			OnHand: b.OnHand, Reserved: b.Reserved, Available: avail, ReorderLevel: p.ReorderLevel, IsLowStock: avail <= p.ReorderLevel,
		})
	}
	return out, "", nil
}
func (f *fakeDomains) GetInventoryBalance(_ context.Context, _, productID string) (*catalog.InventoryBalance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.invBalances[productID]
	if !ok {
		return nil, catalog.ErrProductNotFound
	}
	cp := *b
	return &cp, nil
}
func (f *fakeDomains) RecordStockAdjustment(_ context.Context, businessID, _ string, in catalog.StockAdjustmentInput, _ catalog.RequestMeta) (*catalog.StockMovement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.invBalances[in.ProductID]
	b.OnHand += in.Quantity
	b.Version++
	f.stockAdjustments++
	return &catalog.StockMovement{ID: uuid.NewString(), BusinessID: businessID, ProductID: in.ProductID, Quantity: in.Quantity, MovementType: in.MovementType}, nil
}
func (f *fakeDomains) ListOrders(_ context.Context, _ string, _ orders.ListOrdersQuery) ([]orders.Order, string, error) {
	return []orders.Order{}, "", nil
}
func (f *fakeDomains) GetOrder(_ context.Context, _, orderID string) (*orders.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[orderID]
	if !ok {
		return nil, orders.ErrOrderNotFound
	}
	cp := *o
	return &cp, nil
}
func (f *fakeDomains) CreateOrder(_ context.Context, businessID, _ string, in orders.CreateOrderInput, _ orders.RequestMeta) (*orders.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdOrders++
	ord := &orders.Order{ID: uuid.NewString(), BusinessID: businessID, CustomerID: in.CustomerID, OrderNumber: "ORD-1001", Status: orders.StatusDraft, TotalMinor: 299800, Currency: "INR", Version: 1}
	f.orders[ord.ID] = ord
	return ord, nil
}
func (f *fakeDomains) ConfirmOrder(_ context.Context, _, orderID, _ string, _ orders.TransitionOrderInput, _ orders.RequestMeta) (*orders.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.orders[orderID]
	o.Status = orders.StatusConfirmed
	o.Version++
	return o, nil
}
func (f *fakeDomains) ListInvoices(_ context.Context, _ string, _ invoices.ListInvoicesQuery) ([]invoices.Invoice, string, error) {
	return nil, "", nil
}
func (f *fakeDomains) GetInvoice(_ context.Context, _, invoiceID string) (*invoices.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.invoices[invoiceID]
	if !ok {
		return nil, invoices.ErrInvoiceNotFound
	}
	cp := *inv
	return &cp, nil
}
func (f *fakeDomains) CreateInvoice(_ context.Context, businessID, _ string, in invoices.CreateInvoiceInput, _ invoices.RequestMeta) (*invoices.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdInvoices++
	inv := &invoices.Invoice{
		ID: uuid.NewString(), BusinessID: businessID, CustomerID: in.CustomerID, InvoiceNumber: fmt.Sprintf("INV-%d", 1000+f.createdInvoices),
		Status: invoices.StatusDraft, TotalMinor: 299800, BalanceDueMinor: 299800, Currency: "INR", DueDate: time.Now().UTC().Add(7 * 24 * time.Hour), Version: 1,
	}
	f.invoices[inv.ID] = inv
	return inv, nil
}
func (f *fakeDomains) IssueInvoice(_ context.Context, _, invoiceID, _ string, _ invoices.TransitionInvoiceInput, _ invoices.RequestMeta) (*invoices.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv := f.invoices[invoiceID]
	inv.Status = invoices.StatusSent
	inv.Version++
	return inv, nil
}
func (f *fakeDomains) RecordPayment(_ context.Context, businessID, _ string, in payments.CreatePaymentInput, _ payments.RequestMeta) (*payments.Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordedPayments++
	return &payments.Payment{ID: uuid.NewString(), BusinessID: businessID, CustomerID: in.CustomerID, PaymentNumber: "PAY-1001", Method: in.Method, Status: payments.StatusCompleted, AmountMinor: in.AmountMinor, AllocatedMinor: in.AmountMinor, Currency: "INR"}, nil
}
func (f *fakeDomains) CreateReminder(_ context.Context, businessID, _ string, in payments.CreateReminderInput, _ payments.RequestMeta) (*payments.PaymentReminder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remindersCreated++
	return &payments.PaymentReminder{ID: uuid.NewString(), BusinessID: businessID, InvoiceID: in.InvoiceID, Channel: in.Channel, Status: payments.ReminderScheduled}, nil
}
func (f *fakeDomains) GetDashboardSummary(_ context.Context, businessID, _, _ string) (*analytics.DashboardSummary, error) {
	return &analytics.DashboardSummary{
		BusinessID:          businessID,
		Currency:            "INR",
		GrossSalesMinor:     1688300,
		CollectedMinor:      849300,
		OutstandingMinor:    839000,
		OverdueMinor:        359800,
		OverdueInvoiceCount: 1,
		SalesGrowthPercent:  12.4,
		TotalOrders:         5,
	}, nil
}
func (f *fakeDomains) GetSalesAnalytics(_ context.Context, businessID string, g analytics.Granularity, _, _ string) (*analytics.SalesAnalytics, error) {
	return &analytics.SalesAnalytics{BusinessID: businessID, Currency: "INR", Granularity: g, GrossSalesMinor: 1688300}, nil
}
func (f *fakeDomains) GetInventoryAnalytics(_ context.Context, businessID, _, _ string, _ int) (*analytics.InventoryAnalytics, error) {
	return &analytics.InventoryAnalytics{BusinessID: businessID, Currency: "INR", LowStockCount: 1, OutOfStockCount: 0, RetailValueMinor: 3681200}, nil
}
func (f *fakeDomains) GetCustomerAnalytics(_ context.Context, businessID, _, _ string, _ int) (*analytics.CustomerAnalytics, error) {
	return &analytics.CustomerAnalytics{BusinessID: businessID, Currency: "INR"}, nil
}
func (f *fakeDomains) GetPreferences(_ context.Context, businessID string) (*notifications.NotificationPreferences, error) {
	return &notifications.NotificationPreferences{BusinessID: businessID, EmailEnabled: true}, nil
}
func (f *fakeDomains) InvalidateBusiness(_ context.Context, _ string) {
	f.mu.Lock()
	f.invalidatedCount++
	f.mu.Unlock()
}

func (f *fakeDomains) deps() assistant.DomainDependencies {
	return assistant.DomainDependencies{
		Businesses:    f,
		Customers:     f,
		Catalog:       f,
		Orders:        f,
		Invoices:      f,
		Payments:      f,
		Analytics:     f,
		Notifications: f,
	}
}

type scriptedModelClient struct {
	fn func(ctx context.Context, req assistant.ModelRequest, onDelta func(string) error) (assistant.ModelResponse, error)
}

func (s scriptedModelClient) StreamTurn(ctx context.Context, req assistant.ModelRequest, onDelta func(string) error) (assistant.ModelResponse, error) {
	return s.fn(ctx, req, onDelta)
}

func TestOpenAIResponsesClientSSEAndRetry(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test-secret" {
			t.Fatalf("unexpected Authorization header %q", got)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"temporarily busy"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		events := []string{
			`event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-4.1-mini"}}` + "\n\n",
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"Hello "}` + "\n\n",
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"Rahul"}` + "\n\n",
			`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"get_sales_summary","arguments":"{\"granularity\":\"day\"}"}}` + "\n\n",
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-4.1-mini","usage":{"input_tokens":120,"output_tokens":40}}}` + "\n\n",
		}
		for _, ev := range events {
			_, _ = w.Write([]byte(ev))
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := assistant.NewOpenAIResponsesClient(srv.URL, "sk-test-secret", 5*time.Second, srv.Client())
	var deltas []string
	resp, err := client.StreamTurn(context.Background(), assistant.ModelRequest{
		Model: "gpt-4.1-mini",
		Input: []assistant.InputItem{{Type: "message", Role: "user", Content: "Show sales"}},
	}, func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamTurn() error = %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (1 transient retry)", attempts.Load())
	}
	if resp.ResponseID != "resp_1" || resp.InputTokens != 120 || resp.OutputTokens != 40 {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}
	if strings.Join(deltas, "") != "Hello Rahul" {
		t.Fatalf("deltas = %v", deltas)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != assistant.ToolGetSalesSummary {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
}

func TestCircuitBreakerAndPromptPrivacy(t *testing.T) {
	t.Parallel()

	cb := assistant.NewCircuitBreaker(2, 200*time.Millisecond, nil)
	ctx := context.Background()
	if cb.IsOpen(ctx) {
		t.Fatal("expected circuit initially closed")
	}
	cb.RecordFailure(ctx)
	if cb.IsOpen(ctx) {
		t.Fatal("expected circuit closed after 1 failure")
	}
	cb.RecordFailure(ctx)
	if !cb.IsOpen(ctx) {
		t.Fatal("expected circuit open after 2 failures")
	}
	cb.RecordSuccess(ctx)
	if cb.IsOpen(ctx) {
		t.Fatal("expected circuit closed after RecordSuccess")
	}

	pb := assistant.NewPromptBuilder(2)
	history := pb.BuildHistory([]assistant.AIMessage{
		{Role: assistant.RoleUser, Content: "msg 1", Status: assistant.StatusSuccess},
		{Role: assistant.RoleAssistant, Content: "failed resp", Status: assistant.StatusFailed},
		{Role: assistant.RoleUser, Content: "msg 2", Status: assistant.StatusSuccess},
		{Role: assistant.RoleAssistant, Content: "ok resp", Status: assistant.StatusSuccess},
	})
	if len(history) != 2 || history[0].Content != "msg 2" || history[1].Content != "ok resp" {
		t.Fatalf("unexpected bounded history: %+v", history)
	}

	reg := assistant.NewToolRegistry()
	policy := assistant.NewPolicy(config.AIConfig{})
	if len(reg.ToolsForRole(policy, "owner", false)) != 0 {
		t.Fatal("expected zero tools when businessDataEnabled is false")
	}
	adminTools := reg.ToolsForRole(policy, "admin", true)
	for _, tool := range adminTools {
		if tool.Mode == assistant.ToolModeWrite {
			t.Fatalf("admin should not receive write tool %s", tool.Name)
		}
	}
}

func TestConfirmationLifecycleVersionConflictQuotaAndIdempotency(t *testing.T) {
	t.Parallel()

	bizID := uuid.NewString()
	userID := uuid.NewString()
	otherUserID := uuid.NewString()
	store := newMemStore()
	domains := newFakeDomains(bizID)

	var turnCount atomic.Int32
	client := scriptedModelClient{
		fn: func(_ context.Context, req assistant.ModelRequest, onDelta func(string) error) (assistant.ModelResponse, error) {
			if req.Turn == 0 {
				turnCount.Add(1)
				return assistant.ModelResponse{
					ResponseID: "resp_preview",
					ToolCalls: []assistant.ModelToolCall{{
						CallID:    "call_inv_1",
						Name:      assistant.ToolPrepareInvoice,
						Arguments: `{"customerId":"11111111-1111-4111-8111-111111111111","items":[{"productId":"22222222-2222-4222-8222-222222222222","quantity":2}]}`,
					}},
					RawItems: []assistant.InputItem{{
						Type:      "function_call",
						CallID:    "call_inv_1",
						Name:      assistant.ToolPrepareInvoice,
						Arguments: `{"customerId":"11111111-1111-4111-8111-111111111111","items":[{"productId":"22222222-2222-4222-8222-222222222222","quantity":2}]}`,
					}},
					InputTokens:  100,
					OutputTokens: 30,
				}, nil
			}
			_ = onDelta("I prepared a draft invoice for Rahul Sharma. Please confirm.")
			return assistant.ModelResponse{
				ResponseID:   "resp_final",
				Text:         "I prepared a draft invoice for Rahul Sharma. Please confirm.",
				InputTokens:  120,
				OutputTokens: 25,
			}, nil
		},
	}

	svc := assistant.NewService(store, domains.deps(), config.AIConfig{
		OpenAIModel:             "gpt-4.1-mini",
		RequestTimeout:          5 * time.Second,
		StreamTimeout:           15 * time.Second,
		MaxToolLoops:            6,
		ConfirmationTTL:         15 * time.Minute,
		MonthlyActionLimit:      2,
		CircuitBreakerThreshold: 5,
		CircuitBreakerCooldown:  time.Minute,
		RateLimitPerMinute:      20,
	}, true, nil, assistant.ServiceOptions{
		ModelClient:          client,
		AnalyticsInvalidator: domains,
	})

	ctx := context.Background()
	conv, err := svc.CreateConversation(ctx, bizID, userID, assistant.CreateConversationInput{}, assistant.RequestMeta{})
	if err != nil {
		t.Fatalf("CreateConversation() error = %v", err)
	}

	idemKey := "turn-key-1"
	turn, err := svc.PrepareMessageTurn(ctx, bizID, userID, "owner", conv.ID, assistant.SendMessageInput{
		Content:        "Prepare invoice for Rahul",
		IdempotencyKey: &idemKey,
	})
	if err != nil {
		t.Fatalf("PrepareMessageTurn() error = %v", err)
	}

	sink := &assistant.RecordingSink{}
	if err := svc.ExecutePreparedTurn(ctx, turn, sink, assistant.RequestMeta{RequestID: "req_1"}); err != nil {
		t.Fatalf("ExecutePreparedTurn() error = %v", err)
	}
	if domains.createdInvoices != 0 {
		t.Fatalf("invoice should NOT be created before confirmation, got %d", domains.createdInvoices)
	}

	var actionID string
	for _, ev := range sink.Events {
		if ev.Type == assistant.EventConfirmationReq {
			dataMap := ev.Data.(map[string]any)
			actionID, _ = dataMap["actionId"].(string)
		}
	}
	if actionID == "" {
		t.Fatal("expected confirmation.required event with actionId")
	}

	// Idempotent replay with same Idempotency-Key must NOT call ModelClient again.
	replayTurn, err := svc.PrepareMessageTurn(ctx, bizID, userID, "owner", conv.ID, assistant.SendMessageInput{
		Content:        "Prepare invoice for Rahul",
		IdempotencyKey: &idemKey,
	})
	if err != nil {
		t.Fatalf("replay PrepareMessageTurn() error = %v", err)
	}
	replaySink := &assistant.RecordingSink{}
	if err := svc.ExecutePreparedTurn(ctx, replayTurn, replaySink, assistant.RequestMeta{RequestID: "req_2"}); err != nil {
		t.Fatalf("replay ExecutePreparedTurn() error = %v", err)
	}
	if turnCount.Load() != 1 {
		t.Fatalf("model called %d times, want 1", turnCount.Load())
	}

	// Different user in same business cannot confirm Alice's action.
	if _, err := svc.ConfirmAction(ctx, bizID, otherUserID, "owner", actionID, nil, assistant.RequestMeta{}); !errors.Is(err, assistant.ErrConfirmationForbidden) {
		t.Fatalf("cross-user confirm err = %v, want ErrConfirmationForbidden", err)
	}

	// Mutating inventory version before confirm must trigger ErrVersionConflict.
	domains.mu.Lock()
	domains.invBalances["22222222-2222-4222-8222-222222222222"].Version++
	domains.mu.Unlock()
	if _, err := svc.ConfirmAction(ctx, bizID, userID, "owner", actionID, nil, assistant.RequestMeta{}); !errors.Is(err, assistant.ErrVersionConflict) {
		t.Fatalf("stale version confirm err = %v, want ErrVersionConflict", err)
	}
	if domains.createdInvoices != 0 {
		t.Fatal("stale version confirm must not create invoice")
	}

	// Second turn succeeds and fresh confirmation executes once + supports Idempotency-Key + single-use check.
	turn2, err := svc.PrepareMessageTurn(ctx, bizID, userID, "owner", conv.ID, assistant.SendMessageInput{Content: "Try again"})
	if err != nil {
		t.Fatalf("turn 2 prepare error = %v", err)
	}
	sink2 := &assistant.RecordingSink{}
	if err := svc.ExecutePreparedTurn(ctx, turn2, sink2, assistant.RequestMeta{RequestID: "req_3"}); err != nil {
		t.Fatalf("turn 2 execute error = %v", err)
	}
	var actionID2 string
	for _, ev := range sink2.Events {
		if ev.Type == assistant.EventConfirmationReq {
			actionID2, _ = ev.Data.(map[string]any)["actionId"].(string)
		}
	}

	confirmKey := "confirm-key-1"
	res, err := svc.ConfirmAction(ctx, bizID, userID, "owner", actionID2, &confirmKey, assistant.RequestMeta{RequestID: "req_4"})
	if err != nil {
		t.Fatalf("ConfirmAction() error = %v", err)
	}
	if res.EntityType == nil || *res.EntityType != "invoice" || domains.createdInvoices != 1 || domains.invalidatedCount != 1 {
		t.Fatalf("unexpected confirm result: %+v, created=%d invalidated=%d", res, domains.createdInvoices, domains.invalidatedCount)
	}

	// Idempotent confirm replay returns same result without duplicating invoice.
	resReplay, err := svc.ConfirmAction(ctx, bizID, userID, "owner", actionID2, &confirmKey, assistant.RequestMeta{RequestID: "req_5"})
	if err != nil || *resReplay.EntityID != *res.EntityID || domains.createdInvoices != 1 {
		t.Fatalf("confirm replay failed or duplicated: res=%+v err=%v created=%d", resReplay, err, domains.createdInvoices)
	}

	// Non-idempotent replay is rejected (single-use).
	if _, err := svc.ConfirmAction(ctx, bizID, userID, "owner", actionID2, nil, assistant.RequestMeta{}); !errors.Is(err, assistant.ErrConfirmationAlreadyHandled) {
		t.Fatalf("single-use check err = %v, want ErrConfirmationAlreadyHandled", err)
	}

	// Third turn must hit MonthlyActionLimit (2) -> ErrQuotaExceeded.
	if _, err := svc.PrepareMessageTurn(ctx, bizID, userID, "owner", conv.ID, assistant.SendMessageInput{Content: "One more"}); !errors.Is(err, assistant.ErrQuotaExceeded) {
		t.Fatalf("quota err = %v, want ErrQuotaExceeded", err)
	}
}

func TestHandlerSSEAndValidation(t *testing.T) {
	t.Parallel()

	bizID := uuid.NewString()
	userID := uuid.NewString()
	store := newMemStore()
	domains := newFakeDomains(bizID)
	svc := assistant.NewService(store, domains.deps(), config.AIConfig{
		OpenAIModel:             "gpt-4.1-mini",
		RequestTimeout:          5 * time.Second,
		StreamTimeout:           15 * time.Second,
		MaxToolLoops:            4,
		ConfirmationTTL:         15 * time.Minute,
		MonthlyActionLimit:      25,
		CircuitBreakerThreshold: 5,
		CircuitBreakerCooldown:  time.Minute,
		RateLimitPerMinute:      20,
	}, true, nil)

	h := assistant.NewHandler(svc)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: userID, Email: "owner@example.com"})
			ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: "owner"})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Mount("/conversations", h.ConversationRoutes())
	r.Mount("/assistant", h.AssistantRoutes())

	createRec := httptest.NewRecorder()
	r.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/conversations", bytes.NewReader([]byte(`{"title":"Sales check"}`))))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	var convEnv struct {
		Data assistant.AIConversation `json:"data"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &convEnv)

	// Unknown JSON field rejected with 400.
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/conversations/"+convEnv.Data.ID+"/messages", bytes.NewReader([]byte(`{"content":"hi","unexpected":true}`))))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", badRec.Code)
	}

	// Valid SSE message turn using LocalAssistantProvider.
	sseRec := httptest.NewRecorder()
	r.ServeHTTP(sseRec, httptest.NewRequest(http.MethodPost, "/conversations/"+convEnv.Data.ID+"/messages", bytes.NewReader([]byte(`{"content":"Show today's sales"}`))))
	if sseRec.Code != http.StatusOK {
		t.Fatalf("sse status = %d, body = %s", sseRec.Code, sseRec.Body.String())
	}
	if ct := sseRec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	body := sseRec.Body.String()
	for _, wantEvent := range []string{"event: message.started", "event: tool.started", "event: tool.completed", "event: text.delta", "event: message.completed"} {
		if !strings.Contains(body, wantEvent) {
			t.Fatalf("SSE stream missing %q; body:\n%s", wantEvent, body)
		}
	}
}

func TestGeminiClientSSEThoughtSignatureAndRetry(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	var sawThoughtSig atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "AIza-test-secret" {
			t.Fatalf("unexpected x-goog-api-key header %q", got)
		}
		if !strings.HasSuffix(r.URL.Path, "/models/gemini-2.5-flash:streamGenerateContent") || r.URL.Query().Get("alt") != "sse" {
			t.Fatalf("unexpected Gemini path/query: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)
		if strings.Contains(bodyStr, `"functionResponse"`) {
			if strings.Contains(bodyStr, `"role":"function"`) {
				t.Fatalf("Gemini API rejects role=function; expected role=user, got body: %s", bodyStr)
			}
			if strings.Contains(bodyStr, `"thoughtSignature":"sig-xyz-123"`) && strings.Contains(bodyStr, `"role":"user"`) && strings.Contains(bodyStr, `"id":"call_live_123"`) {
				sawThoughtSig.Store(true)
			}
		}

		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"gemini overloaded"}}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		if n == 2 {
			chunk1 := `data: {"responseId":"gem_resp_1","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"internal thought","thought":true},{"functionCall":{"id":"call_live_123","name":"get_sales_summary","args":{"granularity":"day"}},"thoughtSignature":"sig-xyz-123"}]}}],"usageMetadata":{"promptTokenCount":90,"candidatesTokenCount":12,"thoughtsTokenCount":8}}` + "\n\n"
			_, _ = w.Write([]byte(chunk1))
			flusher.Flush()
			return
		}

		chunk2 := `data: {"responseId":"gem_resp_2","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Sales are "}]}}],"usageMetadata":{"promptTokenCount":140,"candidatesTokenCount":10}}` + "\n\n"
		chunk3 := `data: {"responseId":"gem_resp_2","modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"₹16,883."}]}}],"usageMetadata":{"promptTokenCount":140,"candidatesTokenCount":18}}` + "\n\n"
		_, _ = w.Write([]byte(chunk2))
		flusher.Flush()
		_, _ = w.Write([]byte(chunk3))
		flusher.Flush()
	}))
	defer srv.Close()

	client := assistant.NewGeminiClient(srv.URL, "AIza-test-secret", 5*time.Second, srv.Client())
	reg := assistant.NewToolRegistry()
	policy := assistant.NewPolicy(config.AIConfig{Provider: "gemini", GeminiModel: "gemini-2.5-flash"})

	var firstTurnDeltas []string
	resp1, err := client.StreamTurn(context.Background(), assistant.ModelRequest{
		Model:        "gemini-2.5-flash",
		Instructions: "Be helpful",
		Input:        []assistant.InputItem{{Type: "message", Role: "user", Content: "Show sales"}},
		Tools:        reg.ToolsForRole(policy, "owner", true),
		Turn:         0,
	}, func(delta string) error {
		firstTurnDeltas = append(firstTurnDeltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("turn 1 StreamTurn() error = %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (transient 503 retry)", attempts.Load())
	}
	if len(firstTurnDeltas) != 0 {
		t.Fatalf("expected thought:true part not to emit text deltas, got %v", firstTurnDeltas)
	}
	if len(resp1.ToolCalls) != 1 || resp1.ToolCalls[0].Name != assistant.ToolGetSalesSummary {
		t.Fatalf("unexpected Gemini tool calls: %+v", resp1.ToolCalls)
	}
	if resp1.InputTokens != 90 || resp1.OutputTokens != 20 {
		t.Fatalf("unexpected Gemini token counts: in=%d out=%d", resp1.InputTokens, resp1.OutputTokens)
	}
	if len(resp1.RawItems) != 1 || resp1.RawItems[0].ThoughtSignature != "sig-xyz-123" {
		t.Fatalf("expected preserved ThoughtSignature, got %+v", resp1.RawItems)
	}

	// Second turn sends back RawItems (with ThoughtSignature) + function_call_output.
	var secondDeltas []string
	resp2, err := client.StreamTurn(context.Background(), assistant.ModelRequest{
		Model:        "gemini-2.5-flash",
		Instructions: "Be helpful",
		Input: append(
			append([]assistant.InputItem{{Type: "message", Role: "user", Content: "Show sales"}}, resp1.RawItems...),
			assistant.InputItem{Type: "function_call_output", CallID: resp1.ToolCalls[0].CallID, Output: `{"grossSalesMinor":1688300}`},
		),
		Tools: reg.ToolsForRole(policy, "owner", true),
		Turn:  1,
	}, func(delta string) error {
		secondDeltas = append(secondDeltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("turn 2 StreamTurn() error = %v", err)
	}
	if !sawThoughtSig.Load() {
		t.Fatal("expected Gemini turn 2 payload to echo thoughtSignature alongside functionResponse")
	}
	if strings.Join(secondDeltas, "") != "Sales are ₹16,883." || resp2.OutputTokens != 18 {
		t.Fatalf("unexpected turn 2 output: deltas=%v resp=%+v", secondDeltas, resp2)
	}
}

func TestNewModelClientSelectsGeminiOrOpenAI(t *testing.T) {
	t.Parallel()

	gemClient := assistant.NewModelClient(config.AIConfig{
		Provider:     "gemini",
		GeminiAPIKey: "AIza-test",
	}, false)
	if _, ok := gemClient.(*assistant.GeminiClient); !ok {
		t.Fatalf("expected *GeminiClient, got %T", gemClient)
	}

	oaiClient := assistant.NewModelClient(config.AIConfig{
		Provider:     "openai",
		OpenAIAPIKey: "sk-test",
	}, false)
	if _, ok := oaiClient.(*assistant.OpenAIResponsesClient); !ok {
		t.Fatalf("expected *OpenAIResponsesClient, got %T", oaiClient)
	}

	localClient := assistant.NewModelClient(config.AIConfig{Provider: "gemini"}, true)
	if _, ok := localClient.(assistant.LocalAssistantProvider); !ok {
		t.Fatalf("expected LocalAssistantProvider in local/test without key, got %T", localClient)
	}

	unconf := assistant.NewModelClient(config.AIConfig{Provider: "gemini"}, false)
	if uc, ok := unconf.(assistant.UnconfiguredModelClient); !ok || uc.Provider != "gemini" {
		t.Fatalf("expected UnconfiguredModelClient{gemini}, got %#v", unconf)
	}
}

func TestLocalAssistantProviderPromptRouting(t *testing.T) {
	t.Parallel()

	provider := assistant.LocalAssistantProvider{}
	tools := []assistant.ToolDefinition{
		{Name: assistant.ToolGetOutstandingDues},
		{Name: assistant.ToolGetInventoryStatus},
	}

	for _, prompt := range []string{"Who has not paid me yet?", "Who owes us balance?"} {
		resp, err := provider.StreamTurn(context.Background(), assistant.ModelRequest{
			Model: "gemini-2.5-flash",
			Input: []assistant.InputItem{{Role: "user", Content: prompt}},
			Tools: tools,
		}, nil)
		if err != nil {
			t.Fatalf("StreamTurn(%q): %v", prompt, err)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != assistant.ToolGetOutstandingDues {
			t.Fatalf("prompt %q routed to %+v, want %s", prompt, resp.ToolCalls, assistant.ToolGetOutstandingDues)
		}
	}

	greetResp, err := provider.StreamTurn(context.Background(), assistant.ModelRequest{
		Model: "gemini-2.5-flash",
		Input: []assistant.InputItem{{Role: "user", Content: "hello"}},
		Tools: tools,
	}, nil)
	if err != nil {
		t.Fatalf("StreamTurn(hello): %v", err)
	}
	if len(greetResp.ToolCalls) != 0 || !strings.Contains(greetResp.Text, "AI-BOS") {
		t.Fatalf("unexpected greeting response: %+v", greetResp)
	}
}
