package customers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

func (r *Repository) Create(ctx context.Context, customer *Customer) error {
	now := time.Now().UTC()
	customer.CreatedAt = now
	customer.UpdatedAt = now
	if customer.ID == "" {
		customer.ID = uuid.NewString()
	}

	query := `
		INSERT INTO customers (
			id, business_id, name, phone, email, address, notes, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`
	_, err := r.pool.Exec(ctx, query,
		customer.ID,
		customer.BusinessID,
		customer.Name,
		customer.Phone,
		customer.Email,
		customer.Address,
		customer.Notes,
		customer.CreatedAt,
		customer.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert customer: %w", err)
	}

	return nil
}

const customerSelectFields = `
		SELECT
			c.id, c.business_id, c.name, c.phone, c.email, c.address, c.notes, c.archived_at,
			COALESCE(inv.total_billed_minor, 0)::bigint,
			COALESCE(pay.total_paid_minor, 0)::bigint,
			COALESCE(inv.outstanding_minor, 0)::bigint,
			CASE
				WHEN inv.last_invoice_at IS NOT NULL AND pay.last_payment_at IS NOT NULL THEN GREATEST(inv.last_invoice_at, pay.last_payment_at)
				ELSE COALESCE(inv.last_invoice_at, pay.last_payment_at)
			END AS last_transaction_at,
			c.created_at, c.updated_at
		FROM customers c
		LEFT JOIN LATERAL (
			SELECT
				COALESCE(SUM(total_minor), 0) AS total_billed_minor,
				COALESCE(SUM(balance_due_minor), 0) AS outstanding_minor,
				MAX(COALESCE(issued_at, invoice_date)) AS last_invoice_at
			FROM invoices
			WHERE business_id = c.business_id
			  AND customer_id = c.id
			  AND status NOT IN ('draft', 'cancelled')
		) inv ON TRUE
		LEFT JOIN LATERAL (
			SELECT
				COALESCE(SUM(amount_minor), 0) AS total_paid_minor,
				MAX(received_at) AS last_payment_at
			FROM payments
			WHERE business_id = c.business_id
			  AND customer_id = c.id
			  AND status = 'completed'
		) pay ON TRUE
`

func (r *Repository) GetByID(ctx context.Context, businessID, customerID string) (*Customer, error) {
	query := customerSelectFields + `
		WHERE c.id = $1 AND c.business_id = $2 AND c.archived_at IS NULL
	`
	var c Customer
	err := r.pool.QueryRow(ctx, query, customerID, businessID).Scan(
		&c.ID,
		&c.BusinessID,
		&c.Name,
		&c.Phone,
		&c.Email,
		&c.Address,
		&c.Notes,
		&c.ArchivedAt,
		&c.TotalBilledMinor,
		&c.TotalPaidMinor,
		&c.OutstandingMinor,
		&c.LastTransactionAt,
		&c.CreatedAt,
		&c.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrCustomerNotFound
		}
		return nil, fmt.Errorf("get customer by id: %w", err)
	}

	return &c, nil
}

func (r *Repository) Update(ctx context.Context, businessID, customerID string, input UpdateCustomerInput) (*Customer, error) {
	existing, err := r.GetByID(ctx, businessID, customerID)
	if err != nil {
		return nil, err
	}

	if input.Name == nil && input.FullName != nil {
		input.Name = input.FullName
	}
	if input.Phone == nil && input.Mobile != nil {
		input.Phone = input.Mobile
	}

	if input.Name != nil {
		trimmed := strings.TrimSpace(*input.Name)
		if trimmed == "" {
			return nil, ErrInvalidCustomerName
		}
		existing.Name = trimmed
	}
	if input.Phone != nil {
		existing.Phone = input.Phone
	}
	if input.Email != nil {
		existing.Email = input.Email
	}
	if input.Address != nil {
		existing.Address = input.Address
	}
	if input.Notes != nil {
		existing.Notes = input.Notes
	}
	existing.UpdatedAt = time.Now().UTC()

	query := `
		UPDATE customers
		SET name = $1, phone = $2, email = $3, address = $4, notes = $5, updated_at = $6
		WHERE id = $7 AND business_id = $8 AND archived_at IS NULL
	`
	tag, err := r.pool.Exec(ctx, query,
		existing.Name,
		existing.Phone,
		existing.Email,
		existing.Address,
		existing.Notes,
		existing.UpdatedAt,
		customerID,
		businessID,
	)
	if err != nil {
		return nil, fmt.Errorf("update customer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrCustomerNotFound
	}

	return existing, nil
}

func (r *Repository) Archive(ctx context.Context, businessID, customerID string) error {
	now := time.Now().UTC()
	query := `
		UPDATE customers
		SET archived_at = $1, updated_at = $1
		WHERE id = $2 AND business_id = $3 AND archived_at IS NULL
	`
	tag, err := r.pool.Exec(ctx, query, now, customerID, businessID)
	if err != nil {
		return fmt.Errorf("archive customer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrCustomerNotFound
	}

	return nil
}

func (r *Repository) List(ctx context.Context, businessID string, q ListCustomersQuery) ([]Customer, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	var cursorCreatedAt time.Time
	var cursorID string
	if q.Cursor != "" {
		decoded, err := base64.StdEncoding.DecodeString(q.Cursor)
		if err == nil {
			parts := strings.Split(string(decoded), "#")
			if len(parts) == 2 {
				if parsedTime, err := time.Parse(time.RFC3339Nano, parts[0]); err == nil {
					cursorCreatedAt = parsedTime
					cursorID = parts[1]
				}
			}
		}
	}

	args := []any{businessID}
	queryBuilder := strings.Builder{}
	queryBuilder.WriteString(customerSelectFields)
	queryBuilder.WriteString(`
		WHERE c.business_id = $1 AND c.archived_at IS NULL
	`)

	if strings.TrimSpace(q.Query) != "" {
		searchTerm := "%" + strings.TrimSpace(q.Query) + "%"
		args = append(args, searchTerm)
		paramIndex := len(args)
		fmt.Fprintf(&queryBuilder, " AND (c.name ILIKE $%d OR c.phone ILIKE $%d OR c.email ILIKE $%d)", paramIndex, paramIndex, paramIndex)
	}

	if !cursorCreatedAt.IsZero() && cursorID != "" {
		args = append(args, cursorCreatedAt, cursorID)
		paramIndex := len(args)
		fmt.Fprintf(&queryBuilder, " AND (c.created_at, c.id) < ($%d, $%d)", paramIndex-1, paramIndex)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&queryBuilder, " ORDER BY c.created_at DESC, c.id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, queryBuilder.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list customers: %w", err)
	}
	defer rows.Close()

	items := make([]Customer, 0, limit)
	for rows.Next() {
		var c Customer
		if err := rows.Scan(
			&c.ID,
			&c.BusinessID,
			&c.Name,
			&c.Phone,
			&c.Email,
			&c.Address,
			&c.Notes,
			&c.ArchivedAt,
			&c.TotalBilledMinor,
			&c.TotalPaidMinor,
			&c.OutstandingMinor,
			&c.LastTransactionAt,
			&c.CreatedAt,
			&c.UpdatedAt,
		); err != nil {
			return nil, "", fmt.Errorf("scan customer: %w", err)
		}
		items = append(items, c)
	}

	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate customers: %w", err)
	}

	nextCursor := ""
	if len(items) > limit {
		lastItem := items[limit-1]
		items = items[:limit]
		cursorRaw := fmt.Sprintf("%s#%s", lastItem.CreatedAt.Format(time.RFC3339Nano), lastItem.ID)
		nextCursor = base64.StdEncoding.EncodeToString([]byte(cursorRaw))
	}

	return items, nextCursor, nil
}

func (r *Repository) GetLedger(ctx context.Context, businessID, customerID string, limit int) (*CustomerLedgerSummary, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	if _, err := r.GetByID(ctx, businessID, customerID); err != nil {
		return nil, err
	}

	currency := "INR"
	if err := r.pool.QueryRow(ctx, `SELECT currency FROM businesses WHERE id = $1`, businessID).Scan(&currency); err != nil {
		return nil, fmt.Errorf("fetch business currency for ledger: %w", err)
	}

	now := time.Now().UTC()
	var totalBilled, allocatedMinor, outstandingMinor, overdueMinor int64
	var maxInvoiceAt *time.Time
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(total_minor), 0),
			COALESCE(SUM(amount_paid_minor), 0),
			COALESCE(SUM(balance_due_minor), 0),
			COALESCE(SUM(CASE WHEN balance_due_minor > 0 AND (status = 'overdue' OR due_date < $3) THEN balance_due_minor ELSE 0 END), 0),
			MAX(COALESCE(issued_at, invoice_date))
		FROM invoices
		WHERE business_id = $1
		  AND customer_id = $2
		  AND status NOT IN ('draft', 'cancelled')
	`, businessID, customerID, now).Scan(&totalBilled, &allocatedMinor, &outstandingMinor, &overdueMinor, &maxInvoiceAt); err != nil {
		return nil, fmt.Errorf("aggregate customer invoice ledger: %w", err)
	}

	var totalPaid, unallocatedCredit int64
	var maxPaymentAt *time.Time
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(amount_minor), 0),
			COALESCE(SUM(amount_minor - allocated_minor), 0),
			MAX(received_at)
		FROM payments
		WHERE business_id = $1
		  AND customer_id = $2
		  AND status = 'completed'
	`, businessID, customerID).Scan(&totalPaid, &unallocatedCredit, &maxPaymentAt); err != nil {
		return nil, fmt.Errorf("aggregate customer payment ledger: %w", err)
	}

	var lastTxAt *time.Time
	if maxInvoiceAt != nil && maxPaymentAt != nil {
		if maxPaymentAt.After(*maxInvoiceAt) {
			lastTxAt = maxPaymentAt
		} else {
			lastTxAt = maxInvoiceAt
		}
	} else if maxInvoiceAt != nil {
		lastTxAt = maxInvoiceAt
	} else if maxPaymentAt != nil {
		lastTxAt = maxPaymentAt
	}

	rows, err := r.pool.Query(ctx, `
		WITH raw_entries AS (
			SELECT
				i.id AS id,
				i.business_id AS business_id,
				i.customer_id AS customer_id,
				COALESCE(i.issued_at, i.invoice_date) AS tx_date,
				0 AS sort_kind,
				'invoice' AS transaction_type,
				'Invoice ' || i.invoice_number AS description,
				i.id AS reference_id,
				i.invoice_number AS reference_number,
				i.total_minor AS debit_minor,
				0::bigint AS credit_minor,
				i.created_at AS created_at
			FROM invoices i
			WHERE i.business_id = $1
			  AND i.customer_id = $2
			  AND i.status NOT IN ('draft', 'cancelled')

			UNION ALL

			SELECT
				p.id AS id,
				p.business_id AS business_id,
				p.customer_id AS customer_id,
				p.received_at AS tx_date,
				1 AS sort_kind,
				'payment' AS transaction_type,
				CASE
					WHEN p.reference IS NOT NULL AND p.reference <> '' THEN
						'Payment ' || p.payment_number || ' (' || UPPER(REPLACE(p.method, '_', ' ')) || ' · ' || p.reference || ')'
					ELSE
						'Payment ' || p.payment_number || ' (' || UPPER(REPLACE(p.method, '_', ' ')) || ')'
				END AS description,
				p.id AS reference_id,
				p.payment_number AS reference_number,
				0::bigint AS debit_minor,
				p.amount_minor AS credit_minor,
				p.created_at AS created_at
			FROM payments p
			WHERE p.business_id = $1
			  AND p.customer_id = $2
			  AND p.status = 'completed'
		),
		with_balance AS (
			SELECT
				id, business_id, customer_id, tx_date, sort_kind, transaction_type,
				description, reference_id, reference_number, debit_minor, credit_minor, created_at,
				SUM(debit_minor - credit_minor) OVER (
					ORDER BY tx_date ASC, created_at ASC, sort_kind ASC, id ASC
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
				) AS running_balance_minor
			FROM raw_entries
		)
		SELECT
			id, business_id, customer_id, tx_date, transaction_type,
			description, reference_id, reference_number, debit_minor, credit_minor, running_balance_minor
		FROM with_balance
		ORDER BY tx_date DESC, created_at DESC, sort_kind DESC, id DESC
		LIMIT $3
	`, businessID, customerID, limit)
	if err != nil {
		return nil, fmt.Errorf("query customer ledger entries: %w", err)
	}
	defer rows.Close()

	entries := make([]CustomerLedgerEntry, 0)
	for rows.Next() {
		var entry CustomerLedgerEntry
		if err := rows.Scan(
			&entry.ID,
			&entry.BusinessID,
			&entry.CustomerID,
			&entry.Date,
			&entry.TransactionType,
			&entry.Description,
			&entry.ReferenceID,
			&entry.ReferenceNumber,
			&entry.DebitMinor,
			&entry.CreditMinor,
			&entry.RunningBalanceMinor,
		); err != nil {
			return nil, fmt.Errorf("scan customer ledger entry: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate customer ledger entries: %w", err)
	}

	return &CustomerLedgerSummary{
		CustomerID:             customerID,
		TotalBilledMinor:       totalBilled,
		TotalPaidMinor:         totalPaid,
		AllocatedMinor:         allocatedMinor,
		UnallocatedCreditMinor: unallocatedCredit,
		OutstandingMinor:       outstandingMinor,
		OverdueMinor:           overdueMinor,
		Currency:               currency,
		LastTransactionAt:      lastTxAt,
		Entries:                entries,
	}, nil
}
