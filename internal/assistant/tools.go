package assistant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/subscriptions"
	"github.com/google/uuid"
)

const (
	ToolSearchCustomers     = "search_customers"
	ToolGetCustomerLedger   = "get_customer_ledger"
	ToolFindProducts        = "find_products"
	ToolGetInventoryStatus  = "get_inventory_status"
	ToolGetSalesSummary     = "get_sales_summary"
	ToolGetOutstandingDues  = "get_outstanding_dues"
	ToolGetRecentOrders     = "get_recent_orders"
	ToolPrepareInvoice      = "prepare_invoice"
	ToolRecordPayment       = "record_payment"
	ToolCreateOrder         = "create_order"
	ToolAdjustStock         = "adjust_stock"
	ToolSendPaymentReminder = "send_payment_reminder"
)

type BusinessReader interface {
	GetBusiness(ctx context.Context, businessID string, callerUserID string) (*businesses.Business, string, error)
}

type CustomerService interface {
	ListCustomers(ctx context.Context, businessID string, query customers.ListCustomersQuery) ([]customers.Customer, string, error)
	GetCustomer(ctx context.Context, businessID, customerID string) (*customers.Customer, error)
	GetCustomerLedger(ctx context.Context, businessID, customerID string, limit int) (*customers.CustomerLedgerSummary, error)
}

type CatalogService interface {
	ListProducts(ctx context.Context, businessID string, query catalog.ListProductsQuery) ([]catalog.Product, string, error)
	GetProduct(ctx context.Context, businessID, productID string) (*catalog.Product, error)
	ListInventory(ctx context.Context, businessID string, query catalog.ListInventoryQuery) ([]catalog.ProductInventoryItem, string, error)
	GetInventoryBalance(ctx context.Context, businessID, productID string) (*catalog.InventoryBalance, error)
	RecordStockAdjustment(ctx context.Context, businessID, userID string, input catalog.StockAdjustmentInput, meta catalog.RequestMeta) (*catalog.StockMovement, error)
}

type OrderService interface {
	ListOrders(ctx context.Context, businessID string, query orders.ListOrdersQuery) ([]orders.Order, string, error)
	GetOrder(ctx context.Context, businessID, orderID string) (*orders.Order, error)
	CreateOrder(ctx context.Context, businessID, userID string, input orders.CreateOrderInput, meta orders.RequestMeta) (*orders.Order, error)
	ConfirmOrder(ctx context.Context, businessID, orderID, userID string, input orders.TransitionOrderInput, meta orders.RequestMeta) (*orders.Order, error)
}

type InvoiceService interface {
	ListInvoices(ctx context.Context, businessID string, query invoices.ListInvoicesQuery) ([]invoices.Invoice, string, error)
	GetInvoice(ctx context.Context, businessID, invoiceID string) (*invoices.Invoice, error)
	CreateInvoice(ctx context.Context, businessID, userID string, input invoices.CreateInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error)
	IssueInvoice(ctx context.Context, businessID, invoiceID, userID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error)
}

type PaymentService interface {
	RecordPayment(ctx context.Context, businessID, userID string, input payments.CreatePaymentInput, meta payments.RequestMeta) (*payments.Payment, error)
	CreateReminder(ctx context.Context, businessID, userID string, input payments.CreateReminderInput, meta payments.RequestMeta) (*payments.PaymentReminder, error)
}

type AnalyticsService interface {
	GetDashboardSummary(ctx context.Context, businessID, rawFrom, rawTo string) (*analytics.DashboardSummary, error)
	GetSalesAnalytics(ctx context.Context, businessID string, granularity analytics.Granularity, rawFrom, rawTo string) (*analytics.SalesAnalytics, error)
	GetInventoryAnalytics(ctx context.Context, businessID, rawFrom, rawTo string, limit int) (*analytics.InventoryAnalytics, error)
	GetCustomerAnalytics(ctx context.Context, businessID, rawFrom, rawTo string, limit int) (*analytics.CustomerAnalytics, error)
}

type NotificationPrefReader interface {
	GetPreferences(ctx context.Context, businessID string) (*notifications.NotificationPreferences, error)
}

type DomainDependencies struct {
	Businesses    BusinessReader
	Customers     CustomerService
	Catalog       CatalogService
	Orders        OrderService
	Invoices      InvoiceService
	Payments      PaymentService
	Analytics     AnalyticsService
	Notifications NotificationPrefReader
}

type ToolDefinition struct {
	Name         string
	Description  string
	Mode         ToolMode
	AllowedRoles []string
	Parameters   map[string]any
}

type ToolRegistry struct {
	defs  map[string]ToolDefinition
	order []string
}

func NewToolRegistry() *ToolRegistry {
	defs := []ToolDefinition{
		{
			Name:         ToolSearchCustomers,
			Description:  "Search active customers in the active business by name, phone, or email.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "maxLength": 120},
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				},
			},
		},
		{
			Name:         ToolGetCustomerLedger,
			Description:  "Retrieve a customer's billing totals, outstanding dues, and recent ledger entries.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"customerId"},
				"properties": map[string]any{
					"customerId": map[string]any{"type": "string", "format": "uuid"},
					"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				},
			},
		},
		{
			Name:         ToolFindProducts,
			Description:  "Search active products by name, SKU, or category, including current stock and price.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query":        map[string]any{"type": "string", "maxLength": 120},
					"lowStockOnly": map[string]any{"type": "boolean"},
					"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				},
			},
		},
		{
			Name:         ToolGetInventoryStatus,
			Description:  "Inspect inventory levels, low-stock and out-of-stock products, and stock valuation.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query":        map[string]any{"type": "string", "maxLength": 120},
					"lowStockOnly": map[string]any{"type": "boolean"},
					"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				},
			},
		},
		{
			Name:         ToolGetSalesSummary,
			Description:  "Get sales, collected revenue, outstanding balances, and sales trend for a date range.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"from":        map[string]any{"type": "string", "maxLength": 40},
					"to":          map[string]any{"type": "string", "maxLength": 40},
					"granularity": map[string]any{"type": "string", "enum": []string{"day", "week", "month"}},
				},
			},
		},
		{
			Name:         ToolGetOutstandingDues,
			Description:  "List unpaid, partially paid, and overdue customer invoices and outstanding dues.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"from":  map[string]any{"type": "string", "maxLength": 40},
					"to":    map[string]any{"type": "string", "maxLength": 40},
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				},
			},
		},
		{
			Name:         ToolGetRecentOrders,
			Description:  "List recent orders filtered optionally by status, customerId, or search query.",
			Mode:         ToolModeRead,
			AllowedRoles: []string{"owner", "staff", "admin"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"status":     map[string]any{"type": "string", "enum": []string{"draft", "pending", "confirmed", "processing", "completed", "cancelled"}},
					"customerId": map[string]any{"type": "string", "format": "uuid"},
					"query":      map[string]any{"type": "string", "maxLength": 120},
					"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
				},
			},
		},
		{
			Name:         ToolPrepareInvoice,
			Description:  "Prepare a draft or issued invoice preview for confirmation without changing business records yet.",
			Mode:         ToolModeWrite,
			AllowedRoles: []string{"owner", "staff"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"customerId"},
				"properties": map[string]any{
					"customerId":         map[string]any{"type": "string", "format": "uuid"},
					"orderId":            map[string]any{"type": "string", "format": "uuid"},
					"dueDate":            map[string]any{"type": "string", "maxLength": 40},
					"reference":          map[string]any{"type": "string", "maxLength": 80},
					"notes":              map[string]any{"type": "string", "maxLength": 500},
					"discountMinor":      map[string]any{"type": "integer", "minimum": 0},
					"taxRateBasisPoints": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000},
					"issueImmediately":   map[string]any{"type": "boolean"},
					"items": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": 50,
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"productId", "quantity"},
							"properties": map[string]any{
								"productId":     map[string]any{"type": "string", "format": "uuid"},
								"quantity":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100000},
								"discountMinor": map[string]any{"type": "integer", "minimum": 0},
							},
						},
					},
				},
			},
		},
		{
			Name:         ToolRecordPayment,
			Description:  "Prepare a customer payment recording preview for confirmation before updating invoices and ledger.",
			Mode:         ToolModeWrite,
			AllowedRoles: []string{"owner", "staff"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"customerId", "amountMinor", "method"},
				"properties": map[string]any{
					"customerId":  map[string]any{"type": "string", "format": "uuid"},
					"invoiceId":   map[string]any{"type": "string", "format": "uuid"},
					"amountMinor": map[string]any{"type": "integer", "minimum": 1},
					"method":      map[string]any{"type": "string", "enum": []string{"cash", "upi", "card", "bank_transfer", "other"}},
					"reference":   map[string]any{"type": "string", "maxLength": 80},
					"notes":       map[string]any{"type": "string", "maxLength": 500},
					"allocations": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": 50,
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"invoiceId", "amountMinor"},
							"properties": map[string]any{
								"invoiceId":   map[string]any{"type": "string", "format": "uuid"},
								"amountMinor": map[string]any{"type": "integer", "minimum": 1},
							},
						},
					},
				},
			},
		},
		{
			Name:         ToolCreateOrder,
			Description:  "Prepare a customer sales order preview for confirmation before reserving stock.",
			Mode:         ToolModeWrite,
			AllowedRoles: []string{"owner", "staff"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"customerId", "items"},
				"properties": map[string]any{
					"customerId":         map[string]any{"type": "string", "format": "uuid"},
					"orderDate":          map[string]any{"type": "string", "maxLength": 40},
					"discountMinor":      map[string]any{"type": "integer", "minimum": 0},
					"notes":              map[string]any{"type": "string", "maxLength": 500},
					"confirmImmediately": map[string]any{"type": "boolean"},
					"items": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": 50,
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"productId", "quantity"},
							"properties": map[string]any{
								"productId":     map[string]any{"type": "string", "format": "uuid"},
								"quantity":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100000},
								"discountMinor": map[string]any{"type": "integer", "minimum": 0},
							},
						},
					},
				},
			},
		},
		{
			Name:         ToolAdjustStock,
			Description:  "Prepare an inventory stock adjustment preview for confirmation before modifying balances.",
			Mode:         ToolModeWrite,
			AllowedRoles: []string{"owner", "staff"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"productId", "quantity"},
				"properties": map[string]any{
					"productId":    map[string]any{"type": "string", "format": "uuid"},
					"quantity":     map[string]any{"type": "integer"},
					"movementType": map[string]any{"type": "string", "enum": []string{"adjustment", "received", "returned", "damaged"}},
					"notes":        map[string]any{"type": "string", "maxLength": 500},
				},
			},
		},
		{
			Name:         ToolSendPaymentReminder,
			Description:  "Prepare a payment reminder preview for confirmation before scheduling or dispatching it.",
			Mode:         ToolModeWrite,
			AllowedRoles: []string{"owner", "staff"},
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"invoiceId", "channel"},
				"properties": map[string]any{
					"invoiceId":    map[string]any{"type": "string", "format": "uuid"},
					"channel":      map[string]any{"type": "string", "enum": []string{"email", "sms", "whatsapp"}},
					"scheduledFor": map[string]any{"type": "string", "maxLength": 40},
					"message":      map[string]any{"type": "string", "maxLength": 1000},
				},
			},
		},
	}

	reg := &ToolRegistry{
		defs:  make(map[string]ToolDefinition, len(defs)),
		order: make([]string, 0, len(defs)),
	}
	for _, d := range defs {
		reg.defs[d.Name] = d
		reg.order = append(reg.order, d.Name)
	}
	return reg
}

func (r *ToolRegistry) Get(name string) (ToolDefinition, bool) {
	d, ok := r.defs[name]
	return d, ok
}

func (r *ToolRegistry) ToolsForRole(policy AssistantPolicy, role string, businessDataEnabled bool) []ToolDefinition {
	if !businessDataEnabled {
		return nil
	}
	out := make([]ToolDefinition, 0, len(r.order))
	for _, name := range r.order {
		def := r.defs[name]
		if policy.CanExecuteTool(role, def) {
			out = append(out, def)
		}
	}
	return out
}

type ToolPreviewData struct {
	EntityType      *string
	EntityID        *string
	ExpectedVersion *int
	VersionSnapshot VersionSnapshot
	Summary         string
	PreviewCard     AIResultCard
	CanonicalArgs   json.RawMessage
	ArgumentsHash   string
}

type ToolExecutionOutput struct {
	ModelOutput    string
	ValidatedArgs  json.RawMessage
	SanitizedData  json.RawMessage
	ResultCard     *AIResultCard
	Actions        []AIAction
	Preview        *ToolPreviewData
	Authorization  AuthorizationStatus
	Confirmation   ConfirmationStatus
	ExecutionState ToolExecutionStatus
	ErrorCode      *string
}

type ToolExecutor struct {
	registry *ToolRegistry
	policy   AssistantPolicy
	deps     DomainDependencies
}

func NewToolExecutor(registry *ToolRegistry, policy AssistantPolicy, deps DomainDependencies) *ToolExecutor {
	return &ToolExecutor{
		registry: registry,
		policy:   policy,
		deps:     deps,
	}
}

func (e *ToolExecutor) Execute(
	ctx context.Context,
	businessID string,
	userID string,
	role string,
	currency string,
	toolName string,
	rawArgs string,
) ToolExecutionOutput {
	def, ok := e.registry.Get(toolName)
	if !ok {
		code := "unknown_tool"
		return ToolExecutionOutput{
			ModelOutput:    marshalToolError(code, "Tool is not allowlisted"),
			ValidatedArgs:  json.RawMessage("{}"),
			Authorization:  AuthDenied,
			Confirmation:   ConfirmNotRequired,
			ExecutionState: ToolExecDenied,
			ErrorCode:      &code,
		}
	}

	if !e.policy.CanExecuteTool(role, def) {
		code := "tool_unauthorized"
		return ToolExecutionOutput{
			ModelOutput:    marshalToolError(code, fmt.Sprintf("Role %q is not permitted to use %s", role, toolName)),
			ValidatedArgs:  json.RawMessage("{}"),
			Authorization:  AuthDenied,
			Confirmation:   ConfirmNotRequired,
			ExecutionState: ToolExecDenied,
			ErrorCode:      &code,
		}
	}

	switch toolName {
	case ToolSearchCustomers:
		return e.execSearchCustomers(ctx, businessID, currency, rawArgs)
	case ToolGetCustomerLedger:
		return e.execGetCustomerLedger(ctx, businessID, currency, rawArgs)
	case ToolFindProducts:
		return e.execFindProducts(ctx, businessID, currency, rawArgs)
	case ToolGetInventoryStatus:
		return e.execGetInventoryStatus(ctx, businessID, currency, rawArgs)
	case ToolGetSalesSummary:
		return e.execGetSalesSummary(ctx, businessID, currency, rawArgs)
	case ToolGetOutstandingDues:
		return e.execGetOutstandingDues(ctx, businessID, currency, rawArgs)
	case ToolGetRecentOrders:
		return e.execGetRecentOrders(ctx, businessID, currency, rawArgs)
	case ToolPrepareInvoice:
		return e.previewPrepareInvoice(ctx, businessID, currency, rawArgs)
	case ToolRecordPayment:
		return e.previewRecordPayment(ctx, businessID, currency, rawArgs)
	case ToolCreateOrder:
		return e.previewCreateOrder(ctx, businessID, currency, rawArgs)
	case ToolAdjustStock:
		return e.previewAdjustStock(ctx, businessID, rawArgs)
	case ToolSendPaymentReminder:
		return e.previewSendPaymentReminder(ctx, businessID, currency, rawArgs)
	default:
		code := "unknown_tool"
		return ToolExecutionOutput{
			ModelOutput:    marshalToolError(code, "Tool is not allowlisted"),
			ValidatedArgs:  json.RawMessage("{}"),
			Authorization:  AuthDenied,
			Confirmation:   ConfirmNotRequired,
			ExecutionState: ToolExecDenied,
			ErrorCode:      &code,
		}
	}
}

func (e *ToolExecutor) VerifyAndExecuteConfirmed(
	ctx context.Context,
	conf AssistantConfirmation,
	meta RequestMeta,
) (AssistantActionExecutionResult, error) {
	if err := e.verifySnapshot(ctx, conf.BusinessID, conf.VersionSnapshot); err != nil {
		return AssistantActionExecutionResult{}, err
	}

	idemKey := "assistant-action-" + conf.ID
	switch conf.ToolName {
	case ToolPrepareInvoice:
		var args prepareInvoiceArgs
		if err := decodeStrictJSON(string(conf.ArgumentsJSON), &args); err != nil {
			return AssistantActionExecutionResult{}, ErrToolValidationFailed
		}
		items := make([]invoices.InvoiceLineInput, 0, len(args.Items))
		for _, item := range args.Items {
			items = append(items, invoices.InvoiceLineInput{
				ProductID:     item.ProductID,
				Quantity:      item.Quantity,
				DiscountMinor: item.DiscountMinor,
			})
		}
		created, err := e.deps.Invoices.CreateInvoice(ctx, conf.BusinessID, conf.UserID, invoices.CreateInvoiceInput{
			CustomerID:         args.CustomerID,
			OrderID:            args.OrderID,
			DueDate:            args.DueDate,
			Reference:          args.Reference,
			Notes:              args.Notes,
			DiscountMinor:      args.DiscountMinor,
			TaxRateBasisPoints: args.TaxRateBasisPoints,
			Items:              items,
			IdempotencyKey:     &idemKey,
		}, invoices.RequestMeta{
			IPAddress: meta.IPAddress,
			UserAgent: meta.UserAgent,
			RequestID: meta.RequestID,
		})
		if err != nil {
			return AssistantActionExecutionResult{}, mapDomainServiceError(err)
		}
		if args.IssueImmediately && created.Status == invoices.StatusDraft {
			issueKey := idemKey + "-issue"
			issued, err := e.deps.Invoices.IssueInvoice(ctx, conf.BusinessID, created.ID, conf.UserID, invoices.TransitionInvoiceInput{
				ExpectedVersion: &created.Version,
				IdempotencyKey:  &issueKey,
			}, invoices.RequestMeta{
				IPAddress: meta.IPAddress,
				UserAgent: meta.UserAgent,
				RequestID: meta.RequestID,
			})
			if err != nil {
				return AssistantActionExecutionResult{}, mapDomainServiceError(err)
			}
			created = issued
		}
		entityType := "invoice"
		entityID := created.ID
		card := &AIResultCard{
			Type:            ResultInvoice,
			Title:           fmt.Sprintf("Invoice %s", created.InvoiceNumber),
			Summary:         fmt.Sprintf("Status: %s", created.Status),
			RelatedEntityID: &created.ID,
			Fields: []AIResultCardField{
				{Label: "Total", Value: formatMoneyMinor(created.TotalMinor, created.Currency)},
				{Label: "Status", Value: string(created.Status)},
				{Label: "Due date", Value: created.DueDate.Format("2006-01-02")},
			},
		}
		return AssistantActionExecutionResult{
			ResultCard: card,
			EntityType: &entityType,
			EntityID:   &entityID,
		}, nil

	case ToolRecordPayment:
		var args recordPaymentArgs
		if err := decodeStrictJSON(string(conf.ArgumentsJSON), &args); err != nil {
			return AssistantActionExecutionResult{}, ErrToolValidationFailed
		}
		allocs := make([]payments.PaymentAllocationInput, 0, len(args.Allocations))
		for _, a := range args.Allocations {
			allocs = append(allocs, payments.PaymentAllocationInput{
				InvoiceID:   a.InvoiceID,
				AmountMinor: a.AmountMinor,
			})
		}
		recorded, err := e.deps.Payments.RecordPayment(ctx, conf.BusinessID, conf.UserID, payments.CreatePaymentInput{
			CustomerID:     args.CustomerID,
			InvoiceID:      args.InvoiceID,
			AmountMinor:    args.AmountMinor,
			Method:         payments.PaymentMethod(args.Method),
			Reference:      args.Reference,
			Notes:          args.Notes,
			Allocations:    allocs,
			IdempotencyKey: &idemKey,
		}, payments.RequestMeta{
			IPAddress: meta.IPAddress,
			UserAgent: meta.UserAgent,
			RequestID: meta.RequestID,
		})
		if err != nil {
			return AssistantActionExecutionResult{}, mapDomainServiceError(err)
		}
		entityType := "payment"
		entityID := recorded.ID
		card := &AIResultCard{
			Type:            ResultPayment,
			Title:           fmt.Sprintf("Payment %s recorded", recorded.PaymentNumber),
			Summary:         fmt.Sprintf("Method: %s", recorded.Method),
			RelatedEntityID: &recorded.ID,
			Fields: []AIResultCardField{
				{Label: "Amount", Value: formatMoneyMinor(recorded.AmountMinor, recorded.Currency)},
				{Label: "Allocated", Value: formatMoneyMinor(recorded.AllocatedMinor, recorded.Currency)},
				{Label: "Status", Value: string(recorded.Status)},
			},
		}
		return AssistantActionExecutionResult{
			ResultCard: card,
			EntityType: &entityType,
			EntityID:   &entityID,
		}, nil

	case ToolCreateOrder:
		var args createOrderArgs
		if err := decodeStrictJSON(string(conf.ArgumentsJSON), &args); err != nil {
			return AssistantActionExecutionResult{}, ErrToolValidationFailed
		}
		items := make([]orders.OrderLineInput, 0, len(args.Items))
		for _, item := range args.Items {
			items = append(items, orders.OrderLineInput{
				ProductID:     item.ProductID,
				Quantity:      item.Quantity,
				DiscountMinor: item.DiscountMinor,
			})
		}
		src := orders.SourceAIAssistant
		var discountMinor int64
		if args.DiscountMinor != nil {
			discountMinor = *args.DiscountMinor
		}
		created, err := e.deps.Orders.CreateOrder(ctx, conf.BusinessID, conf.UserID, orders.CreateOrderInput{
			CustomerID:     args.CustomerID,
			OrderDate:      args.OrderDate,
			DiscountMinor:  discountMinor,
			Notes:          args.Notes,
			Source:         &src,
			Items:          items,
			IdempotencyKey: &idemKey,
		}, orders.RequestMeta{
			IPAddress: meta.IPAddress,
			UserAgent: meta.UserAgent,
			RequestID: meta.RequestID,
		})
		if err != nil {
			return AssistantActionExecutionResult{}, mapDomainServiceError(err)
		}
		if args.ConfirmImmediately && (created.Status == orders.StatusDraft || created.Status == orders.StatusPending) {
			confirmKey := idemKey + "-confirm"
			confirmed, err := e.deps.Orders.ConfirmOrder(ctx, conf.BusinessID, created.ID, conf.UserID, orders.TransitionOrderInput{
				ExpectedVersion: &created.Version,
				IdempotencyKey:  &confirmKey,
			}, orders.RequestMeta{
				IPAddress: meta.IPAddress,
				UserAgent: meta.UserAgent,
				RequestID: meta.RequestID,
			})
			if err != nil {
				return AssistantActionExecutionResult{}, mapDomainServiceError(err)
			}
			created = confirmed
		}
		entityType := "order"
		entityID := created.ID
		card := &AIResultCard{
			Type:            ResultOrder,
			Title:           fmt.Sprintf("Order %s", created.OrderNumber),
			Summary:         fmt.Sprintf("Status: %s", created.Status),
			RelatedEntityID: &created.ID,
			Fields: []AIResultCardField{
				{Label: "Total", Value: formatMoneyMinor(created.TotalMinor, created.Currency)},
				{Label: "Status", Value: string(created.Status)},
				{Label: "Items", Value: len(created.Items)},
			},
		}
		return AssistantActionExecutionResult{
			ResultCard: card,
			EntityType: &entityType,
			EntityID:   &entityID,
		}, nil

	case ToolAdjustStock:
		var args adjustStockArgs
		if err := decodeStrictJSON(string(conf.ArgumentsJSON), &args); err != nil {
			return AssistantActionExecutionResult{}, ErrToolValidationFailed
		}
		mvType := strings.TrimSpace(args.MovementType)
		if mvType == "" {
			mvType = "adjustment"
		}
		movement, err := e.deps.Catalog.RecordStockAdjustment(ctx, conf.BusinessID, conf.UserID, catalog.StockAdjustmentInput{
			ProductID:      args.ProductID,
			Quantity:       args.Quantity,
			MovementType:   mvType,
			Notes:          args.Notes,
			IdempotencyKey: &idemKey,
		}, catalog.RequestMeta{
			IPAddress: meta.IPAddress,
			UserAgent: meta.UserAgent,
			RequestID: meta.RequestID,
		})
		if err != nil {
			return AssistantActionExecutionResult{}, mapDomainServiceError(err)
		}
		entityType := "stock_movement"
		entityID := movement.ID
		card := &AIResultCard{
			Type:            ResultInventory,
			Title:           "Stock adjustment recorded",
			Summary:         fmt.Sprintf("Applied %+d units (%s)", movement.Quantity, movement.MovementType),
			RelatedEntityID: &movement.ProductID,
			Fields: []AIResultCardField{
				{Label: "Change", Value: fmt.Sprintf("%+d", movement.Quantity)},
				{Label: "Type", Value: movement.MovementType},
			},
		}
		return AssistantActionExecutionResult{
			ResultCard: card,
			EntityType: &entityType,
			EntityID:   &entityID,
		}, nil

	case ToolSendPaymentReminder:
		var args sendReminderArgs
		if err := decodeStrictJSON(string(conf.ArgumentsJSON), &args); err != nil {
			return AssistantActionExecutionResult{}, ErrToolValidationFailed
		}
		reminder, err := e.deps.Payments.CreateReminder(ctx, conf.BusinessID, conf.UserID, payments.CreateReminderInput{
			InvoiceID:      args.InvoiceID,
			Channel:        payments.ReminderChannel(args.Channel),
			ScheduledFor:   args.ScheduledFor,
			Message:        args.Message,
			IdempotencyKey: &idemKey,
		}, payments.RequestMeta{
			IPAddress: meta.IPAddress,
			UserAgent: meta.UserAgent,
			RequestID: meta.RequestID,
		})
		if err != nil {
			return AssistantActionExecutionResult{}, mapDomainServiceError(err)
		}
		entityType := "payment_reminder"
		entityID := reminder.ID
		card := &AIResultCard{
			Type:            ResultPayment,
			Title:           "Payment reminder queued",
			Summary:         fmt.Sprintf("Channel: %s · Status: %s", reminder.Channel, reminder.Status),
			RelatedEntityID: &reminder.InvoiceID,
			Fields: []AIResultCardField{
				{Label: "Channel", Value: string(reminder.Channel)},
				{Label: "Status", Value: string(reminder.Status)},
			},
		}
		return AssistantActionExecutionResult{
			ResultCard: card,
			EntityType: &entityType,
			EntityID:   &entityID,
		}, nil

	default:
		return AssistantActionExecutionResult{}, ErrUnknownTool
	}
}

func (e *ToolExecutor) verifySnapshot(ctx context.Context, businessID string, snap VersionSnapshot) error {
	for productID, expectedVersion := range snap.Inventory {
		bal, err := e.deps.Catalog.GetInventoryBalance(ctx, businessID, productID)
		if err != nil {
			return ErrVersionConflict
		}
		if bal.Version != expectedVersion {
			return ErrVersionConflict
		}
	}
	for invoiceID, expectedVersion := range snap.Invoices {
		inv, err := e.deps.Invoices.GetInvoice(ctx, businessID, invoiceID)
		if err != nil {
			return ErrVersionConflict
		}
		if inv.Version != expectedVersion {
			return ErrVersionConflict
		}
	}
	for orderID, expectedVersion := range snap.Orders {
		ord, err := e.deps.Orders.GetOrder(ctx, businessID, orderID)
		if err != nil {
			return ErrVersionConflict
		}
		if ord.Version != expectedVersion {
			return ErrVersionConflict
		}
	}
	return nil
}

// --- Read tool implementations ---

func (e *ToolExecutor) execSearchCustomers(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	limit := clampLimit(args.Limit, 10, 20)
	list, _, err := e.deps.Customers.ListCustomers(ctx, businessID, customers.ListCustomersQuery{
		Query: strings.TrimSpace(args.Query),
		Limit: limit,
	})
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to search customers")
	}

	type safeCustomer struct {
		ID               string  `json:"id"`
		Name             string  `json:"name"`
		PhoneMasked      *string `json:"phoneMasked,omitempty"`
		EmailMasked      *string `json:"emailMasked,omitempty"`
		OutstandingMinor int64   `json:"outstandingMinor"`
		TotalBilledMinor int64   `json:"totalBilledMinor"`
	}
	safe := make([]safeCustomer, 0, len(list))
	for _, c := range list {
		safe = append(safe, safeCustomer{
			ID:               c.ID,
			Name:             c.Name,
			PhoneMasked:      MaskPhone(c.Phone),
			EmailMasked:      MaskEmail(c.Email),
			OutstandingMinor: c.OutstandingMinor,
			TotalBilledMinor: c.TotalBilledMinor,
		})
	}

	summary := fmt.Sprintf("Found %d matching customer(s).", len(safe))
	if len(safe) == 1 {
		summary = fmt.Sprintf("Found customer %s with %s outstanding.", safe[0].Name, formatMoneyMinor(safe[0].OutstandingMinor, currency))
	}
	card := &AIResultCard{
		Type:    ResultCustomer,
		Title:   fmt.Sprintf("%d customer(s) found", len(safe)),
		Summary: summary,
		Fields: []AIResultCardField{
			{Label: "Matches", Value: len(safe)},
		},
	}
	if len(safe) > 0 {
		card.RelatedEntityID = &safe[0].ID
		card.Fields = append(card.Fields, AIResultCardField{Label: "Top match", Value: safe[0].Name})
		card.Fields = append(card.Fields, AIResultCardField{Label: "Outstanding", Value: formatMoneyMinor(safe[0].OutstandingMinor, currency)})
	}
	return readSuccessOutput(args, map[string]any{
		"customers":    safe,
		"count":        len(safe),
		"currency":     currency,
		"humanSummary": summary,
	}, card)
}

func (e *ToolExecutor) execGetCustomerLedger(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		CustomerID string `json:"customerId"`
		Limit      int    `json:"limit"`
	}
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.CustomerID = strings.TrimSpace(args.CustomerID)
	if uuid.Validate(args.CustomerID) != nil {
		return validationFailureOutput("customerId must be a valid UUID")
	}
	limit := clampLimit(args.Limit, 20, 50)
	cust, err := e.deps.Customers.GetCustomer(ctx, businessID, args.CustomerID)
	if err != nil {
		return toolFailureOutput("customer_not_found", "Customer not found in this business")
	}
	ledger, err := e.deps.Customers.GetCustomerLedger(ctx, businessID, args.CustomerID, limit)
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to load customer ledger")
	}

	summary := fmt.Sprintf("%s has %s billed, %s paid, and %s outstanding (%s overdue).",
		cust.Name,
		formatMoneyMinor(ledger.TotalBilledMinor, ledger.Currency),
		formatMoneyMinor(ledger.TotalPaidMinor, ledger.Currency),
		formatMoneyMinor(ledger.OutstandingMinor, ledger.Currency),
		formatMoneyMinor(ledger.OverdueMinor, ledger.Currency),
	)
	card := &AIResultCard{
		Type:            ResultCustomer,
		Title:           cust.Name + " · Ledger",
		Summary:         summary,
		RelatedEntityID: &cust.ID,
		Fields: []AIResultCardField{
			{Label: "Total billed", Value: formatMoneyMinor(ledger.TotalBilledMinor, ledger.Currency)},
			{Label: "Total paid", Value: formatMoneyMinor(ledger.TotalPaidMinor, ledger.Currency)},
			{Label: "Outstanding", Value: formatMoneyMinor(ledger.OutstandingMinor, ledger.Currency)},
		},
	}
	_ = currency
	return readSuccessOutput(args, map[string]any{
		"customerId":   cust.ID,
		"customerName": cust.Name,
		"ledger":       ledger,
		"humanSummary": summary,
	}, card)
}

func (e *ToolExecutor) execFindProducts(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		Query        string `json:"query"`
		LowStockOnly bool   `json:"lowStockOnly"`
		Limit        int    `json:"limit"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	limit := clampLimit(args.Limit, 10, 20)
	products, _, err := e.deps.Catalog.ListProducts(ctx, businessID, catalog.ListProductsQuery{
		Query: strings.TrimSpace(args.Query),
		Limit: limit,
	})
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to search products")
	}

	type safeProduct struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		SKU            string `json:"sku"`
		Category       string `json:"category"`
		Unit           string `json:"unit"`
		SalePriceMinor int64  `json:"salePriceMinor"`
		Currency       string `json:"currency"`
		OnHand         int    `json:"onHand"`
		Reserved       int    `json:"reserved"`
		Available      int    `json:"available"`
		ReorderLevel   int    `json:"reorderLevel"`
	}
	filtered := make([]safeProduct, 0, len(products))
	for _, p := range products {
		avail := p.OnHand - p.Reserved
		if args.LowStockOnly && avail > p.ReorderLevel {
			continue
		}
		filtered = append(filtered, safeProduct{
			ID:             p.ID,
			Name:           p.Name,
			SKU:            p.SKU,
			Category:       p.Category,
			Unit:           p.Unit,
			SalePriceMinor: p.SalePriceMinor,
			Currency:       p.Currency,
			OnHand:         p.OnHand,
			Reserved:       p.Reserved,
			Available:      avail,
			ReorderLevel:   p.ReorderLevel,
		})
	}
	summary := fmt.Sprintf("Found %d matching product(s).", len(filtered))
	card := &AIResultCard{
		Type:    ResultInventory,
		Title:   fmt.Sprintf("%d product(s) found", len(filtered)),
		Summary: summary,
		Fields:  []AIResultCardField{{Label: "Matches", Value: len(filtered)}},
	}
	if len(filtered) > 0 {
		card.RelatedEntityID = &filtered[0].ID
		card.Fields = append(card.Fields,
			AIResultCardField{Label: "Top product", Value: filtered[0].Name},
			AIResultCardField{Label: "Available", Value: fmt.Sprintf("%d %s", filtered[0].Available, filtered[0].Unit)},
			AIResultCardField{Label: "Price", Value: formatMoneyMinor(filtered[0].SalePriceMinor, currency)},
		)
	}
	return readSuccessOutput(args, map[string]any{
		"products":     filtered,
		"count":        len(filtered),
		"humanSummary": summary,
	}, card)
}

func (e *ToolExecutor) execGetInventoryStatus(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		Query        string `json:"query"`
		LowStockOnly bool   `json:"lowStockOnly"`
		Limit        int    `json:"limit"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	limit := clampLimit(args.Limit, 15, 20)
	invItems, _, err := e.deps.Catalog.ListInventory(ctx, businessID, catalog.ListInventoryQuery{
		Query:        strings.TrimSpace(args.Query),
		LowStockOnly: args.LowStockOnly,
		Limit:        limit,
	})
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to read inventory status")
	}
	invAnalytics, analyticsErr := e.deps.Analytics.GetInventoryAnalytics(ctx, businessID, "", "", limit)

	lowCount := 0
	outCount := 0
	var retailValue int64
	for _, item := range invItems {
		if item.Available <= 0 {
			outCount++
		} else if item.IsLowStock {
			lowCount++
		}
	}
	if analyticsErr == nil && invAnalytics != nil {
		lowCount = invAnalytics.LowStockCount
		outCount = invAnalytics.OutOfStockCount
		retailValue = invAnalytics.RetailValueMinor
	}
	summary := fmt.Sprintf("Inventory status: %d low-stock and %d out-of-stock item(s).", lowCount, outCount)
	if len(invItems) == 0 && lowCount == 0 && outCount == 0 {
		summary = "All tracked products are currently above their reorder levels."
	}
	card := &AIResultCard{
		Type:    ResultInventory,
		Title:   "Inventory status",
		Summary: summary,
		Fields: []AIResultCardField{
			{Label: "Low stock", Value: lowCount},
			{Label: "Out of stock", Value: outCount},
			{Label: "Retail value", Value: formatMoneyMinor(retailValue, currency)},
		},
	}
	return readSuccessOutput(args, map[string]any{
		"items":           invItems,
		"lowStockCount":   lowCount,
		"outOfStockCount": outCount,
		"retailValue":     retailValue,
		"currency":        currency,
		"humanSummary":    summary,
	}, card)
}

func (e *ToolExecutor) execGetSalesSummary(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		From        string `json:"from"`
		To          string `json:"to"`
		Granularity string `json:"granularity"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	granularity := analytics.Granularity(strings.TrimSpace(args.Granularity))
	if granularity == "" {
		granularity = analytics.GranularityDay
	}
	if !analytics.IsValidGranularity(granularity) {
		return validationFailureOutput("granularity must be day, week, or month")
	}

	summaryData, err := e.deps.Analytics.GetDashboardSummary(ctx, businessID, args.From, args.To)
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to load sales summary")
	}
	salesData, err := e.deps.Analytics.GetSalesAnalytics(ctx, businessID, granularity, args.From, args.To)
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to load sales trend")
	}

	textSummary := fmt.Sprintf(
		"Gross sales are %s (%+.1f%% vs previous period). Collected %s, with %s outstanding across %d order(s).",
		formatMoneyMinor(summaryData.GrossSalesMinor, summaryData.Currency),
		summaryData.SalesGrowthPercent,
		formatMoneyMinor(summaryData.CollectedMinor, summaryData.Currency),
		formatMoneyMinor(summaryData.OutstandingMinor, summaryData.Currency),
		summaryData.TotalOrders,
	)
	card := &AIResultCard{
		Type:    ResultAnalytics,
		Title:   "Sales summary",
		Summary: fmt.Sprintf("Growth %+.1f%% · %d total orders", summaryData.SalesGrowthPercent, summaryData.TotalOrders),
		Fields: []AIResultCardField{
			{Label: "Gross sales", Value: formatMoneyMinor(summaryData.GrossSalesMinor, currency)},
			{Label: "Collected", Value: formatMoneyMinor(summaryData.CollectedMinor, currency)},
			{Label: "Outstanding", Value: formatMoneyMinor(summaryData.OutstandingMinor, currency)},
		},
	}
	return readSuccessOutput(args, map[string]any{
		"summary":      summaryData,
		"sales":        salesData,
		"humanSummary": textSummary,
	}, card)
}

func (e *ToolExecutor) execGetOutstandingDues(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Limit int    `json:"limit"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	limit := clampLimit(args.Limit, 15, 20)
	summaryData, err := e.deps.Analytics.GetDashboardSummary(ctx, businessID, args.From, args.To)
	if err != nil {
		return toolFailureOutput("tool_execution_failed", "Failed to load outstanding summary")
	}
	custAnalytics, _ := e.deps.Analytics.GetCustomerAnalytics(ctx, businessID, args.From, args.To, limit)

	outInvoices := summaryData.OutstandingInvoices
	if len(outInvoices) > limit {
		outInvoices = outInvoices[:limit]
	}
	// Redact raw customer phones before sending to model.
	type safeOutstandingInv struct {
		ID              string `json:"id"`
		InvoiceNumber   string `json:"invoiceNumber"`
		CustomerID      string `json:"customerId"`
		CustomerName    string `json:"customerName"`
		DueDate         string `json:"dueDate"`
		TotalMinor      int64  `json:"totalMinor"`
		BalanceDueMinor int64  `json:"balanceDueMinor"`
		Status          string `json:"status"`
	}
	safeInvoices := make([]safeOutstandingInv, 0, len(outInvoices))
	for _, inv := range outInvoices {
		cName := "Customer"
		if inv.CustomerName != nil {
			cName = *inv.CustomerName
		}
		safeInvoices = append(safeInvoices, safeOutstandingInv{
			ID:              inv.ID,
			InvoiceNumber:   inv.InvoiceNumber,
			CustomerID:      inv.CustomerID,
			CustomerName:    cName,
			DueDate:         inv.DueDate.Format("2006-01-02"),
			TotalMinor:      inv.TotalMinor,
			BalanceDueMinor: inv.BalanceDueMinor,
			Status:          inv.Status,
		})
	}

	textSummary := fmt.Sprintf("Total outstanding dues are %s (%s overdue across %d overdue invoice(s)).",
		formatMoneyMinor(summaryData.OutstandingMinor, summaryData.Currency),
		formatMoneyMinor(summaryData.OverdueMinor, summaryData.Currency),
		summaryData.OverdueInvoiceCount,
	)
	card := &AIResultCard{
		Type:    ResultPayment,
		Title:   "Outstanding dues",
		Summary: textSummary,
		Fields: []AIResultCardField{
			{Label: "Outstanding", Value: formatMoneyMinor(summaryData.OutstandingMinor, currency)},
			{Label: "Overdue", Value: formatMoneyMinor(summaryData.OverdueMinor, currency)},
			{Label: "Overdue invoices", Value: summaryData.OverdueInvoiceCount},
		},
	}
	payload := map[string]any{
		"outstandingMinor":    summaryData.OutstandingMinor,
		"overdueMinor":        summaryData.OverdueMinor,
		"overdueInvoiceCount": summaryData.OverdueInvoiceCount,
		"outstandingInvoices": safeInvoices,
		"currency":            summaryData.Currency,
		"humanSummary":        textSummary,
	}
	if custAnalytics != nil {
		dueCustomers := 0
		for _, tc := range custAnalytics.TopCustomers {
			if tc.OutstandingMinor > 0 {
				dueCustomers++
			}
		}
		payload["topOutstandingCustomersCount"] = dueCustomers
	}
	return readSuccessOutput(args, payload, card)
}

func (e *ToolExecutor) execGetRecentOrders(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args struct {
		Status     string `json:"status"`
		CustomerID string `json:"customerId"`
		Query      string `json:"query"`
		Limit      int    `json:"limit"`
	}
	if err := decodeStrictJSONAllowEmpty(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	limit := clampLimit(args.Limit, 10, 20)
	list, _, err := e.deps.Orders.ListOrders(ctx, businessID, orders.ListOrdersQuery{
		Query:      strings.TrimSpace(args.Query),
		Status:     strings.TrimSpace(args.Status),
		CustomerID: strings.TrimSpace(args.CustomerID),
		Limit:      limit,
	})
	if err != nil {
		if errors.Is(err, orders.ErrInvalidQueryParameter) {
			return validationFailureOutput("invalid order filter parameter")
		}
		return toolFailureOutput("tool_execution_failed", "Failed to list orders")
	}

	type safeOrder struct {
		ID            string `json:"id"`
		OrderNumber   string `json:"orderNumber"`
		CustomerID    string `json:"customerId"`
		CustomerName  string `json:"customerName,omitempty"`
		Status        string `json:"status"`
		PaymentStatus string `json:"paymentStatus"`
		TotalMinor    int64  `json:"totalMinor"`
		Currency      string `json:"currency"`
		OrderDate     string `json:"orderDate"`
	}
	safe := make([]safeOrder, 0, len(list))
	for _, o := range list {
		cName := ""
		if o.CustomerName != nil {
			cName = *o.CustomerName
		}
		safe = append(safe, safeOrder{
			ID:            o.ID,
			OrderNumber:   o.OrderNumber,
			CustomerID:    o.CustomerID,
			CustomerName:  cName,
			Status:        string(o.Status),
			PaymentStatus: string(o.PaymentStatus),
			TotalMinor:    o.TotalMinor,
			Currency:      o.Currency,
			OrderDate:     o.OrderDate.Format(time.RFC3339),
		})
	}

	summary := fmt.Sprintf("Retrieved %d recent order(s).", len(safe))
	card := &AIResultCard{
		Type:    ResultOrder,
		Title:   fmt.Sprintf("%d recent order(s)", len(safe)),
		Summary: summary,
		Fields:  []AIResultCardField{{Label: "Orders", Value: len(safe)}},
	}
	if len(safe) > 0 {
		card.RelatedEntityID = &safe[0].ID
		card.Fields = append(card.Fields,
			AIResultCardField{Label: "Latest order", Value: safe[0].OrderNumber},
			AIResultCardField{Label: "Latest total", Value: formatMoneyMinor(safe[0].TotalMinor, currency)},
		)
	}
	return readSuccessOutput(args, map[string]any{
		"orders":       safe,
		"count":        len(safe),
		"humanSummary": summary,
	}, card)
}

// --- Write tool preview implementations ---

type prepareInvoiceLine struct {
	ProductID     string `json:"productId"`
	Quantity      int    `json:"quantity"`
	DiscountMinor int64  `json:"discountMinor,omitempty"`
}

type prepareInvoiceArgs struct {
	CustomerID         string               `json:"customerId"`
	OrderID            *string              `json:"orderId,omitempty"`
	DueDate            *string              `json:"dueDate,omitempty"`
	Reference          *string              `json:"reference,omitempty"`
	Notes              *string              `json:"notes,omitempty"`
	DiscountMinor      *int64               `json:"discountMinor,omitempty"`
	TaxRateBasisPoints int                  `json:"taxRateBasisPoints,omitempty"`
	IssueImmediately   bool                 `json:"issueImmediately,omitempty"`
	Items              []prepareInvoiceLine `json:"items,omitempty"`
}

func (e *ToolExecutor) previewPrepareInvoice(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args prepareInvoiceArgs
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.CustomerID = strings.TrimSpace(args.CustomerID)
	if uuid.Validate(args.CustomerID) != nil {
		return validationFailureOutput("customerId must be a valid UUID")
	}
	cust, err := e.deps.Customers.GetCustomer(ctx, businessID, args.CustomerID)
	if err != nil {
		return toolFailureOutput("customer_not_found", "Customer not found in this business")
	}

	snap := VersionSnapshot{
		Inventory: map[string]int{},
		Orders:    map[string]int{},
	}

	var (
		pricedLines   []invoices.PricedLine
		discountMinor int64
		entityType    *string
		entityID      *string
		expectedVer   *int
		itemCount     int
	)
	if args.DiscountMinor != nil {
		if *args.DiscountMinor < 0 {
			return validationFailureOutput("discountMinor cannot be negative")
		}
		discountMinor = *args.DiscountMinor
	}
	if args.TaxRateBasisPoints < 0 || args.TaxRateBasisPoints > 10000 {
		return validationFailureOutput("taxRateBasisPoints must be between 0 and 10000")
	}

	if args.OrderID != nil && strings.TrimSpace(*args.OrderID) != "" {
		oid := strings.TrimSpace(*args.OrderID)
		if uuid.Validate(oid) != nil {
			return validationFailureOutput("orderId must be a valid UUID")
		}
		args.OrderID = &oid
		ord, err := e.deps.Orders.GetOrder(ctx, businessID, oid)
		if err != nil {
			return toolFailureOutput("order_not_found", "Linked order not found in this business")
		}
		if ord.CustomerID != args.CustomerID {
			return validationFailureOutput("invoice customerId does not match the linked order customer")
		}
		if ord.Status == orders.StatusCancelled {
			return toolFailureOutput("order_cancelled", "Cannot prepare an invoice for a cancelled order")
		}
		if ord.InvoiceID != nil {
			return toolFailureOutput("order_already_invoiced", "An active invoice already exists for this order")
		}
		snap.Orders[ord.ID] = ord.Version
		et := "order"
		eid := ord.ID
		ev := ord.Version
		entityType, entityID, expectedVer = &et, &eid, &ev
		itemCount = len(ord.Items)
		if args.DiscountMinor == nil {
			discountMinor = ord.DiscountMinor
		}
		for _, item := range ord.Items {
			pricedLines = append(pricedLines, invoices.PricedLine{
				ProductID:      item.ProductID,
				ProductName:    item.ProductName,
				SKU:            item.SKU,
				Unit:           item.Unit,
				Quantity:       item.Quantity,
				UnitPriceMinor: item.UnitPriceMinor,
				DiscountMinor:  item.DiscountMinor,
			})
		}
	} else {
		if len(args.Items) == 0 {
			return validationFailureOutput("items are required when orderId is not supplied")
		}
		itemCount = len(args.Items)
		for _, item := range args.Items {
			item.ProductID = strings.TrimSpace(item.ProductID)
			if uuid.Validate(item.ProductID) != nil || item.Quantity <= 0 {
				return validationFailureOutput("each item requires a valid productId UUID and positive quantity")
			}
			prod, err := e.deps.Catalog.GetProduct(ctx, businessID, item.ProductID)
			if err != nil {
				return toolFailureOutput("product_not_found", "Product not found in this business")
			}
			bal, err := e.deps.Catalog.GetInventoryBalance(ctx, businessID, item.ProductID)
			if err != nil {
				return toolFailureOutput("product_not_found", "Inventory balance not found for product")
			}
			available := bal.OnHand - bal.Reserved
			if args.IssueImmediately && available < item.Quantity {
				return toolFailureOutput("insufficient_stock", fmt.Sprintf("Insufficient available stock for %s (available %d, requested %d)", prod.Name, available, item.Quantity))
			}
			snap.Inventory[prod.ID] = bal.Version
			pricedLines = append(pricedLines, invoices.PricedLine{
				ProductID:      prod.ID,
				ProductName:    prod.Name,
				SKU:            prod.SKU,
				Unit:           prod.Unit,
				Quantity:       item.Quantity,
				UnitPriceMinor: prod.SalePriceMinor,
				DiscountMinor:  item.DiscountMinor,
			})
		}
	}

	totals, err := invoices.CalculateInvoiceTotals(pricedLines, discountMinor, args.TaxRateBasisPoints)
	if err != nil {
		return validationFailureOutput(err.Error())
	}

	dueText := time.Now().UTC().Add(7 * 24 * time.Hour).Format("2006-01-02")
	if args.DueDate != nil && strings.TrimSpace(*args.DueDate) != "" {
		parsed, err := invoices.ParseDate(*args.DueDate)
		if err != nil {
			return validationFailureOutput("dueDate must be a valid ISO-8601 timestamp or YYYY-MM-DD date")
		}
		dueText = parsed.Format("2006-01-02")
	}

	modeLabel := "Draft invoice"
	if args.IssueImmediately {
		modeLabel = "Draft & issue invoice"
	}
	summary := fmt.Sprintf("%s for %s (%d item(s), total %s, due %s)", modeLabel, cust.Name, itemCount, formatMoneyMinor(totals.TotalMinor, currency), dueText)
	card := AIResultCard{
		Type:            ResultInvoice,
		Title:           modeLabel + " preview",
		Summary:         summary,
		RelatedEntityID: &cust.ID,
		Fields: []AIResultCardField{
			{Label: "Customer", Value: cust.Name},
			{Label: "Items", Value: itemCount},
			{Label: "Total", Value: formatMoneyMinor(totals.TotalMinor, currency)},
			{Label: "Due date", Value: dueText},
			{Label: "Action", Value: modeLabel},
		},
	}

	return writePreviewOutput(args, ToolPreviewData{
		EntityType:      entityType,
		EntityID:        entityID,
		ExpectedVersion: expectedVer,
		VersionSnapshot: snap,
		Summary:         summary,
		PreviewCard:     card,
	})
}

type recordPaymentAllocArg struct {
	InvoiceID   string `json:"invoiceId"`
	AmountMinor int64  `json:"amountMinor"`
}

type recordPaymentArgs struct {
	CustomerID  string                  `json:"customerId"`
	InvoiceID   *string                 `json:"invoiceId,omitempty"`
	AmountMinor int64                   `json:"amountMinor"`
	Method      string                  `json:"method"`
	Reference   *string                 `json:"reference,omitempty"`
	Notes       *string                 `json:"notes,omitempty"`
	Allocations []recordPaymentAllocArg `json:"allocations,omitempty"`
}

func (e *ToolExecutor) previewRecordPayment(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args recordPaymentArgs
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.CustomerID = strings.TrimSpace(args.CustomerID)
	if uuid.Validate(args.CustomerID) != nil {
		return validationFailureOutput("customerId must be a valid UUID")
	}
	if args.AmountMinor <= 0 {
		return validationFailureOutput("amountMinor must be greater than zero")
	}
	if !payments.IsValidPaymentMethod(payments.PaymentMethod(args.Method)) {
		return validationFailureOutput("method must be one of cash, upi, card, bank_transfer, other")
	}
	if args.InvoiceID != nil && len(args.Allocations) > 0 {
		return validationFailureOutput("cannot specify both invoiceId and allocations")
	}

	cust, err := e.deps.Customers.GetCustomer(ctx, businessID, args.CustomerID)
	if err != nil {
		return toolFailureOutput("customer_not_found", "Customer not found in this business")
	}

	snap := VersionSnapshot{Invoices: map[string]int{}}
	var (
		entityType  *string
		entityID    *string
		expectedVer *int
		allocTotal  int64
	)

	checkInv := func(invID string, allocAmount int64) error {
		inv, err := e.deps.Invoices.GetInvoice(ctx, businessID, invID)
		if err != nil {
			return errors.New("invoice not found in this business")
		}
		if inv.CustomerID != args.CustomerID {
			return errors.New("invoice does not belong to the payment customer")
		}
		if inv.Status == invoices.StatusDraft || inv.Status == invoices.StatusCancelled || inv.Status == invoices.StatusPaid {
			return errors.New("invoice cannot receive payment in its current status")
		}
		if allocAmount > inv.BalanceDueMinor {
			return fmt.Errorf("allocation %d exceeds invoice balance due %d", allocAmount, inv.BalanceDueMinor)
		}
		snap.Invoices[inv.ID] = inv.Version
		if entityID == nil {
			et := "invoice"
			idCopy := inv.ID
			verCopy := inv.Version
			entityType, entityID, expectedVer = &et, &idCopy, &verCopy
		}
		return nil
	}

	if args.InvoiceID != nil && strings.TrimSpace(*args.InvoiceID) != "" {
		iid := strings.TrimSpace(*args.InvoiceID)
		if uuid.Validate(iid) != nil {
			return validationFailureOutput("invoiceId must be a valid UUID")
		}
		args.InvoiceID = &iid
		if err := checkInv(iid, args.AmountMinor); err != nil {
			return toolFailureOutput("invalid_payment_target", err.Error())
		}
		allocTotal = args.AmountMinor
	} else {
		for _, alloc := range args.Allocations {
			if uuid.Validate(alloc.InvoiceID) != nil || alloc.AmountMinor <= 0 {
				return validationFailureOutput("each allocation requires a valid invoiceId and positive amountMinor")
			}
			allocTotal += alloc.AmountMinor
			if allocTotal > args.AmountMinor {
				return validationFailureOutput("allocation total cannot exceed payment amountMinor")
			}
			if err := checkInv(alloc.InvoiceID, alloc.AmountMinor); err != nil {
				return toolFailureOutput("invalid_payment_target", err.Error())
			}
		}
	}

	summary := fmt.Sprintf("Record %s payment of %s from %s", args.Method, formatMoneyMinor(args.AmountMinor, currency), cust.Name)
	card := AIResultCard{
		Type:            ResultPayment,
		Title:           "Payment preview",
		Summary:         summary,
		RelatedEntityID: &cust.ID,
		Fields: []AIResultCardField{
			{Label: "Customer", Value: cust.Name},
			{Label: "Amount", Value: formatMoneyMinor(args.AmountMinor, currency)},
			{Label: "Allocated", Value: formatMoneyMinor(allocTotal, currency)},
			{Label: "Method", Value: args.Method},
		},
	}

	return writePreviewOutput(args, ToolPreviewData{
		EntityType:      entityType,
		EntityID:        entityID,
		ExpectedVersion: expectedVer,
		VersionSnapshot: snap,
		Summary:         summary,
		PreviewCard:     card,
	})
}

type createOrderArgs struct {
	CustomerID         string               `json:"customerId"`
	OrderDate          *string              `json:"orderDate,omitempty"`
	DiscountMinor      *int64               `json:"discountMinor,omitempty"`
	Notes              *string              `json:"notes,omitempty"`
	ConfirmImmediately bool                 `json:"confirmImmediately,omitempty"`
	Items              []prepareInvoiceLine `json:"items"`
}

func (e *ToolExecutor) previewCreateOrder(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args createOrderArgs
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.CustomerID = strings.TrimSpace(args.CustomerID)
	if uuid.Validate(args.CustomerID) != nil {
		return validationFailureOutput("customerId must be a valid UUID")
	}
	if len(args.Items) == 0 {
		return validationFailureOutput("items are required")
	}
	var discountMinor int64
	if args.DiscountMinor != nil {
		if *args.DiscountMinor < 0 {
			return validationFailureOutput("discountMinor cannot be negative")
		}
		discountMinor = *args.DiscountMinor
	}
	cust, err := e.deps.Customers.GetCustomer(ctx, businessID, args.CustomerID)
	if err != nil {
		return toolFailureOutput("customer_not_found", "Customer not found in this business")
	}

	snap := VersionSnapshot{Inventory: map[string]int{}}
	priced := make([]orders.PricedLine, 0, len(args.Items))
	for _, item := range args.Items {
		item.ProductID = strings.TrimSpace(item.ProductID)
		if uuid.Validate(item.ProductID) != nil || item.Quantity <= 0 {
			return validationFailureOutput("each item requires a valid productId UUID and positive quantity")
		}
		prod, err := e.deps.Catalog.GetProduct(ctx, businessID, item.ProductID)
		if err != nil {
			return toolFailureOutput("product_not_found", "Product not found in this business")
		}
		bal, err := e.deps.Catalog.GetInventoryBalance(ctx, businessID, item.ProductID)
		if err != nil {
			return toolFailureOutput("product_not_found", "Inventory balance not found")
		}
		available := bal.OnHand - bal.Reserved
		if available < item.Quantity {
			return toolFailureOutput("insufficient_stock", fmt.Sprintf("Insufficient available stock for %s (available %d, requested %d)", prod.Name, available, item.Quantity))
		}
		snap.Inventory[prod.ID] = bal.Version
		priced = append(priced, orders.PricedLine{
			ProductID:      prod.ID,
			ProductName:    prod.Name,
			SKU:            prod.SKU,
			Unit:           prod.Unit,
			Quantity:       item.Quantity,
			UnitPriceMinor: prod.SalePriceMinor,
			DiscountMinor:  item.DiscountMinor,
		})
	}

	totals, err := orders.CalculateOrderTotals(priced, discountMinor)
	if err != nil {
		return validationFailureOutput(err.Error())
	}

	actionLabel := "Draft order"
	if args.ConfirmImmediately {
		actionLabel = "Create & confirm order"
	}
	summary := fmt.Sprintf("%s for %s (%d item(s), total %s)", actionLabel, cust.Name, len(priced), formatMoneyMinor(totals.TotalMinor, currency))
	card := AIResultCard{
		Type:            ResultOrder,
		Title:           actionLabel + " preview",
		Summary:         summary,
		RelatedEntityID: &cust.ID,
		Fields: []AIResultCardField{
			{Label: "Customer", Value: cust.Name},
			{Label: "Items", Value: len(priced)},
			{Label: "Total", Value: formatMoneyMinor(totals.TotalMinor, currency)},
		},
	}

	return writePreviewOutput(args, ToolPreviewData{
		VersionSnapshot: snap,
		Summary:         summary,
		PreviewCard:     card,
	})
}

type adjustStockArgs struct {
	ProductID    string  `json:"productId"`
	Quantity     int     `json:"quantity"`
	MovementType string  `json:"movementType,omitempty"`
	Notes        *string `json:"notes,omitempty"`
}

func (e *ToolExecutor) previewAdjustStock(ctx context.Context, businessID, rawArgs string) ToolExecutionOutput {
	var args adjustStockArgs
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.ProductID = strings.TrimSpace(args.ProductID)
	if uuid.Validate(args.ProductID) != nil {
		return validationFailureOutput("productId must be a valid UUID")
	}
	if args.Quantity == 0 {
		return validationFailureOutput("quantity delta cannot be zero")
	}
	mvType := strings.TrimSpace(args.MovementType)
	if mvType == "" {
		mvType = "adjustment"
	}
	switch mvType {
	case "adjustment", "received", "returned", "damaged":
	default:
		return validationFailureOutput("movementType must be adjustment, received, returned, or damaged")
	}

	prod, err := e.deps.Catalog.GetProduct(ctx, businessID, args.ProductID)
	if err != nil {
		return toolFailureOutput("product_not_found", "Product not found in this business")
	}
	bal, err := e.deps.Catalog.GetInventoryBalance(ctx, businessID, args.ProductID)
	if err != nil {
		return toolFailureOutput("product_not_found", "Inventory balance not found")
	}
	newOnHand := bal.OnHand + args.Quantity
	if newOnHand < 0 || newOnHand < bal.Reserved {
		return toolFailureOutput("insufficient_stock", fmt.Sprintf("Stock adjustment would make available inventory negative for %s (onHand %d, reserved %d, delta %+d)", prod.Name, bal.OnHand, bal.Reserved, args.Quantity))
	}

	entityType := "inventory_balance"
	entityID := prod.ID
	expectedVer := bal.Version
	summary := fmt.Sprintf("Adjust %s (%s) by %+d %s (from %d to %d on hand)", prod.Name, prod.SKU, args.Quantity, prod.Unit, bal.OnHand, newOnHand)
	card := AIResultCard{
		Type:            ResultInventory,
		Title:           "Stock adjustment preview",
		Summary:         summary,
		RelatedEntityID: &prod.ID,
		Fields: []AIResultCardField{
			{Label: "Product", Value: prod.Name},
			{Label: "Change", Value: fmt.Sprintf("%+d %s", args.Quantity, prod.Unit)},
			{Label: "New on hand", Value: fmt.Sprintf("%d %s", newOnHand, prod.Unit)},
		},
	}

	return writePreviewOutput(args, ToolPreviewData{
		EntityType:      &entityType,
		EntityID:        &entityID,
		ExpectedVersion: &expectedVer,
		VersionSnapshot: VersionSnapshot{Inventory: map[string]int{prod.ID: bal.Version}},
		Summary:         summary,
		PreviewCard:     card,
	})
}

type sendReminderArgs struct {
	InvoiceID    string  `json:"invoiceId"`
	Channel      string  `json:"channel"`
	ScheduledFor *string `json:"scheduledFor,omitempty"`
	Message      *string `json:"message,omitempty"`
}

func (e *ToolExecutor) previewSendPaymentReminder(ctx context.Context, businessID, currency, rawArgs string) ToolExecutionOutput {
	var args sendReminderArgs
	if err := decodeStrictJSON(rawArgs, &args); err != nil {
		return validationFailureOutput(err.Error())
	}
	args.InvoiceID = strings.TrimSpace(args.InvoiceID)
	if uuid.Validate(args.InvoiceID) != nil {
		return validationFailureOutput("invoiceId must be a valid UUID")
	}
	if !payments.IsValidReminderChannel(payments.ReminderChannel(args.Channel)) {
		return validationFailureOutput("channel must be email, sms, or whatsapp")
	}
	if args.ScheduledFor != nil && strings.TrimSpace(*args.ScheduledFor) != "" {
		if _, err := payments.ParseTimestamp(*args.ScheduledFor); err != nil {
			return validationFailureOutput("scheduledFor must be a valid ISO-8601 timestamp or YYYY-MM-DD date")
		}
	}

	inv, err := e.deps.Invoices.GetInvoice(ctx, businessID, args.InvoiceID)
	if err != nil {
		return toolFailureOutput("invoice_not_found", "Invoice not found in this business")
	}
	if inv.Status != invoices.StatusSent && inv.Status != invoices.StatusPartiallyPaid && inv.Status != invoices.StatusOverdue {
		return toolFailureOutput("invalid_invoice_state", "Payment reminders can only be sent for open unpaid invoices")
	}
	if inv.BalanceDueMinor <= 0 {
		return toolFailureOutput("invalid_invoice_state", "Invoice has no balance due")
	}

	cust, err := e.deps.Customers.GetCustomer(ctx, businessID, inv.CustomerID)
	if err != nil {
		return toolFailureOutput("customer_not_found", "Customer not found")
	}
	if args.Channel == string(payments.ChannelEmail) && (cust.Email == nil || strings.TrimSpace(*cust.Email) == "") {
		return toolFailureOutput("missing_customer_contact", "Customer has no email address for email reminders")
	}
	if (args.Channel == string(payments.ChannelWhatsApp) || args.Channel == string(payments.ChannelSMS)) && (cust.Phone == nil || strings.TrimSpace(*cust.Phone) == "") {
		return toolFailureOutput("missing_customer_contact", "Customer has no phone number for messaging reminders")
	}

	entityType := "invoice"
	entityID := inv.ID
	expectedVer := inv.Version
	summary := fmt.Sprintf("Send %s payment reminder to %s for invoice %s (%s due)", args.Channel, cust.Name, inv.InvoiceNumber, formatMoneyMinor(inv.BalanceDueMinor, currency))
	card := AIResultCard{
		Type:            ResultPayment,
		Title:           "Payment reminder preview",
		Summary:         summary,
		RelatedEntityID: &inv.ID,
		Fields: []AIResultCardField{
			{Label: "Invoice", Value: inv.InvoiceNumber},
			{Label: "Customer", Value: cust.Name},
			{Label: "Balance due", Value: formatMoneyMinor(inv.BalanceDueMinor, currency)},
			{Label: "Channel", Value: args.Channel},
		},
	}

	return writePreviewOutput(args, ToolPreviewData{
		EntityType:      &entityType,
		EntityID:        &entityID,
		ExpectedVersion: &expectedVer,
		VersionSnapshot: VersionSnapshot{Invoices: map[string]int{inv.ID: inv.Version}},
		Summary:         summary,
		PreviewCard:     card,
	})
}

// --- Shared helpers ---

func decodeStrictJSON(raw string, dst any) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("tool arguments JSON object is required")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data in tool arguments")
	}
	return nil
}

func decodeStrictJSONAllowEmpty(raw string, dst any) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return decodeStrictJSON(raw, dst)
}

func clampLimit(val, def, max int) int {
	if val <= 0 {
		return def
	}
	if val > max {
		return max
	}
	return val
}

func readSuccessOutput(args any, payload map[string]any, card *AIResultCard) ToolExecutionOutput {
	argsJSON, _ := json.Marshal(args)
	outJSON, _ := json.Marshal(payload)
	return ToolExecutionOutput{
		ModelOutput:    string(outJSON),
		ValidatedArgs:  argsJSON,
		SanitizedData:  outJSON,
		ResultCard:     card,
		Authorization:  AuthAllowed,
		Confirmation:   ConfirmNotRequired,
		ExecutionState: ToolExecCompleted,
	}
}

func writePreviewOutput(args any, preview ToolPreviewData) ToolExecutionOutput {
	argsJSON, _ := json.Marshal(args)
	sum := sha256.Sum256(argsJSON)
	preview.CanonicalArgs = argsJSON
	preview.ArgumentsHash = hex.EncodeToString(sum[:])

	outJSON, _ := json.Marshal(map[string]any{
		"status":       "confirmation_required",
		"summary":      preview.Summary,
		"previewCard":  preview.PreviewCard,
		"humanSummary": preview.Summary + ". Review the confirmation card to approve or cancel.",
	})
	return ToolExecutionOutput{
		ModelOutput:    string(outJSON),
		ValidatedArgs:  argsJSON,
		SanitizedData:  outJSON,
		ResultCard:     &preview.PreviewCard,
		Preview:        &preview,
		Authorization:  AuthAllowed,
		Confirmation:   ConfirmPending,
		ExecutionState: ToolExecPreviewed,
	}
}

func validationFailureOutput(msg string) ToolExecutionOutput {
	code := "tool_validation_failed"
	return ToolExecutionOutput{
		ModelOutput:    marshalToolError(code, msg),
		ValidatedArgs:  json.RawMessage("{}"),
		Authorization:  AuthValidationFailed,
		Confirmation:   ConfirmNotRequired,
		ExecutionState: ToolExecFailed,
		ErrorCode:      &code,
	}
}

func toolFailureOutput(code, msg string) ToolExecutionOutput {
	return ToolExecutionOutput{
		ModelOutput:    marshalToolError(code, msg),
		ValidatedArgs:  json.RawMessage("{}"),
		Authorization:  AuthAllowed,
		Confirmation:   ConfirmNotRequired,
		ExecutionState: ToolExecFailed,
		ErrorCode:      &code,
	}
}

func marshalToolError(code, msg string) string {
	b, _ := json.Marshal(map[string]string{
		"error":   code,
		"message": msg,
	})
	return string(b)
}

func formatMoneyMinor(minor int64, currency string) string {
	symbol := strings.ToUpper(strings.TrimSpace(currency))
	switch symbol {
	case "", "INR":
		symbol = "₹"
	case "USD":
		symbol = "$"
	default:
		symbol += " "
	}
	sign := ""
	if minor < 0 {
		sign = "-"
		minor = -minor
	}
	whole := minor / 100
	frac := minor % 100
	wholeStr := formatIntWithCommas(whole)
	if frac == 0 {
		return sign + symbol + wholeStr
	}
	return fmt.Sprintf("%s%s%s.%02d", sign, symbol, wholeStr, frac)
}

func formatIntWithCommas(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var parts []string
	for len(s) > 3 {
		parts = append(parts, s[len(s)-3:])
		s = s[:len(s)-3]
	}
	parts = append(parts, s)
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ",")
}

func mapDomainServiceError(err error) error {
	var limitErr *subscriptions.PlanLimitError
	if errors.As(err, &limitErr) {
		return &DomainError{HTTPStatus: limitErr.HTTPStatus, Code: limitErr.Code, Message: limitErr.Message, Err: err}
	}
	switch {
	case errors.Is(err, invoices.ErrVersionConflict),
		errors.Is(err, orders.ErrVersionConflict),
		errors.Is(err, payments.ErrVersionConflict):
		return &DomainError{HTTPStatus: 409, Code: "version_conflict", Message: err.Error(), Err: err}
	case errors.Is(err, invoices.ErrInsufficientStock),
		errors.Is(err, orders.ErrInsufficientStock),
		errors.Is(err, catalog.ErrInsufficientStock),
		errors.Is(err, catalog.ErrNegativeStockNotAllowed):
		return &DomainError{HTTPStatus: 409, Code: "insufficient_stock", Message: err.Error(), Err: err}
	case errors.Is(err, invoices.ErrInvalidInvoiceState),
		errors.Is(err, invoices.ErrOrderAlreadyInvoiced),
		errors.Is(err, invoices.ErrOrderCancelled),
		errors.Is(err, orders.ErrInvalidOrderState),
		errors.Is(err, payments.ErrInvalidInvoiceState),
		errors.Is(err, payments.ErrInvalidPaymentState),
		errors.Is(err, payments.ErrAllocationExceedsInvoice),
		errors.Is(err, payments.ErrAllocationExceedsPayment):
		return &DomainError{HTTPStatus: 409, Code: "conflict", Message: err.Error(), Err: err}
	case errors.Is(err, invoices.ErrCustomerNotFound),
		errors.Is(err, invoices.ErrProductNotFound),
		errors.Is(err, invoices.ErrOrderNotFound),
		errors.Is(err, orders.ErrCustomerNotFound),
		errors.Is(err, orders.ErrProductNotFound),
		errors.Is(err, catalog.ErrProductNotFound),
		errors.Is(err, payments.ErrCustomerNotFound),
		errors.Is(err, payments.ErrInvoiceNotFound):
		return &DomainError{HTTPStatus: 422, Code: "validation_failed", Message: err.Error(), Err: err}
	default:
		return &DomainError{HTTPStatus: 422, Code: "execution_failed", Message: err.Error(), Err: err}
	}
}
