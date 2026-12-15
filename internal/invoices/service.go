package invoices

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

type InvoiceRepository interface {
	CreateInvoice(ctx context.Context, businessID, actorID string, input CreateInvoiceInput, invoiceDate, dueDate time.Time, meta RequestMeta) (*Invoice, error)
	GetInvoiceByID(ctx context.Context, businessID, invoiceID string) (*Invoice, error)
	GetInvoiceForPDF(ctx context.Context, businessID, invoiceID string) (*Invoice, BusinessSnapshot, error)
	ListInvoices(ctx context.Context, businessID string, query ListInvoicesQuery) ([]Invoice, string, error)
	UpdateInvoice(ctx context.Context, businessID, invoiceID, actorID string, input UpdateInvoiceInput, parsedInvoiceDate, parsedDueDate *time.Time, meta RequestMeta) (*Invoice, error)
	IssueInvoice(ctx context.Context, businessID, invoiceID, actorID string, input TransitionInvoiceInput, meta RequestMeta) (*Invoice, error)
	VoidInvoice(ctx context.Context, businessID, invoiceID, actorID string, input TransitionInvoiceInput, meta RequestMeta) (*Invoice, error)
	ShareInvoice(ctx context.Context, businessID, invoiceID, actorID string, channel ShareChannel, meta RequestMeta) (*ShareInvoiceResult, error)
}

type pdfFileStore interface {
	EnsureInvoicePDFFile(ctx context.Context, businessID, invoiceID string) (string, error)
	GetInvoiceFileObjectKey(ctx context.Context, businessID, fileID string) (string, error)
}

type Service struct {
	repo       InvoiceRepository
	storage    ObjectStore
	presignTTL time.Duration
}

func NewService(repo InvoiceRepository) *Service {
	return &Service{repo: repo, presignTTL: 15 * time.Minute}
}

func (s *Service) SetObjectStore(store ObjectStore, presignTTL time.Duration) {
	s.storage = store
	if presignTTL > 0 {
		s.presignTTL = presignTTL
	}
}

func (s *Service) CreateInvoice(ctx context.Context, businessID, userID string, input CreateInvoiceInput, meta RequestMeta) (*Invoice, error) {
	fieldErrors := map[string]string{}

	input.CustomerID = strings.TrimSpace(input.CustomerID)
	if uuid.Validate(input.CustomerID) != nil {
		fieldErrors["customerId"] = "must be a valid UUID"
	}

	if input.OrderID != nil {
		trimmed := strings.TrimSpace(*input.OrderID)
		if trimmed == "" {
			input.OrderID = nil
		} else if uuid.Validate(trimmed) != nil {
			fieldErrors["orderId"] = "must be a valid UUID"
		} else {
			input.OrderID = &trimmed
		}
	}

	invoiceDate := time.Now().UTC()
	if input.InvoiceDate != nil {
		parsed, err := ParseDate(*input.InvoiceDate)
		if err != nil {
			fieldErrors["invoiceDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			invoiceDate = parsed
		}
	}

	dueDate := invoiceDate.Add(7 * 24 * time.Hour)
	if input.DueDate != nil {
		parsed, err := ParseDate(*input.DueDate)
		if err != nil {
			fieldErrors["dueDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			dueDate = parsed
		}
	}

	if dueDate.Before(invoiceDate) {
		fieldErrors["dueDate"] = "must be on or after invoiceDate"
	}

	if input.DiscountMinor != nil && *input.DiscountMinor < 0 {
		fieldErrors["discountMinor"] = "cannot be negative"
	}
	if input.TaxRateBasisPoints < 0 || input.TaxRateBasisPoints > 10000 {
		fieldErrors["taxRateBasisPoints"] = "must be between 0 and 10000"
	}

	if input.Reference != nil {
		normalized, ok := normalizeOptionalText(*input.Reference, 80)
		if !ok {
			fieldErrors["reference"] = "cannot exceed 80 characters"
		}
		input.Reference = normalized
	}
	if input.Notes != nil {
		normalized, ok := normalizeOptionalText(*input.Notes, 500)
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

	// Items may be omitted only when creating from an orderId.
	if len(input.Items) == 0 {
		if input.OrderID == nil {
			fieldErrors["items"] = "at least one item is required"
		}
	} else {
		validateLineInputs(input.Items, fieldErrors)
	}

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more invoice fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.CreateInvoice(ctx, businessID, userID, input, invoiceDate, dueDate, meta)
}

func (s *Service) GetInvoice(ctx context.Context, businessID, invoiceID string) (*Invoice, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}
	return s.repo.GetInvoiceByID(ctx, businessID, invoiceID)
}

func (s *Service) RenderPDF(ctx context.Context, businessID, invoiceID string) (*Invoice, []byte, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, nil, ErrInvoiceNotFound
	}
	inv, biz, err := s.repo.GetInvoiceForPDF(ctx, businessID, invoiceID)
	if err != nil {
		return nil, nil, err
	}
	if s.storage != nil && s.storage.Enabled() && inv.PDFFileID != nil {
		if fileRepo, ok := s.repo.(pdfFileStore); ok {
			if objectKey, keyErr := fileRepo.GetInvoiceFileObjectKey(ctx, businessID, *inv.PDFFileID); keyErr == nil && objectKey != "" {
				if storedBytes, getErr := s.storage.GetObject(ctx, objectKey); getErr == nil && len(storedBytes) > 0 {
					return inv, storedBytes, nil
				}
			}
		}
	}
	pdfBytes, err := RenderInvoicePDF(inv, biz)
	if err != nil {
		return nil, nil, err
	}
	return inv, pdfBytes, nil
}

func (s *Service) GetPDFDownloadURL(ctx context.Context, businessID, invoiceID string) (*PDFURLResult, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}
	if s.storage == nil || !s.storage.Enabled() {
		return nil, ErrStorageUnavailable
	}
	fileRepo, ok := s.repo.(pdfFileStore)
	if !ok {
		return nil, ErrStorageUnavailable
	}
	inv, err := s.repo.GetInvoiceByID(ctx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	fileID, err := fileRepo.EnsureInvoicePDFFile(ctx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	objectKey, err := fileRepo.GetInvoiceFileObjectKey(ctx, businessID, fileID)
	if err != nil {
		return nil, err
	}
	filename := SanitizePDFFilename(inv.InvoiceNumber) + ".pdf"
	signedURL, expiresAt, err := s.storage.PresignGetURL(objectKey, s.presignTTL, filename)
	if err != nil {
		return nil, err
	}
	return &PDFURLResult{
		InvoiceID: inv.ID,
		URL:       signedURL,
		ExpiresAt: expiresAt,
		ObjectKey: objectKey,
		FileID:    fileID,
	}, nil
}

func (s *Service) ListInvoices(ctx context.Context, businessID string, query ListInvoicesQuery) ([]Invoice, string, error) {
	if query.Status != "" && !IsValidInvoiceStatus(InvoiceStatus(query.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.CustomerID != "" && uuid.Validate(query.CustomerID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	if query.OrderID != "" && uuid.Validate(query.OrderID) != nil {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListInvoices(ctx, businessID, query)
}

func (s *Service) UpdateInvoice(ctx context.Context, businessID, invoiceID, userID string, input UpdateInvoiceInput, meta RequestMeta) (*Invoice, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}

	fieldErrors := map[string]string{}

	if input.CustomerID != nil {
		trimmed := strings.TrimSpace(*input.CustomerID)
		if uuid.Validate(trimmed) != nil {
			fieldErrors["customerId"] = "must be a valid UUID"
		}
		input.CustomerID = &trimmed
	}

	var parsedInvoiceDate, parsedDueDate *time.Time
	if input.InvoiceDate != nil {
		parsed, err := ParseDate(*input.InvoiceDate)
		if err != nil {
			fieldErrors["invoiceDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			parsedInvoiceDate = &parsed
		}
	}
	if input.DueDate != nil {
		parsed, err := ParseDate(*input.DueDate)
		if err != nil {
			fieldErrors["dueDate"] = "must be a valid ISO-8601 timestamp or YYYY-MM-DD date"
		} else {
			parsedDueDate = &parsed
		}
	}
	if parsedInvoiceDate != nil && parsedDueDate != nil && parsedDueDate.Before(*parsedInvoiceDate) {
		fieldErrors["dueDate"] = "must be on or after invoiceDate"
	}

	if input.ReferenceProvided && input.Reference != nil {
		normalized, ok := normalizeOptionalText(*input.Reference, 80)
		if !ok {
			fieldErrors["reference"] = "cannot exceed 80 characters"
		}
		input.Reference = normalized
	}
	if input.NotesProvided && input.Notes != nil {
		normalized, ok := normalizeOptionalText(*input.Notes, 500)
		if !ok {
			fieldErrors["notes"] = "cannot exceed 500 characters"
		}
		input.Notes = normalized
	}

	if input.DiscountMinor != nil && *input.DiscountMinor < 0 {
		fieldErrors["discountMinor"] = "cannot be negative"
	}
	if input.TaxRateBasisPoints != nil && (*input.TaxRateBasisPoints < 0 || *input.TaxRateBasisPoints > 10000) {
		fieldErrors["taxRateBasisPoints"] = "must be between 0 and 10000"
	}
	if input.Items != nil {
		validateLineInputs(input.Items, fieldErrors)
	}

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more invoice fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	return s.repo.UpdateInvoice(ctx, businessID, invoiceID, userID, input, parsedInvoiceDate, parsedDueDate, meta)
}

func (s *Service) IssueInvoice(ctx context.Context, businessID, invoiceID, userID string, input TransitionInvoiceInput, meta RequestMeta) (*Invoice, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}
	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey
	return s.repo.IssueInvoice(ctx, businessID, invoiceID, userID, input, meta)
}

func (s *Service) VoidInvoice(ctx context.Context, businessID, invoiceID, userID string, input TransitionInvoiceInput, meta RequestMeta) (*Invoice, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}
	if input.Reason != nil && len(strings.TrimSpace(*input.Reason)) > 500 {
		return nil, &ValidationError{
			Message:     "Void reason is too long",
			FieldErrors: map[string]string{"reason": "cannot exceed 500 characters"},
		}
	}
	idempotencyKey, err := normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	input.IdempotencyKey = idempotencyKey
	return s.repo.VoidInvoice(ctx, businessID, invoiceID, userID, input, meta)
}

func (s *Service) ShareInvoice(ctx context.Context, businessID, invoiceID, userID string, input ShareInvoiceInput, meta RequestMeta) (*ShareInvoiceResult, error) {
	if uuid.Validate(invoiceID) != nil {
		return nil, ErrInvoiceNotFound
	}
	channel := input.Channel
	if channel == "" {
		channel = ChannelLink
	}
	if !IsValidShareChannel(channel) {
		return nil, &ValidationError{
			Message:     "Invalid share channel",
			FieldErrors: map[string]string{"channel": "must be link, email, or whatsapp"},
		}
	}
	res, err := s.repo.ShareInvoice(ctx, businessID, invoiceID, userID, channel, meta)
	if err != nil {
		return nil, err
	}
	if s.storage != nil && s.storage.Enabled() {
		if pdfRes, urlErr := s.GetPDFDownloadURL(ctx, businessID, invoiceID); urlErr == nil && pdfRes != nil && pdfRes.URL != "" {
			res.ShareURL = pdfRes.URL
		}
	}
	return res, nil
}

// SanitizePDFFilename strips unsafe characters for Content-Disposition PDF filenames.
func SanitizePDFFilename(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "invoice"
	}
	return b.String()
}

func validateLineInputs(items []InvoiceLineInput, fieldErrors map[string]string) {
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

func normalizeOptionalText(raw string, maxLen int) (*string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxLen {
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
