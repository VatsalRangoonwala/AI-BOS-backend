package orders

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

type OrderRepository interface {
	CreateOrder(ctx context.Context, businessID, actorID string, input CreateOrderInput, orderDate time.Time, status OrderStatus, source OrderSource, meta RequestMeta) (*Order, error)
	GetOrderByID(ctx context.Context, businessID, orderID string) (*Order, error)
	ListOrders(ctx context.Context, businessID string, query ListOrdersQuery) ([]Order, string, error)
	UpdateOrder(ctx context.Context, businessID, orderID, actorID string, input UpdateOrderInput, parsedDate *time.Time, meta RequestMeta) (*Order, error)
	TransitionOrder(ctx context.Context, businessID, orderID, actorID string, targetStatus OrderStatus, input TransitionOrderInput, meta RequestMeta) (*Order, error)
}

type Service struct {
	repo OrderRepository
}

func NewService(repo OrderRepository) *Service {
	return &Service{repo: repo}
}

func (s *Service) CreateOrder(ctx context.Context, businessID, userID string, input CreateOrderInput, meta RequestMeta) (*Order, error) {
	fieldErrors := map[string]string{}

	if uuid.Validate(strings.TrimSpace(input.CustomerID)) != nil {
		fieldErrors["customerId"] = "must be a valid UUID"
	}
	input.CustomerID = strings.TrimSpace(input.CustomerID)

	if input.OrderNumber != nil {
		trimmed := strings.TrimSpace(*input.OrderNumber)
		if trimmed == "" || len(trimmed) > 32 {
			fieldErrors["orderNumber"] = "must be 1 to 32 characters"
		}
		input.OrderNumber = &trimmed
	}

	status := StatusDraft
	if input.Status != nil {
		if !IsEditableStatus(*input.Status) {
			fieldErrors["status"] = "initial order status must be draft or pending; use /confirm to confirm"
		} else {
			status = *input.Status
		}
	}

	source := SourceWeb
	if input.Source != nil {
		if !IsValidOrderSource(*input.Source) {
			fieldErrors["source"] = "invalid order source"
		} else {
			source = *input.Source
		}
	}

	orderDate := time.Now().UTC()
	if input.OrderDate != nil {
		parsed, err := ParseOrderDate(*input.OrderDate)
		if err != nil {
			fieldErrors["orderDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			orderDate = parsed
		}
	}

	if input.DiscountMinor < 0 {
		fieldErrors["discountMinor"] = "cannot be negative"
	}
	if input.Notes != nil {
		normalized, ok := normalizeNotes(*input.Notes)
		if !ok {
			fieldErrors["notes"] = "cannot exceed 500 characters"
		}
		input.Notes = normalized
	}

	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey

	validateLineInputs(input.Items, fieldErrors)

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more order fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.CreateOrder(ctx, businessID, userID, input, orderDate, status, source, meta)
}

func (s *Service) GetOrder(ctx context.Context, businessID, orderID string) (*Order, error) {
	if uuid.Validate(orderID) != nil {
		return nil, ErrOrderNotFound
	}
	return s.repo.GetOrderByID(ctx, businessID, orderID)
}

func (s *Service) ListOrders(ctx context.Context, businessID string, query ListOrdersQuery) ([]Order, string, error) {
	if query.Status != "" && !IsValidOrderStatus(OrderStatus(query.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.CustomerID != "" && uuid.Validate(query.CustomerID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListOrders(ctx, businessID, query)
}

func (s *Service) UpdateOrder(ctx context.Context, businessID, orderID, userID string, input UpdateOrderInput, meta RequestMeta) (*Order, error) {
	if uuid.Validate(orderID) != nil {
		return nil, ErrOrderNotFound
	}

	fieldErrors := map[string]string{}

	if input.CustomerID != nil {
		trimmed := strings.TrimSpace(*input.CustomerID)
		if uuid.Validate(trimmed) != nil {
			fieldErrors["customerId"] = "must be a valid UUID"
		}
		input.CustomerID = &trimmed
	}

	var parsedDate *time.Time
	if input.OrderDate != nil {
		parsed, err := ParseOrderDate(*input.OrderDate)
		if err != nil {
			fieldErrors["orderDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			parsedDate = &parsed
		}
	}

	if input.Status != nil && !IsEditableStatus(*input.Status) {
		fieldErrors["status"] = "PATCH supports only draft or pending status; use lifecycle endpoints to confirm, process, complete, or cancel"
	}

	if input.DiscountMinor != nil && *input.DiscountMinor < 0 {
		fieldErrors["discountMinor"] = "cannot be negative"
	}

	if input.NotesProvided && input.Notes != nil {
		normalized, ok := normalizeNotes(*input.Notes)
		if !ok {
			fieldErrors["notes"] = "cannot exceed 500 characters"
		}
		input.Notes = normalized
	}

	if input.Items != nil {
		validateLineInputs(input.Items, fieldErrors)
	}

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more order fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.UpdateOrder(ctx, businessID, orderID, userID, input, parsedDate, meta)
}

func (s *Service) ConfirmOrder(ctx context.Context, businessID, orderID, userID string, input TransitionOrderInput, meta RequestMeta) (*Order, error) {
	return s.transition(ctx, businessID, orderID, userID, StatusConfirmed, input, meta)
}

func (s *Service) ProcessOrder(ctx context.Context, businessID, orderID, userID string, input TransitionOrderInput, meta RequestMeta) (*Order, error) {
	return s.transition(ctx, businessID, orderID, userID, StatusProcessing, input, meta)
}

func (s *Service) CompleteOrder(ctx context.Context, businessID, orderID, userID string, input TransitionOrderInput, meta RequestMeta) (*Order, error) {
	return s.transition(ctx, businessID, orderID, userID, StatusCompleted, input, meta)
}

func (s *Service) CancelOrder(ctx context.Context, businessID, orderID, userID string, input TransitionOrderInput, meta RequestMeta) (*Order, error) {
	if input.Reason != nil && len(strings.TrimSpace(*input.Reason)) > 500 {
		return nil, &ValidationError{
			Message:     "Cancellation reason is too long",
			FieldErrors: map[string]string{"reason": "cannot exceed 500 characters"},
		}
	}
	return s.transition(ctx, businessID, orderID, userID, StatusCancelled, input, meta)
}

func (s *Service) transition(
	ctx context.Context,
	businessID string,
	orderID string,
	userID string,
	target OrderStatus,
	input TransitionOrderInput,
	meta RequestMeta,
) (*Order, error) {
	if uuid.Validate(orderID) != nil {
		return nil, ErrOrderNotFound
	}
	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey
	return s.repo.TransitionOrder(ctx, businessID, orderID, userID, target, input, meta)
}

func normalizeNotes(raw string) (*string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 500 {
		return nil, false
	}
	if trimmed == "" {
		return nil, true
	}
	return &trimmed, true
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

func validateLineInputs(items []OrderLineInput, fieldErrors map[string]string) {
	if len(items) == 0 {
		fieldErrors["items"] = "at least one item is required"
		return
	}
	if len(items) > 100 {
		fieldErrors["items"] = "cannot exceed 100 line items"
		return
	}
	for i := range items {
		items[i].ProductID = strings.TrimSpace(items[i].ProductID)
		if uuid.Validate(items[i].ProductID) != nil {
			fieldErrors["items"] = "each item must include a valid productId UUID"
			return
		}
		if items[i].Quantity <= 0 {
			fieldErrors["items"] = "each item quantity must be at least 1"
			return
		}
		if items[i].DiscountMinor < 0 {
			fieldErrors["items"] = "item discountMinor cannot be negative"
			return
		}
	}
}
