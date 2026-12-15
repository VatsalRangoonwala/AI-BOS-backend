package invoices

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Sentinel errors returned by the invoices domain and repository.
var (
	ErrInvoiceNotFound       = errors.New("invoice not found or inaccessible")
	ErrCustomerNotFound      = errors.New("customer not found or archived in this business")
	ErrOrderNotFound         = errors.New("linked order not found in this business")
	ErrOrderCancelled        = errors.New("cannot create invoice for a cancelled order")
	ErrOrderAlreadyInvoiced  = errors.New("an active invoice already exists for this order")
	ErrOrderCustomerMismatch = errors.New("invoice customerId does not match the linked order customer")
	ErrProductNotFound       = errors.New("one or more products not found or archived in this business")
	ErrInvalidInvoiceState   = errors.New("invoice cannot transition or be modified in its current status")
	ErrInvoiceHasPayments    = errors.New("cannot void an invoice with recorded payments")
	ErrInsufficientStock     = errors.New("insufficient available stock to issue invoice")
	ErrVersionConflict       = errors.New("invoice was modified concurrently; refresh and retry")
	ErrIdempotencyConflict   = errors.New("idempotency key was reused with different request parameters")
	ErrInvalidIfMatch        = errors.New("If-Match header must be a positive integer version")
	ErrInvalidIdempotencyKey = errors.New("Idempotency-Key header must be 1 to 128 characters")
	ErrInvalidQueryParameter = errors.New("invalid query parameter")
	ErrCurrencyMismatch      = errors.New("product currency does not match business currency")
	ErrStorageUnavailable    = errors.New("object storage is unavailable or unconfigured")
)

type InvoiceStatus string

const (
	StatusDraft         InvoiceStatus = "draft"
	StatusSent          InvoiceStatus = "sent"
	StatusPartiallyPaid InvoiceStatus = "partially_paid"
	StatusPaid          InvoiceStatus = "paid"
	StatusOverdue       InvoiceStatus = "overdue"
	StatusCancelled     InvoiceStatus = "cancelled"
)

type DeliveryStatus string

const (
	DeliveryNotSent   DeliveryStatus = "not_sent"
	DeliverySent      DeliveryStatus = "sent"
	DeliveryDelivered DeliveryStatus = "delivered"
	DeliveryViewed    DeliveryStatus = "viewed"
	DeliveryFailed    DeliveryStatus = "failed"
)

type ShareChannel string

const (
	ChannelLink     ShareChannel = "link"
	ChannelEmail    ShareChannel = "email"
	ChannelWhatsApp ShareChannel = "whatsapp"
)

type InvoiceItem struct {
	ID                 string `json:"id"`
	ProductID          string `json:"productId"`
	ProductName        string `json:"productName"`
	SKU                string `json:"sku"`
	Unit               string `json:"unit"`
	Quantity           int    `json:"quantity"`
	UnitPriceMinor     int64  `json:"unitPriceMinor"`
	DiscountMinor      int64  `json:"discountMinor"`
	TaxRateBasisPoints int    `json:"taxRateBasisPoints"`
	TaxAmountMinor     int64  `json:"taxAmountMinor"`
	LineTotalMinor     int64  `json:"lineTotalMinor"`
}

type Invoice struct {
	ID                 string         `json:"id"`
	BusinessID         string         `json:"businessId"`
	CustomerID         string         `json:"customerId"`
	CustomerName       *string        `json:"customerName,omitempty"`
	OrderID            *string        `json:"orderId,omitempty"`
	InvoiceNumber      string         `json:"invoiceNumber"`
	BillingAddress     *string        `json:"billingAddress,omitempty"`
	Status             InvoiceStatus  `json:"status"`
	DeliveryStatus     DeliveryStatus `json:"deliveryStatus"`
	InvoiceDate        time.Time      `json:"invoiceDate"`
	DueDate            time.Time      `json:"dueDate"`
	IssuedAt           *time.Time     `json:"issuedAt,omitempty"`
	VoidedAt           *time.Time     `json:"voidedAt,omitempty"`
	Reference          *string        `json:"reference,omitempty"`
	Notes              *string        `json:"notes,omitempty"`
	SubtotalMinor      int64          `json:"subtotalMinor"`
	DiscountMinor      int64          `json:"discountMinor"`
	TaxRateBasisPoints int            `json:"taxRateBasisPoints"`
	TaxAmountMinor     int64          `json:"taxAmountMinor"`
	TotalMinor         int64          `json:"totalMinor"`
	AmountPaidMinor    int64          `json:"amountPaidMinor"`
	BalanceDueMinor    int64          `json:"balanceDueMinor"`
	Currency           string         `json:"currency"`
	PDFFileID          *string        `json:"pdfFileId,omitempty"`
	Version            int            `json:"version"`
	Items              []InvoiceItem  `json:"items"`
	CreatedAt          time.Time      `json:"createdAt"`
	UpdatedAt          time.Time      `json:"updatedAt"`
}

type BusinessSnapshot struct {
	Name      string
	LegalName *string
	Phone     *string
	Address   *string
	Currency  string
}

type InvoiceLineInput struct {
	ProductID     string `json:"productId"`
	Quantity      int    `json:"quantity"`
	DiscountMinor int64  `json:"discountMinor"`
}

type CreateInvoiceInput struct {
	CustomerID         string             `json:"customerId"`
	OrderID            *string            `json:"orderId,omitempty"`
	InvoiceDate        *string            `json:"invoiceDate,omitempty"`
	DueDate            *string            `json:"dueDate,omitempty"`
	Reference          *string            `json:"reference,omitempty"`
	Notes              *string            `json:"notes,omitempty"`
	DiscountMinor      *int64             `json:"discountMinor,omitempty"`
	TaxRateBasisPoints int                `json:"taxRateBasisPoints"`
	Items              []InvoiceLineInput `json:"items,omitempty"`
	IdempotencyKey     *string            `json:"-"`
}

type UpdateInvoiceInput struct {
	CustomerID         *string            `json:"customerId,omitempty"`
	InvoiceDate        *string            `json:"invoiceDate,omitempty"`
	DueDate            *string            `json:"dueDate,omitempty"`
	Reference          *string            `json:"reference,omitempty"`
	ReferenceProvided  bool               `json:"-"`
	Notes              *string            `json:"notes,omitempty"`
	NotesProvided      bool               `json:"-"`
	DiscountMinor      *int64             `json:"discountMinor,omitempty"`
	TaxRateBasisPoints *int               `json:"taxRateBasisPoints,omitempty"`
	Items              []InvoiceLineInput `json:"items,omitempty"`
	ExpectedVersion    *int               `json:"-"`
}

type TransitionInvoiceInput struct {
	ExpectedVersion *int    `json:"-"`
	IdempotencyKey  *string `json:"-"`
	Reason          *string `json:"reason,omitempty"`
}

type ShareInvoiceInput struct {
	Channel ShareChannel `json:"channel"`
}

type ShareInvoiceResult struct {
	InvoiceID      string         `json:"invoiceId"`
	Channel        ShareChannel   `json:"channel"`
	DeliveryStatus DeliveryStatus `json:"deliveryStatus"`
	ShareURL       string         `json:"shareUrl"`
}

type PDFURLResult struct {
	InvoiceID string    `json:"invoiceId"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
	ObjectKey string    `json:"objectKey"`
	FileID    string    `json:"fileId"`
}

type ListInvoicesQuery struct {
	Query      string
	Status     string
	CustomerID string
	OrderID    string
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

type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

type PricedLine struct {
	ProductID          string
	ProductName        string
	SKU                string
	Unit               string
	Quantity           int
	UnitPriceMinor     int64
	DiscountMinor      int64
	TaxRateBasisPoints int
	TaxAmountMinor     int64
	LineTotalMinor     int64
}

type InvoiceTotals struct {
	SubtotalMinor      int64
	DiscountMinor      int64
	TaxRateBasisPoints int
	TaxAmountMinor     int64
	TotalMinor         int64
}

func IsValidInvoiceStatus(s InvoiceStatus) bool {
	switch s {
	case StatusDraft, StatusSent, StatusPartiallyPaid, StatusPaid, StatusOverdue, StatusCancelled:
		return true
	default:
		return false
	}
}

func IsValidShareChannel(c ShareChannel) bool {
	switch c {
	case ChannelLink, ChannelEmail, ChannelWhatsApp:
		return true
	default:
		return false
	}
}

func EffectiveInvoiceStatus(stored InvoiceStatus, dueDate time.Time, balanceDueMinor int64, now time.Time) InvoiceStatus {
	if (stored == StatusSent || stored == StatusPartiallyPaid) && balanceDueMinor > 0 && dueDate.Before(now) {
		return StatusOverdue
	}
	return stored
}

func CanVoidInvoice(status InvoiceStatus, amountPaidMinor int64) error {
	if status == StatusCancelled {
		return ErrInvalidInvoiceState
	}
	if amountPaidMinor > 0 {
		return ErrInvoiceHasPayments
	}
	return nil
}

// CalculateLineTotal computes pre-tax lineTotal = unitPriceMinor * quantity - discountMinor with overflow protection.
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

// CalculateInvoiceTotals calculates subtotal, taxable amount, rounded tax, and grand total server-side.
func CalculateInvoiceTotals(lines []PricedLine, invoiceDiscountMinor int64, taxRateBasisPoints int) (InvoiceTotals, error) {
	if len(lines) == 0 {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Invoice must include at least one item",
			FieldErrors: map[string]string{"items": "at least one item is required"},
		}
	}
	if invoiceDiscountMinor < 0 {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Invoice discount cannot be negative",
			FieldErrors: map[string]string{"discountMinor": "cannot be negative"},
		}
	}
	if taxRateBasisPoints < 0 || taxRateBasisPoints > 10000 {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Tax rate must be between 0 and 10000 basis points",
			FieldErrors: map[string]string{"taxRateBasisPoints": "must be between 0 and 10000"},
		}
	}

	var subtotal int64
	for i := range lines {
		lineTotal, err := CalculateLineTotal(lines[i].UnitPriceMinor, lines[i].Quantity, lines[i].DiscountMinor)
		if err != nil {
			return InvoiceTotals{}, err
		}
		lines[i].LineTotalMinor = lineTotal
		lines[i].TaxRateBasisPoints = taxRateBasisPoints
		if lineTotal > (math.MaxInt64-5000)/10000 {
			return InvoiceTotals{}, &ValidationError{
				Message:     "Line item tax calculation overflow",
				FieldErrors: map[string]string{"items": "line amount overflow"},
			}
		}
		lines[i].TaxAmountMinor = (lineTotal*int64(taxRateBasisPoints) + 5000) / 10000
		if subtotal > math.MaxInt64-lineTotal {
			return InvoiceTotals{}, &ValidationError{
				Message:     "Invoice subtotal exceeds maximum supported value",
				FieldErrors: map[string]string{"items": "subtotal overflow"},
			}
		}
		subtotal += lineTotal
	}

	if invoiceDiscountMinor > subtotal {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Invoice discount cannot exceed subtotal",
			FieldErrors: map[string]string{"discountMinor": "cannot exceed subtotal"},
		}
	}

	taxable := subtotal - invoiceDiscountMinor
	if taxable > (math.MaxInt64-5000)/10000 {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Invoice tax calculation overflow",
			FieldErrors: map[string]string{"items": "tax overflow"},
		}
	}
	taxAmount := (taxable*int64(taxRateBasisPoints) + 5000) / 10000
	if taxable > math.MaxInt64-taxAmount {
		return InvoiceTotals{}, &ValidationError{
			Message:     "Invoice total exceeds maximum supported value",
			FieldErrors: map[string]string{"items": "total overflow"},
		}
	}

	return InvoiceTotals{
		SubtotalMinor:      subtotal,
		DiscountMinor:      invoiceDiscountMinor,
		TaxRateBasisPoints: taxRateBasisPoints,
		TaxAmountMinor:     taxAmount,
		TotalMinor:         taxable + taxAmount,
	}, nil
}

func ParseDate(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errors.New("date cannot be empty")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC(), nil
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q: expected ISO-8601 timestamp or YYYY-MM-DD", raw)
}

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
