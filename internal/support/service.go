package support

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// Store abstracts support persistence for application logic and testing.
type Store interface {
	ListTickets(ctx context.Context, businessID string) ([]SupportTicket, error)
	CreateTicket(ctx context.Context, businessID, userID, ticketNumber string, input CreateSupportTicketInput, meta RequestMeta) (*SupportTicket, error)
	CreateContactInquiry(ctx context.Context, referenceCode string, input ContactInquiryInput, ipAddress string) (*ContactInquiryResult, error)
}

// Service implements validation and persistence workflows for support tickets and contact inquiries.
type Service struct {
	store Store
}

// NewService creates a support application service.
func NewService(store Store) *Service {
	return &Service{store: store}
}

// ListTickets lists support tickets for a business workspace.
func (s *Service) ListTickets(ctx context.Context, businessID string) ([]SupportTicket, error) {
	if strings.TrimSpace(businessID) == "" {
		return nil, errors.New("business ID is required")
	}
	return s.store.ListTickets(ctx, businessID)
}

// CreateTicket validates input, allocates a ticket number, and stores the ticket.
func (s *Service) CreateTicket(ctx context.Context, businessID, userID string, input CreateSupportTicketInput, meta RequestMeta) (*SupportTicket, error) {
	if strings.TrimSpace(businessID) == "" {
		return nil, errors.New("business ID is required")
	}

	normalized, err := validateTicketInput(input)
	if err != nil {
		return nil, err
	}

	ticketNumber, err := generateReferenceCode("SUP")
	if err != nil {
		return nil, err
	}

	return s.store.CreateTicket(ctx, businessID, userID, ticketNumber, normalized, meta)
}

// SubmitContactInquiry validates public contact fields and creates an inquiry reference.
func (s *Service) SubmitContactInquiry(ctx context.Context, input ContactInquiryInput, ipAddress string) (*ContactInquiryResult, error) {
	normalized, err := validateContactInput(input)
	if err != nil {
		return nil, err
	}

	referenceCode, err := generateReferenceCode("AIB")
	if err != nil {
		return nil, err
	}

	return s.store.CreateContactInquiry(ctx, referenceCode, normalized, ipAddress)
}

func validateTicketInput(input CreateSupportTicketInput) (CreateSupportTicketInput, error) {
	fieldErrors := make(map[string]string)

	normalized := CreateSupportTicketInput{
		Subject:        strings.TrimSpace(input.Subject),
		Category:       strings.TrimSpace(input.Category),
		Priority:       strings.TrimSpace(input.Priority),
		Email:          strings.TrimSpace(input.Email),
		Reference:      normalizeOptionalString(input.Reference),
		Description:    strings.TrimSpace(input.Description),
		AttachmentName: normalizeOptionalString(input.AttachmentName),
	}

	validateLength("subject", normalized.Subject, 5, 120, fieldErrors)
	if !IsValidCategory(normalized.Category) {
		fieldErrors["category"] = "category must be one of billing, account, invoices, inventory, payments, ai, technical"
	}
	if !IsValidPriority(normalized.Priority) {
		fieldErrors["priority"] = "priority must be normal or urgent"
	}
	validateEmailField("email", normalized.Email, fieldErrors)
	validateLength("description", normalized.Description, 30, 2000, fieldErrors)

	if normalized.Reference != nil && len([]rune(*normalized.Reference)) > 40 {
		fieldErrors["reference"] = "reference must be at most 40 characters"
	}
	if normalized.AttachmentName != nil && len([]rune(*normalized.AttachmentName)) > 200 {
		fieldErrors["attachmentName"] = "attachmentName must be at most 200 characters"
	}

	if len(fieldErrors) > 0 {
		return CreateSupportTicketInput{}, &ValidationError{
			Message:     "support ticket validation failed",
			FieldErrors: fieldErrors,
		}
	}

	return normalized, nil
}

func validateContactInput(input ContactInquiryInput) (ContactInquiryInput, error) {
	fieldErrors := make(map[string]string)

	normalized := ContactInquiryInput{
		Name:         strings.TrimSpace(input.Name),
		Email:        strings.TrimSpace(input.Email),
		BusinessName: strings.TrimSpace(input.BusinessName),
		Subject:      strings.TrimSpace(input.Subject),
		Message:      strings.TrimSpace(input.Message),
	}

	validateLength("name", normalized.Name, 2, 80, fieldErrors)
	validateEmailField("email", normalized.Email, fieldErrors)
	validateLength("businessName", normalized.BusinessName, 2, 120, fieldErrors)
	validateLength("subject", normalized.Subject, 1, 120, fieldErrors)
	validateLength("message", normalized.Message, 20, 1000, fieldErrors)

	if len(fieldErrors) > 0 {
		return ContactInquiryInput{}, &ValidationError{
			Message:     "contact inquiry validation failed",
			FieldErrors: fieldErrors,
		}
	}

	return normalized, nil
}

func validateEmailField(field, value string, fieldErrors map[string]string) {
	if value == "" || len([]rune(value)) > 255 {
		fieldErrors[field] = "a valid email address is required"
		return
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Address != value || strings.ContainsAny(value, " \t\r\n") {
		fieldErrors[field] = "a valid email address is required"
	}
}

func normalizeOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func generateReferenceCode(prefix string) (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate reference code: %w", err)
	}
	return fmt.Sprintf("%s-%s", prefix, strings.ToUpper(hex.EncodeToString(buf))), nil
}
