package orders

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Sentinel errors returned by the orders domain and repository.
var (
	ErrOrderNotFound         = errors.New("order not found or inaccessible")
	ErrCustomerNotFound      = errors.New("customer not found or archived in this business")
	ErrProductNotFound       = errors.New("one or more products not found or archived in this business")
	ErrInvalidOrderData      = errors.New("invalid order data")
	ErrInvalidOrderState     = errors.New("order cannot transition from its current status")
	ErrInsufficientStock     = errors.New("insufficient available stock to confirm order")
	ErrOrderNumberExists     = errors.New("an order with this order number already exists in this business")
	ErrVersionConflict       = errors.New("order was modified concurrently; refresh and retry")
	ErrIdempotencyConflict   = errors.New("idempotency key was reused with different request parameters")
	ErrInvalidIfMatch        = errors.New("If-Match header must be a positive integer version")
	ErrInvalidIdempotencyKey = errors.New("Idempotency-Key header must be 1 to 128 characters")
	ErrInvalidQueryParameter = errors.New("invalid query parameter")
	ErrCurrencyMismatch      = errors.New("product currency does not match business currency")
)

type OrderStatus string

const (
	StatusDraft      OrderStatus = "draft"
	StatusPending    OrderStatus = "pending"
	StatusConfirmed  OrderStatus = "confirmed"
	StatusProcessing OrderStatus = "processing"
	StatusCompleted  OrderStatus = "completed"
	StatusCancelled  OrderStatus = "cancelled"
)

type PaymentStatus string

const (
	PaymentStatusUnpaid        PaymentStatus = "unpaid"
	PaymentStatusPartiallyPaid PaymentStatus = "partially_paid"
	PaymentStatusPaid          PaymentStatus = "paid"
	PaymentStatusOverdue       PaymentStatus = "overdue"
	PaymentStatusRefunded      PaymentStatus = "refunded"
	PaymentStatusFailed        PaymentStatus = "failed"
)

type OrderSource string

const (
	SourceWeb         OrderSource = "web"
	SourceAPI         OrderSource = "api"
	SourceAIAssistant OrderSource = "ai_assistant"
	SourcePOS         OrderSource = "pos"
)

type OrderItem struct {
	ID             string `json:"id"`
	ProductID      string `json:"productId"`
	ProductName    string `json:"productName"`
	SKU            string `json:"sku"`
	Unit           string `json:"unit"`
	Quantity       int    `json:"quantity"`
	UnitPriceMinor int64  `json:"unitPriceMinor"`
	DiscountMinor  int64  `json:"discountMinor"`
	LineTotalMinor int64  `json:"lineTotalMinor"`
}

type Order struct {
	ID            string        `json:"id"`
	BusinessID    string        `json:"businessId"`
	CustomerID    string        `json:"customerId"`
	CustomerName  *string       `json:"customerName,omitempty"`
	OrderNumber   string        `json:"orderNumber"`
	InvoiceID     *string       `json:"invoiceId,omitempty"`
	Status        OrderStatus   `json:"status"`
	PaymentStatus PaymentStatus `json:"paymentStatus"`
	SubtotalMinor int64         `json:"subtotalMinor"`
	DiscountMinor int64         `json:"discountMinor"`
	TotalMinor    int64         `json:"totalMinor"`
	Currency      string        `json:"currency"`
	Notes         *string       `json:"notes,omitempty"`
	Source        OrderSource   `json:"source"`
	OrderDate     time.Time     `json:"orderDate"`
	ConfirmedAt   *time.Time    `json:"confirmedAt,omitempty"`
	CompletedAt   *time.Time    `json:"completedAt,omitempty"`
	CancelledAt   *time.Time    `json:"cancelledAt,omitempty"`
	Version       int           `json:"version"`
	Items         []OrderItem   `json:"items"`
	CreatedAt     time.Time     `json:"createdAt"`
	UpdatedAt     time.Time     `json:"updatedAt"`
}

type OrderLineInput struct {
	ProductID     string `json:"productId"`
	Quantity      int    `json:"quantity"`
	DiscountMinor int64  `json:"discountMinor"`
}

type CreateOrderInput struct {
	CustomerID     string           `json:"customerId"`
	OrderNumber    *string          `json:"orderNumber,omitempty"`
	OrderDate      *string          `json:"orderDate,omitempty"`
	Status         *OrderStatus     `json:"status,omitempty"`
	DiscountMinor  int64            `json:"discountMinor"`
	Notes          *string          `json:"notes,omitempty"`
	Source         *OrderSource     `json:"source,omitempty"`
	Items          []OrderLineInput `json:"items"`
	IdempotencyKey *string          `json:"-"`
}

type UpdateOrderInput struct {
	CustomerID      *string          `json:"customerId,omitempty"`
	OrderDate       *string          `json:"orderDate,omitempty"`
	Status          *OrderStatus     `json:"status,omitempty"`
	DiscountMinor   *int64           `json:"discountMinor,omitempty"`
	Notes           *string          `json:"notes,omitempty"`
	NotesProvided   bool             `json:"-"`
	Items           []OrderLineInput `json:"items,omitempty"`
	ExpectedVersion *int             `json:"-"`
}

type TransitionOrderInput struct {
	ExpectedVersion *int    `json:"-"`
	IdempotencyKey  *string `json:"-"`
	Reason          *string `json:"reason,omitempty"`
}

type ListOrdersQuery struct {
	Query      string
	Status     string
	CustomerID string
	From       *time.Time
	To         *time.Time
	Limit      int
	Cursor     string
}

type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

// ValidationError carries structured field validation errors for 422 responses.
type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// PricedLine represents a resolved order line ready for persistence.
type PricedLine struct {
	ProductID      string
	ProductName    string
	SKU            string
	Unit           string
	Quantity       int
	UnitPriceMinor int64
	DiscountMinor  int64
	LineTotalMinor int64
}

// OrderTotals holds server-computed monetary totals for an order.
type OrderTotals struct {
	SubtotalMinor int64
	DiscountMinor int64
	TotalMinor    int64
}

// IsValidOrderStatus reports whether s is a supported order status.
func IsValidOrderStatus(s OrderStatus) bool {
	switch s {
	case StatusDraft, StatusPending, StatusConfirmed, StatusProcessing, StatusCompleted, StatusCancelled:
		return true
	default:
		return false
	}
}

// IsValidOrderSource reports whether s is a supported order source.
func IsValidOrderSource(s OrderSource) bool {
	switch s {
	case SourceWeb, SourceAPI, SourceAIAssistant, SourcePOS:
		return true
	default:
		return false
	}
}

// IsEditableStatus reports whether an order's customer, items, and discounts can be modified.
func IsEditableStatus(s OrderStatus) bool {
	return s == StatusDraft || s == StatusPending
}

// CanTransition reports whether an order may move from current to target status.
func CanTransition(current, target OrderStatus) bool {
	switch current {
	case StatusDraft:
		return target == StatusPending || target == StatusConfirmed || target == StatusCancelled
	case StatusPending:
		return target == StatusDraft || target == StatusConfirmed || target == StatusCancelled
	case StatusConfirmed:
		return target == StatusProcessing || target == StatusCompleted || target == StatusCancelled
	case StatusProcessing:
		return target == StatusCompleted || target == StatusCancelled
	case StatusCompleted, StatusCancelled:
		return false
	default:
		return false
	}
}

// CalculateLineTotal computes lineTotal = unitPriceMinor * quantity - discountMinor with overflow and discount guards.
func CalculateLineTotal(unitPriceMinor int64, quantity int, discountMinor int64) (int64, error) {
	if quantity <= 0 {
		return 0, &ValidationError{
			Message:     "Line item validation failed",
			FieldErrors: map[string]string{"quantity": "must be at least 1"},
		}
	}
	if unitPriceMinor < 0 || discountMinor < 0 {
		return 0, &ValidationError{
			Message:     "Line item validation failed",
			FieldErrors: map[string]string{"discountMinor": "cannot be negative"},
		}
	}
	qty64 := int64(quantity)
	if unitPriceMinor > 0 && unitPriceMinor > math.MaxInt64/qty64 {
		return 0, &ValidationError{
			Message:     "Line item amount exceeds maximum supported value",
			FieldErrors: map[string]string{"quantity": "line total overflow"},
		}
	}
	gross := unitPriceMinor * qty64
	if discountMinor > gross {
		return 0, &ValidationError{
			Message:     "Line discount cannot exceed line subtotal",
			FieldErrors: map[string]string{"discountMinor": "cannot exceed line amount"},
		}
	}
	return gross - discountMinor, nil
}

// CalculateOrderTotals sums line totals and applies the order-level discount.
func CalculateOrderTotals(lines []PricedLine, orderDiscountMinor int64) (OrderTotals, error) {
	if len(lines) == 0 {
		return OrderTotals{}, &ValidationError{
			Message:     "Order must include at least one item",
			FieldErrors: map[string]string{"items": "at least one item is required"},
		}
	}
	if orderDiscountMinor < 0 {
		return OrderTotals{}, &ValidationError{
			Message:     "Order discount cannot be negative",
			FieldErrors: map[string]string{"discountMinor": "cannot be negative"},
		}
	}

	var subtotal int64
	for i, line := range lines {
		lineTotal, err := CalculateLineTotal(line.UnitPriceMinor, line.Quantity, line.DiscountMinor)
		if err != nil {
			return OrderTotals{}, err
		}
		lines[i].LineTotalMinor = lineTotal
		if subtotal > math.MaxInt64-lineTotal {
			return OrderTotals{}, &ValidationError{
				Message:     "Order subtotal exceeds maximum supported value",
				FieldErrors: map[string]string{"items": "subtotal overflow"},
			}
		}
		subtotal += lineTotal
	}

	if orderDiscountMinor > subtotal {
		return OrderTotals{}, &ValidationError{
			Message:     "Order discount cannot exceed subtotal",
			FieldErrors: map[string]string{"discountMinor": "cannot exceed subtotal"},
		}
	}

	return OrderTotals{
		SubtotalMinor: subtotal,
		DiscountMinor: orderDiscountMinor,
		TotalMinor:    subtotal - orderDiscountMinor,
	}, nil
}

// ParseOrderDate parses an RFC3339 timestamp or YYYY-MM-DD date string in UTC.
func ParseOrderDate(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errors.New("orderDate cannot be empty")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC(), nil
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid orderDate %q: expected ISO-8601 timestamp or YYYY-MM-DD", raw)
}

// ParseIfMatchVersion parses an optional HTTP If-Match header such as `"3"`, `3`, or `W/"3"`.
func ParseIfMatchVersion(header string) (*int, error) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return nil, nil
	}
	trimmed = strings.TrimPrefix(trimmed, "W/")
	trimmed = strings.Trim(trimmed, `"`)
	version, err := strconv.Atoi(trimmed)
	if err != nil || version <= 0 {
		return nil, ErrInvalidIfMatch
	}
	return &version, nil
}
