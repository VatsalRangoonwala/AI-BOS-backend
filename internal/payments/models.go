package payments

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Sentinel errors returned by the payments domain and repository.
var (
	ErrPaymentNotFound          = errors.New("payment not found or inaccessible")
	ErrReminderNotFound         = errors.New("payment reminder not found or inaccessible")
	ErrCustomerNotFound         = errors.New("customer not found or archived in this business")
	ErrInvoiceNotFound          = errors.New("invoice not found in this business")
	ErrInvalidPaymentState      = errors.New("payment cannot be allocated in its current status")
	ErrInvalidInvoiceState      = errors.New("invoice cannot receive payment or reminder in its current status")
	ErrInvoiceCustomerMismatch  = errors.New("invoice does not belong to the payment customer")
	ErrCurrencyMismatch         = errors.New("invoice currency does not match payment currency")
	ErrAllocationExceedsPayment = errors.New("allocation total exceeds payment unallocated balance")
	ErrAllocationExceedsInvoice = errors.New("allocation amount exceeds invoice balance due")
	ErrDuplicateAllocation      = errors.New("this payment already has an allocation for that invoice")
	ErrInvalidReminderState     = errors.New("payment reminder cannot be cancelled in its current status")
	ErrVersionConflict          = errors.New("payment was modified concurrently; refresh and retry")
	ErrIdempotencyConflict      = errors.New("idempotency key was reused with different request parameters")
	ErrInvalidIfMatch           = errors.New("If-Match header must be a positive integer version")
	ErrInvalidIdempotencyKey    = errors.New("Idempotency-Key header must be 1 to 128 characters")
	ErrInvalidQueryParameter    = errors.New("invalid query parameter")
)

type PaymentMethod string

const (
	MethodCash         PaymentMethod = "cash"
	MethodUPI          PaymentMethod = "upi"
	MethodCard         PaymentMethod = "card"
	MethodBankTransfer PaymentMethod = "bank_transfer"
	MethodOther        PaymentMethod = "other"
)

type PaymentTransactionStatus string

const (
	StatusPending   PaymentTransactionStatus = "pending"
	StatusCompleted PaymentTransactionStatus = "completed"
	StatusFailed    PaymentTransactionStatus = "failed"
	StatusRefunded  PaymentTransactionStatus = "refunded"
)

type ReminderChannel string

const (
	ChannelEmail    ReminderChannel = "email"
	ChannelSMS      ReminderChannel = "sms"
	ChannelWhatsApp ReminderChannel = "whatsapp"
)

type ReminderStatus string

const (
	ReminderDraft     ReminderStatus = "draft"
	ReminderScheduled ReminderStatus = "scheduled"
	ReminderSent      ReminderStatus = "sent"
	ReminderDelivered ReminderStatus = "delivered"
	ReminderFailed    ReminderStatus = "failed"
	ReminderCancelled ReminderStatus = "cancelled"
)

type PaymentAllocation struct {
	ID            string    `json:"id"`
	PaymentID     string    `json:"paymentId"`
	InvoiceID     string    `json:"invoiceId"`
	InvoiceNumber *string   `json:"invoiceNumber,omitempty"`
	AmountMinor   int64     `json:"amountMinor"`
	CreatedAt     time.Time `json:"createdAt"`
}

type Payment struct {
	ID               string                   `json:"id"`
	BusinessID       string                   `json:"businessId"`
	CustomerID       string                   `json:"customerId"`
	CustomerName     *string                  `json:"customerName,omitempty"`
	PaymentNumber    string                   `json:"paymentNumber"`
	Method           PaymentMethod            `json:"method"`
	Status           PaymentTransactionStatus `json:"status"`
	AmountMinor      int64                    `json:"amountMinor"`
	AllocatedMinor   int64                    `json:"allocatedMinor"`
	UnallocatedMinor int64                    `json:"unallocatedMinor"`
	Currency         string                   `json:"currency"`
	Reference        *string                  `json:"reference,omitempty"`
	Notes            *string                  `json:"notes,omitempty"`
	ReceivedAt       time.Time                `json:"receivedAt"`
	RecordedBy       *string                  `json:"recordedBy,omitempty"`
	RecordedByName   *string                  `json:"recordedByName,omitempty"`
	Version          int                      `json:"version"`
	Allocations      []PaymentAllocation      `json:"allocations"`
	CreatedAt        time.Time                `json:"createdAt"`
	UpdatedAt        time.Time                `json:"updatedAt"`
}

type PaymentAllocationInput struct {
	InvoiceID   string `json:"invoiceId"`
	AmountMinor int64  `json:"amountMinor"`
}

type CreatePaymentInput struct {
	CustomerID     string                   `json:"customerId"`
	InvoiceID      *string                  `json:"invoiceId,omitempty"`
	AmountMinor    int64                    `json:"amountMinor"`
	Method         PaymentMethod            `json:"method"`
	ReceivedAt     *string                  `json:"receivedAt,omitempty"`
	Reference      *string                  `json:"reference,omitempty"`
	Notes          *string                  `json:"notes,omitempty"`
	Allocations    []PaymentAllocationInput `json:"allocations,omitempty"`
	IdempotencyKey *string                  `json:"-"`
}

type AllocatePaymentInput struct {
	Allocations     []PaymentAllocationInput `json:"allocations"`
	ExpectedVersion *int                     `json:"-"`
	IdempotencyKey  *string                  `json:"-"`
}

type ListPaymentsQuery struct {
	Query           string
	CustomerID      string
	InvoiceID       string
	Method          string
	Status          string
	UnallocatedOnly bool
	From            *time.Time
	To              *time.Time
	Limit           int
	Cursor          string
}

type PaymentReminder struct {
	ID               string          `json:"id"`
	BusinessID       string          `json:"businessId"`
	CustomerID       string          `json:"customerId"`
	CustomerName     *string         `json:"customerName,omitempty"`
	CustomerMobile   *string         `json:"customerMobile,omitempty"`
	CustomerEmail    *string         `json:"customerEmail,omitempty"`
	InvoiceID        string          `json:"invoiceId"`
	InvoiceNumber    *string         `json:"invoiceNumber,omitempty"`
	OutstandingMinor int64           `json:"outstandingMinor"`
	DueDate          time.Time       `json:"dueDate"`
	Channel          ReminderChannel `json:"channel"`
	Status           ReminderStatus  `json:"status"`
	LastSentAt       *time.Time      `json:"lastSentAt,omitempty"`
	ScheduledFor     *time.Time      `json:"scheduledFor,omitempty"`
	Message          string          `json:"message"`
	CreatedAt        time.Time       `json:"createdAt"`
	UpdatedAt        time.Time       `json:"updatedAt"`
}

type CreateReminderInput struct {
	InvoiceID      string          `json:"invoiceId"`
	Channel        ReminderChannel `json:"channel"`
	ScheduledFor   *string         `json:"scheduledFor,omitempty"`
	Message        *string         `json:"message,omitempty"`
	IdempotencyKey *string         `json:"-"`
}

type ListRemindersQuery struct {
	Status     string
	Channel    string
	CustomerID string
	InvoiceID  string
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

func IsValidPaymentMethod(m PaymentMethod) bool {
	switch m {
	case MethodCash, MethodUPI, MethodCard, MethodBankTransfer, MethodOther:
		return true
	default:
		return false
	}
}

func IsValidPaymentStatus(s PaymentTransactionStatus) bool {
	switch s {
	case StatusPending, StatusCompleted, StatusFailed, StatusRefunded:
		return true
	default:
		return false
	}
}

func IsValidReminderChannel(c ReminderChannel) bool {
	switch c {
	case ChannelEmail, ChannelSMS, ChannelWhatsApp:
		return true
	default:
		return false
	}
}

func IsValidReminderStatus(s ReminderStatus) bool {
	switch s {
	case ReminderDraft, ReminderScheduled, ReminderSent, ReminderDelivered, ReminderFailed, ReminderCancelled:
		return true
	default:
		return false
	}
}

// SumAllocations sums allocation amounts with int64 overflow protection.
func SumAllocations(allocs []PaymentAllocationInput) (int64, error) {
	var sum int64
	for _, a := range allocs {
		if a.AmountMinor <= 0 {
			return 0, &ValidationError{
				Message:     "Allocation amount must be positive",
				FieldErrors: map[string]string{"allocations": "amountMinor must be greater than zero"},
			}
		}
		if sum > math.MaxInt64-a.AmountMinor {
			return 0, &ValidationError{
				Message:     "Total allocation exceeds maximum supported value",
				FieldErrors: map[string]string{"allocations": "allocation total overflow"},
			}
		}
		sum += a.AmountMinor
	}
	return sum, nil
}

// DeriveInvoicePaymentState computes stored invoice status and order payment status after an allocation.
func DeriveInvoicePaymentState(newPaidMinor, newBalanceDueMinor int64, dueDate, now time.Time) (invoiceStatus string, orderPaymentStatus string) {
	if newBalanceDueMinor <= 0 {
		return "paid", "paid"
	}
	if newPaidMinor > 0 {
		return "partially_paid", "partially_paid"
	}
	if dueDate.Before(now) {
		return "overdue", "overdue"
	}
	return "sent", "unpaid"
}

func FormatMinorMoney(currency string, minor int64) string {
	abs := minor
	sign := ""
	if abs < 0 {
		sign = "-"
		abs = -abs
	}
	major := abs / 100
	frac := abs % 100
	if strings.EqualFold(strings.TrimSpace(currency), "INR") {
		return fmt.Sprintf("%s₹%d.%02d", sign, major, frac)
	}
	return fmt.Sprintf("%s%s %d.%02d", sign, strings.ToUpper(strings.TrimSpace(currency)), major, frac)
}

func BuildDefaultReminderMessage(customerName, invoiceNumber, currency string, outstandingMinor int64) string {
	name := strings.TrimSpace(customerName)
	if name == "" {
		name = "Customer"
	}
	invNum := strings.TrimSpace(invoiceNumber)
	if invNum == "" {
		invNum = "your invoice"
	}
	return fmt.Sprintf(
		"Hi %s, a friendly reminder that %s is due for invoice %s. Please ignore if already paid.",
		name,
		FormatMinorMoney(currency, outstandingMinor),
		invNum,
	)
}

func ParseTimestamp(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errors.New("timestamp cannot be empty")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC(), nil
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q: expected ISO-8601 timestamp or YYYY-MM-DD", raw)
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
