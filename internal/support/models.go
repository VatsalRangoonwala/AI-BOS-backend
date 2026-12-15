package support

import (
	"fmt"
	"strings"
	"time"
)

// ValidationError carries structured field-level validation failures.
type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// RequestMeta captures HTTP request provenance for audit logging and rate limiting.
type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

// SupportTicket represents a workspace-scoped support request.
type SupportTicket struct {
	ID             string    `json:"id"`
	BusinessID     string    `json:"businessId"`
	TicketNumber   string    `json:"ticketNumber"`
	Subject        string    `json:"subject"`
	Category       string    `json:"category"`
	Priority       string    `json:"priority"`
	ReplyEmail     string    `json:"replyEmail"`
	Reference      *string   `json:"reference"`
	Description    string    `json:"description"`
	AttachmentName *string   `json:"attachmentName"`
	Status         string    `json:"status"`
	LatestResponse *string   `json:"latestResponse"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// CreateSupportTicketInput represents the payload for creating a support ticket.
type CreateSupportTicketInput struct {
	Subject        string  `json:"subject"`
	Category       string  `json:"category"`
	Priority       string  `json:"priority"`
	Email          string  `json:"email"`
	Reference      *string `json:"reference"`
	Description    string  `json:"description"`
	AttachmentName *string `json:"attachmentName"`
}

// ContactInquiryInput represents the payload for a public contact inquiry.
type ContactInquiryInput struct {
	Name         string `json:"name"`
	Email        string `json:"email"`
	BusinessName string `json:"businessName"`
	Subject      string `json:"subject"`
	Message      string `json:"message"`
}

// ContactInquiryResult represents the created public contact inquiry confirmation.
type ContactInquiryResult struct {
	ID            string    `json:"id"`
	ReferenceCode string    `json:"referenceCode"`
	CreatedAt     time.Time `json:"createdAt"`
}

var validCategories = map[string]struct{}{
	"billing":   {},
	"account":   {},
	"invoices":  {},
	"inventory": {},
	"payments":  {},
	"ai":        {},
	"technical": {},
}

var validPriorities = map[string]struct{}{
	"normal": {},
	"urgent": {},
}

// IsValidCategory reports whether the category is a supported support category.
func IsValidCategory(category string) bool {
	_, ok := validCategories[strings.TrimSpace(category)]
	return ok
}

// IsValidPriority reports whether the priority is a supported support priority.
func IsValidPriority(priority string) bool {
	_, ok := validPriorities[strings.TrimSpace(priority)]
	return ok
}

func validateLength(field, value string, minLen, maxLen int, fieldErrors map[string]string) {
	length := len([]rune(value))
	if length < minLen {
		fieldErrors[field] = fmt.Sprintf("%s must be at least %d characters", field, minLen)
		return
	}
	if length > maxLen {
		fieldErrors[field] = fmt.Sprintf("%s must be at most %d characters", field, maxLen)
	}
}
