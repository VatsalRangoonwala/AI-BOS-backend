package payments

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type PaymentRepository interface {
	CreatePayment(ctx context.Context, businessID, actorID string, input CreatePaymentInput, receivedAt time.Time, allocations []PaymentAllocationInput, meta RequestMeta) (*Payment, error)
	GetPaymentByID(ctx context.Context, businessID, paymentID string) (*Payment, error)
	ListPayments(ctx context.Context, businessID string, query ListPaymentsQuery) ([]Payment, string, error)
	AllocatePayment(ctx context.Context, businessID, paymentID, actorID string, input AllocatePaymentInput, meta RequestMeta) (*Payment, error)
	CreateReminder(ctx context.Context, businessID, actorID string, input CreateReminderInput, scheduledFor *time.Time, meta RequestMeta) (*PaymentReminder, error)
	ListReminders(ctx context.Context, businessID string, query ListRemindersQuery) ([]PaymentReminder, string, error)
	CancelReminder(ctx context.Context, businessID, reminderID, actorID string, idempotencyKey *string, meta RequestMeta) (*PaymentReminder, error)
}

type Service struct {
	repo PaymentRepository
}

func NewService(repo PaymentRepository) *Service {
	return &Service{repo: repo}
}

func (s *Service) RecordPayment(ctx context.Context, businessID, userID string, input CreatePaymentInput, meta RequestMeta) (*Payment, error) {
	fieldErrors := map[string]string{}

	input.CustomerID = strings.TrimSpace(input.CustomerID)
	if uuid.Validate(input.CustomerID) != nil {
		fieldErrors["customerId"] = "must be a valid UUID"
	}
	if input.AmountMinor <= 0 {
		fieldErrors["amountMinor"] = "must be greater than zero"
	}
	if !IsValidPaymentMethod(input.Method) {
		fieldErrors["method"] = "must be one of cash, upi, card, bank_transfer, other"
	}

	receivedAt := time.Now().UTC()
	if input.ReceivedAt != nil {
		parsed, err := ParseTimestamp(*input.ReceivedAt)
		if err != nil {
			fieldErrors["receivedAt"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			receivedAt = parsed
		}
	}

	if input.Reference != nil {
		norm, ok := normalizeOptionalText(*input.Reference, 80)
		if !ok {
			fieldErrors["reference"] = "cannot exceed 80 characters"
		}
		input.Reference = norm
	}
	if input.Notes != nil {
		norm, ok := normalizeOptionalText(*input.Notes, 500)
		if !ok {
			fieldErrors["notes"] = "cannot exceed 500 characters"
		}
		input.Notes = norm
	}

	if input.InvoiceID != nil {
		trimmed := strings.TrimSpace(*input.InvoiceID)
		if trimmed == "" {
			input.InvoiceID = nil
		} else if uuid.Validate(trimmed) != nil {
			fieldErrors["invoiceId"] = "must be a valid UUID"
		} else {
			input.InvoiceID = &trimmed
		}
	}

	if input.InvoiceID != nil && len(input.Allocations) > 0 {
		fieldErrors["allocations"] = "cannot specify both invoiceId and allocations"
	}

	var resolvedAllocations []PaymentAllocationInput
	if input.InvoiceID != nil && input.AmountMinor > 0 {
		resolvedAllocations = []PaymentAllocationInput{{
			InvoiceID:   *input.InvoiceID,
			AmountMinor: input.AmountMinor,
		}}
	} else if len(input.Allocations) > 0 {
		validateAllocations(input.Allocations, input.AmountMinor, fieldErrors)
		resolvedAllocations = input.Allocations
	}

	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more payment fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.CreatePayment(ctx, businessID, userID, input, receivedAt, resolvedAllocations, meta)
}

func (s *Service) GetPayment(ctx context.Context, businessID, paymentID string) (*Payment, error) {
	if uuid.Validate(paymentID) != nil {
		return nil, ErrPaymentNotFound
	}
	return s.repo.GetPaymentByID(ctx, businessID, paymentID)
}

func (s *Service) ListPayments(ctx context.Context, businessID string, query ListPaymentsQuery) ([]Payment, string, error) {
	if query.CustomerID != "" && uuid.Validate(query.CustomerID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.InvoiceID != "" && uuid.Validate(query.InvoiceID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.Method != "" && !IsValidPaymentMethod(PaymentMethod(query.Method)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.Status != "" && !IsValidPaymentStatus(PaymentTransactionStatus(query.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListPayments(ctx, businessID, query)
}

func (s *Service) AllocatePayment(ctx context.Context, businessID, paymentID, userID string, input AllocatePaymentInput, meta RequestMeta) (*Payment, error) {
	if uuid.Validate(paymentID) != nil {
		return nil, ErrPaymentNotFound
	}
	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey

	fieldErrors := map[string]string{}
	if len(input.Allocations) == 0 {
		fieldErrors["allocations"] = "at least one allocation is required"
	} else {
		validateAllocations(input.Allocations, 0, fieldErrors)
	}
	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more allocation fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.AllocatePayment(ctx, businessID, paymentID, userID, input, meta)
}

func (s *Service) CreateReminder(ctx context.Context, businessID, userID string, input CreateReminderInput, meta RequestMeta) (*PaymentReminder, error) {
	fieldErrors := map[string]string{}

	input.InvoiceID = strings.TrimSpace(input.InvoiceID)
	if uuid.Validate(input.InvoiceID) != nil {
		fieldErrors["invoiceId"] = "must be a valid UUID"
	}
	if !IsValidReminderChannel(input.Channel) {
		fieldErrors["channel"] = "must be one of email, sms, whatsapp"
	}

	var scheduledFor *time.Time
	if input.ScheduledFor != nil {
		trimmed := strings.TrimSpace(*input.ScheduledFor)
		if trimmed != "" {
			parsed, err := ParseTimestamp(trimmed)
			if err != nil {
				fieldErrors["scheduledFor"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
			} else {
				scheduledFor = &parsed
			}
		}
	}

	if input.Message != nil {
		norm, ok := normalizeOptionalText(*input.Message, 1000)
		if !ok {
			fieldErrors["message"] = "cannot exceed 1000 characters"
		}
		input.Message = norm
	}

	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more payment reminder fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.CreateReminder(ctx, businessID, userID, input, scheduledFor, meta)
}

func (s *Service) ListReminders(ctx context.Context, businessID string, query ListRemindersQuery) ([]PaymentReminder, string, error) {
	if query.Status != "" && !IsValidReminderStatus(ReminderStatus(query.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.Channel != "" && !IsValidReminderChannel(ReminderChannel(query.Channel)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.CustomerID != "" && uuid.Validate(query.CustomerID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.InvoiceID != "" && uuid.Validate(query.InvoiceID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListReminders(ctx, businessID, query)
}

func (s *Service) CancelReminder(ctx context.Context, businessID, reminderID, userID string, idempotencyKey *string, meta RequestMeta) (*PaymentReminder, error) {
	if uuid.Validate(reminderID) != nil {
		return nil, ErrReminderNotFound
	}
	normKey, err := normalizeIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	return s.repo.CancelReminder(ctx, businessID, reminderID, userID, normKey, meta)
}

func validateAllocations(allocs []PaymentAllocationInput, maxTotal int64, fieldErrors map[string]string) {
	if len(allocs) > 50 {
		fieldErrors["allocations"] = "cannot allocate to more than 50 invoices at once"
		return
	}
	seen := make(map[string]struct{}, len(allocs))
	for idx := range allocs {
		allocs[idx].InvoiceID = strings.TrimSpace(allocs[idx].InvoiceID)
		if uuid.Validate(allocs[idx].InvoiceID) != nil {
			fieldErrors[fmt.Sprintf("allocations[%d].invoiceId", idx)] = "must be a valid UUID"
			continue
		}
		if _, dup := seen[allocs[idx].InvoiceID]; dup {
			fieldErrors[fmt.Sprintf("allocations[%d].invoiceId", idx)] = "duplicate invoiceId in allocations"
			continue
		}
		seen[allocs[idx].InvoiceID] = struct{}{}
		if allocs[idx].AmountMinor <= 0 {
			fieldErrors[fmt.Sprintf("allocations[%d].amountMinor", idx)] = "must be greater than zero"
		}
	}
	if len(fieldErrors) > 0 {
		return
	}
	total, err := SumAllocations(allocs)
	if err != nil {
		fieldErrors["allocations"] = err.Error()
		return
	}
	if maxTotal > 0 && total > maxTotal {
		fieldErrors["allocations"] = "sum of allocations cannot exceed payment amountMinor"
	}
}

func normalizeOptionalText(raw string, maxLen int) (*string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	if len(trimmed) > maxLen {
		return nil, false
	}
	return &trimmed, true
}

func normalizeIdempotencyKey(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > 128 {
		return nil, ErrInvalidIdempotencyKey
	}
	return &trimmed, nil
}
