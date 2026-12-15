package support

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxStoredIPLength = 45

// Repository persists support tickets and contact inquiries in PostgreSQL.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository creates a PostgreSQL-backed support repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// ListTickets returns workspace support tickets scoped strictly to businessID.
func (r *Repository) ListTickets(ctx context.Context, businessID string) ([]SupportTicket, error) {
	const query = `
		SELECT
			id, business_id, ticket_number, subject, category, priority,
			reply_email, reference, description, attachment_name, status,
			latest_response, created_at, updated_at
		FROM support_tickets
		WHERE business_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT 100
	`

	rows, err := r.pool.Query(ctx, query, businessID)
	if err != nil {
		return nil, fmt.Errorf("list support tickets: %w", err)
	}
	defer rows.Close()

	tickets := make([]SupportTicket, 0)
	for rows.Next() {
		var ticket SupportTicket
		if err := rows.Scan(
			&ticket.ID,
			&ticket.BusinessID,
			&ticket.TicketNumber,
			&ticket.Subject,
			&ticket.Category,
			&ticket.Priority,
			&ticket.ReplyEmail,
			&ticket.Reference,
			&ticket.Description,
			&ticket.AttachmentName,
			&ticket.Status,
			&ticket.LatestResponse,
			&ticket.CreatedAt,
			&ticket.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan support ticket: %w", err)
		}
		tickets = append(tickets, ticket)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate support tickets: %w", err)
	}

	return tickets, nil
}

// CreateTicket inserts a support ticket and records an audit entry atomically.
func (r *Repository) CreateTicket(ctx context.Context, businessID, userID, ticketNumber string, input CreateSupportTicketInput, meta RequestMeta) (*SupportTicket, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin create support ticket tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userIDPtr *string
	if strings.TrimSpace(userID) != "" {
		trimmedUserID := strings.TrimSpace(userID)
		userIDPtr = &trimmedUserID
	}

	const insertQuery = `
		INSERT INTO support_tickets (
			business_id, user_id, ticket_number, subject, category, priority,
			reply_email, reference, description, attachment_name
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING
			id, business_id, ticket_number, subject, category, priority,
			reply_email, reference, description, attachment_name, status,
			latest_response, created_at, updated_at
	`

	var ticket SupportTicket
	err = tx.QueryRow(ctx, insertQuery,
		businessID,
		userIDPtr,
		ticketNumber,
		input.Subject,
		input.Category,
		input.Priority,
		input.Email,
		input.Reference,
		input.Description,
		input.AttachmentName,
	).Scan(
		&ticket.ID,
		&ticket.BusinessID,
		&ticket.TicketNumber,
		&ticket.Subject,
		&ticket.Category,
		&ticket.Priority,
		&ticket.ReplyEmail,
		&ticket.Reference,
		&ticket.Description,
		&ticket.AttachmentName,
		&ticket.Status,
		&ticket.LatestResponse,
		&ticket.CreatedAt,
		&ticket.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert support ticket: %w", err)
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        userIDPtr,
		Action:        "support_ticket.created",
		AggregateType: "support_ticket",
		AggregateID:   &ticket.ID,
		Metadata: map[string]any{
			"ticketNumber": ticket.TicketNumber,
			"category":     ticket.Category,
			"priority":     ticket.Priority,
		},
		RequestID: meta.RequestID,
		IPAddress: normalizeIPAddress(meta.IPAddress),
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, fmt.Errorf("audit support ticket: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create support ticket tx: %w", err)
	}

	return &ticket, nil
}

// CreateContactInquiry inserts a public contact inquiry row.
func (r *Repository) CreateContactInquiry(ctx context.Context, referenceCode string, input ContactInquiryInput, ipAddress string) (*ContactInquiryResult, error) {
	const insertQuery = `
		INSERT INTO contact_inquiries (
			reference_code, name, email, business_name, subject, message, ip_address
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, reference_code, created_at
	`

	var ipPtr *string
	if normalized := normalizeIPAddress(ipAddress); normalized != "" {
		ipPtr = &normalized
	}

	var result ContactInquiryResult
	err := r.pool.QueryRow(ctx, insertQuery,
		referenceCode,
		input.Name,
		input.Email,
		input.BusinessName,
		input.Subject,
		input.Message,
		ipPtr,
	).Scan(&result.ID, &result.ReferenceCode, &result.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("insert contact inquiry: %w", err)
	}

	return &result, nil
}

func normalizeIPAddress(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	if len(trimmed) > maxStoredIPLength {
		return trimmed[:maxStoredIPLength]
	}
	return trimmed
}
