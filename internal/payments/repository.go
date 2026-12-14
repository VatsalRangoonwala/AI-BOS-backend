package payments

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const idempotencyTTL = 24 * time.Hour

type EntitlementChecker interface {
	ConsumeWhatsAppQuotaTx(ctx context.Context, tx pgx.Tx, businessID string) error
}

type Repository struct {
	pool         *pgxpool.Pool
	entitlements EntitlementChecker
}

func NewRepository(pool *pgxpool.Pool, entitlements ...EntitlementChecker) *Repository {
	var ent EntitlementChecker
	if len(entitlements) > 0 {
		ent = entitlements[0]
	}
	return &Repository{pool: pool, entitlements: ent}
}

type lockedInvoice struct {
	ID              string
	CustomerID      string
	OrderID         *string
	InvoiceNumber   string
	Status          string
	DueDate         time.Time
	TotalMinor      int64
	AmountPaidMinor int64
	BalanceDueMinor int64
	Currency        string
}

func (r *Repository) CreatePayment(
	ctx context.Context,
	businessID string,
	actorID string,
	input CreatePaymentInput,
	receivedAt time.Time,
	allocations []PaymentAllocationInput,
	meta RequestMeta,
) (*Payment, error) {
	endpoint := "payments.create"
	reqHash := hashRequest(map[string]any{
		"customerId":  input.CustomerID,
		"invoiceId":   input.InvoiceID,
		"amountMinor": input.AmountMinor,
		"method":      input.Method,
		"receivedAt":  input.ReceivedAt,
		"reference":   input.Reference,
		"notes":       input.Notes,
		"allocations": allocations,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create payment tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[Payment](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	customerName, err := ensureActiveCustomerTx(ctx, tx, businessID, input.CustomerID)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()

	// Lock target invoices (sorted) before locking businesses row to keep lock ordering
	// consistent with IssueInvoice (invoices -> businesses) and prevent deadlocks.
	var lockedInvoices map[string]*lockedInvoice
	var totalAllocated int64
	if len(allocations) > 0 {
		totalAllocated, err = SumAllocations(allocations)
		if err != nil {
			return nil, err
		}
		if totalAllocated > input.AmountMinor {
			return nil, ErrAllocationExceedsPayment
		}
		lockedInvoices, err = lockInvoicesForAllocationTx(ctx, tx, businessID, allocations)
		if err != nil {
			return nil, err
		}
	}

	var businessCurrency, prefix string
	var seq int
	if err := tx.QueryRow(ctx, `
		SELECT currency, payment_prefix, payment_sequence
		FROM businesses
		WHERE id = $1
		FOR UPDATE
	`, businessID).Scan(&businessCurrency, &prefix, &seq); err != nil {
		return nil, fmt.Errorf("lock business payment sequence: %w", err)
	}
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[Payment](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE businesses
		SET payment_sequence = payment_sequence + 1, updated_at = NOW()
		WHERE id = $1
	`, businessID); err != nil {
		return nil, fmt.Errorf("increment payment sequence: %w", err)
	}

	paymentID := uuid.NewString()
	paymentNumber := fmt.Sprintf("%s%d", prefix, seq)

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	payment := &Payment{
		ID:               paymentID,
		BusinessID:       businessID,
		CustomerID:       input.CustomerID,
		CustomerName:     &customerName,
		PaymentNumber:    paymentNumber,
		Method:           input.Method,
		Status:           StatusCompleted,
		AmountMinor:      input.AmountMinor,
		AllocatedMinor:   totalAllocated,
		UnallocatedMinor: input.AmountMinor - totalAllocated,
		Currency:         businessCurrency,
		Reference:        input.Reference,
		Notes:            input.Notes,
		ReceivedAt:       receivedAt.UTC(),
		RecordedBy:       actorPtr,
		Version:          1,
		Allocations:      make([]PaymentAllocation, 0, len(allocations)),
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	if actorPtr != nil {
		var recorderName string
		if scanErr := tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1`, *actorPtr).Scan(&recorderName); scanErr == nil && recorderName != "" {
			payment.RecordedByName = &recorderName
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO payments (
			id, business_id, customer_id, payment_number, method, status,
			amount_minor, allocated_minor, currency, reference, notes,
			received_at, idempotency_key, created_by, version, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17
		)
	`,
		payment.ID, payment.BusinessID, payment.CustomerID, payment.PaymentNumber, string(payment.Method), string(payment.Status),
		payment.AmountMinor, payment.AllocatedMinor, payment.Currency, payment.Reference, payment.Notes,
		payment.ReceivedAt, input.IdempotencyKey, actorPtr, payment.Version, payment.CreatedAt, payment.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("insert payment: %w", err)
	}

	if len(allocations) > 0 {
		applied, err := applyAllocationsTx(ctx, tx, businessID, payment.ID, payment.CustomerID, payment.Currency, actorPtr, allocations, lockedInvoices, now)
		if err != nil {
			return nil, err
		}
		payment.Allocations = applied
	}

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, "payment", payment.ID, "payment.recorded", map[string]any{
		"paymentNumber":    payment.PaymentNumber,
		"customerId":       payment.CustomerID,
		"method":           payment.Method,
		"amountMinor":      payment.AmountMinor,
		"allocatedMinor":   payment.AllocatedMinor,
		"unallocatedMinor": payment.UnallocatedMinor,
		"currency":         payment.Currency,
		"allocationCount":  len(payment.Allocations),
	}, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 201, payment, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return lookupIdempotencyCommitted[Payment](ctx, r.pool, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create payment: %w", err)
	}
	return payment, nil
}

func (r *Repository) GetPaymentByID(ctx context.Context, businessID, paymentID string) (*Payment, error) {
	query := `
		SELECT
			p.id, p.business_id, p.customer_id, c.name, p.payment_number,
			p.method, p.status, p.amount_minor, p.allocated_minor,
			p.currency, p.reference, p.notes, p.received_at,
			p.created_by, u.full_name, p.version, p.created_at, p.updated_at
		FROM payments p
		LEFT JOIN customers c ON c.id = p.customer_id AND c.business_id = p.business_id
		LEFT JOIN users u ON u.id = p.created_by
		WHERE p.id = $1 AND p.business_id = $2
	`
	payment, err := scanPaymentRow(r.pool.QueryRow(ctx, query, paymentID, businessID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPaymentNotFound
		}
		return nil, fmt.Errorf("get payment by id: %w", err)
	}

	allocs, err := loadAllocationsForPayments(ctx, r.pool, businessID, []string{payment.ID})
	if err != nil {
		return nil, err
	}
	if list, ok := allocs[payment.ID]; ok {
		payment.Allocations = list
	}
	return payment, nil
}

func (r *Repository) ListPayments(ctx context.Context, businessID string, q ListPaymentsQuery) ([]Payment, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorReceivedAt, cursorID := decodeCursor(q.Cursor)

	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT
			p.id, p.business_id, p.customer_id, c.name, p.payment_number,
			p.method, p.status, p.amount_minor, p.allocated_minor,
			p.currency, p.reference, p.notes, p.received_at,
			p.created_by, u.full_name, p.version, p.created_at, p.updated_at
		FROM payments p
		LEFT JOIN customers c ON c.id = p.customer_id AND c.business_id = p.business_id
		LEFT JOIN users u ON u.id = p.created_by
		WHERE p.business_id = $1
	`)

	if strings.TrimSpace(q.Query) != "" {
		args = append(args, "%"+strings.TrimSpace(q.Query)+"%")
		idx := len(args)
		fmt.Fprintf(&qb, ` AND (
			p.payment_number ILIKE $%d
			OR COALESCE(p.reference, '') ILIKE $%d
			OR COALESCE(c.name, '') ILIKE $%d
			OR EXISTS (
				SELECT 1
				FROM payment_allocations pa
				JOIN invoices i ON i.id = pa.invoice_id AND i.business_id = pa.business_id
				WHERE pa.payment_id = p.id AND pa.business_id = p.business_id AND i.invoice_number ILIKE $%d
			)
		)`, idx, idx, idx, idx)
	}
	if q.CustomerID != "" {
		args = append(args, q.CustomerID)
		fmt.Fprintf(&qb, " AND p.customer_id = $%d", len(args))
	}
	if q.InvoiceID != "" {
		args = append(args, q.InvoiceID)
		fmt.Fprintf(&qb, " AND EXISTS (SELECT 1 FROM payment_allocations pa WHERE pa.payment_id = p.id AND pa.business_id = p.business_id AND pa.invoice_id = $%d)", len(args))
	}
	if q.Method != "" {
		args = append(args, q.Method)
		fmt.Fprintf(&qb, " AND p.method = $%d", len(args))
	}
	if q.Status != "" {
		args = append(args, q.Status)
		fmt.Fprintf(&qb, " AND p.status = $%d", len(args))
	}
	if q.UnallocatedOnly {
		qb.WriteString(" AND p.status = 'completed' AND p.allocated_minor < p.amount_minor")
	}
	if q.From != nil {
		args = append(args, q.From.UTC())
		fmt.Fprintf(&qb, " AND p.received_at >= $%d", len(args))
	}
	if q.To != nil {
		args = append(args, q.To.UTC())
		fmt.Fprintf(&qb, " AND p.received_at <= $%d", len(args))
	}
	if !cursorReceivedAt.IsZero() && cursorID != "" {
		args = append(args, cursorReceivedAt, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (p.received_at, p.id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY p.received_at DESC, p.id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list payments: %w", err)
	}
	defer rows.Close()

	list := make([]Payment, 0, limit)
	for rows.Next() {
		p, err := scanPaymentRow(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan payment: %w", err)
		}
		list = append(list, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate payments: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.ReceivedAt, last.ID)
	}

	if len(list) > 0 {
		ids := make([]string, len(list))
		for i := range list {
			ids[i] = list[i].ID
		}
		allocsByPayment, err := loadAllocationsForPayments(ctx, r.pool, businessID, ids)
		if err != nil {
			return nil, "", err
		}
		for i := range list {
			if allocs, ok := allocsByPayment[list[i].ID]; ok {
				list[i].Allocations = allocs
			}
		}
	}

	return list, nextCursor, nil
}

func (r *Repository) AllocatePayment(
	ctx context.Context,
	businessID string,
	paymentID string,
	actorID string,
	input AllocatePaymentInput,
	meta RequestMeta,
) (*Payment, error) {
	endpoint := fmt.Sprintf("payments.%s.allocate", paymentID)
	reqHash := hashRequest(map[string]any{
		"paymentId":       paymentID,
		"expectedVersion": input.ExpectedVersion,
		"allocations":     input.Allocations,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin allocate payment tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[Payment](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	payment, err := lockPaymentForUpdateTx(ctx, tx, businessID, paymentID)
	if err != nil {
		return nil, err
	}
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[Payment](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}
	if input.ExpectedVersion != nil && payment.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if payment.Status != StatusCompleted {
		return nil, ErrInvalidPaymentState
	}

	allocTotal, err := SumAllocations(input.Allocations)
	if err != nil {
		return nil, err
	}
	if allocTotal > payment.UnallocatedMinor {
		return nil, ErrAllocationExceedsPayment
	}

	lockedInvoices, err := lockInvoicesForAllocationTx(ctx, tx, businessID, input.Allocations)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	applied, err := applyAllocationsTx(ctx, tx, businessID, payment.ID, payment.CustomerID, payment.Currency, actorPtr, input.Allocations, lockedInvoices, now)
	if err != nil {
		return nil, err
	}

	payment.AllocatedMinor += allocTotal
	payment.UnallocatedMinor = payment.AmountMinor - payment.AllocatedMinor
	payment.Version++
	payment.UpdatedAt = now
	payment.Allocations = append(payment.Allocations, applied...)

	if _, err := tx.Exec(ctx, `
		UPDATE payments
		SET allocated_minor = $1, version = $2, updated_at = $3
		WHERE id = $4 AND business_id = $5
	`, payment.AllocatedMinor, payment.Version, payment.UpdatedAt, payment.ID, businessID); err != nil {
		return nil, fmt.Errorf("update payment allocated amount: %w", err)
	}

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, "payment", payment.ID, "payment.allocated", map[string]any{
		"paymentNumber":    payment.PaymentNumber,
		"customerId":       payment.CustomerID,
		"allocatedDelta":   allocTotal,
		"allocatedMinor":   payment.AllocatedMinor,
		"unallocatedMinor": payment.UnallocatedMinor,
		"version":          payment.Version,
	}, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 200, payment, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return lookupIdempotencyCommitted[Payment](ctx, r.pool, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit allocate payment: %w", err)
	}
	return payment, nil
}

func (r *Repository) CreateReminder(
	ctx context.Context,
	businessID string,
	actorID string,
	input CreateReminderInput,
	scheduledFor *time.Time,
	meta RequestMeta,
) (*PaymentReminder, error) {
	endpoint := "payment_reminders.create"
	reqHash := hashRequest(map[string]any{
		"invoiceId":    input.InvoiceID,
		"channel":      input.Channel,
		"scheduledFor": input.ScheduledFor,
		"message":      input.Message,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create reminder tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[PaymentReminder](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	var customerID, invoiceNumber, currency, invStatus string
	var dueDate time.Time
	var balanceDueMinor int64
	var customerName string
	var customerMobile, customerEmail *string
	err = tx.QueryRow(ctx, `
		SELECT
			i.customer_id, i.invoice_number, i.status, i.due_date, i.balance_due_minor, i.currency,
			c.name, c.phone, c.email
		FROM invoices i
		JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.id = $1 AND i.business_id = $2
		FOR UPDATE OF i
	`, input.InvoiceID, businessID).Scan(
		&customerID, &invoiceNumber, &invStatus, &dueDate, &balanceDueMinor, &currency,
		&customerName, &customerMobile, &customerEmail,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("lock invoice for reminder: %w", err)
	}
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[PaymentReminder](ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if invStatus == "draft" || invStatus == "cancelled" || invStatus == "paid" || balanceDueMinor <= 0 {
		return nil, ErrInvalidInvoiceState
	}

	if input.Channel == ChannelWhatsApp && r.entitlements != nil {
		if err := r.entitlements.ConsumeWhatsAppQuotaTx(ctx, tx, businessID); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	status := ReminderSent
	var lastSentAt *time.Time
	var normalizedScheduled *time.Time
	availableAt := now
	eventType := "payment_reminder.requested"

	if scheduledFor != nil && scheduledFor.After(now) {
		status = ReminderScheduled
		ts := scheduledFor.UTC()
		normalizedScheduled = &ts
		availableAt = ts
		eventType = "payment_reminder.scheduled"
	} else {
		lastSentAt = &now
	}

	msg := BuildDefaultReminderMessage(customerName, invoiceNumber, currency, balanceDueMinor)
	if input.Message != nil && strings.TrimSpace(*input.Message) != "" {
		msg = strings.TrimSpace(*input.Message)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	reminder := &PaymentReminder{
		ID:               uuid.NewString(),
		BusinessID:       businessID,
		CustomerID:       customerID,
		CustomerName:     &customerName,
		CustomerMobile:   customerMobile,
		CustomerEmail:    customerEmail,
		InvoiceID:        input.InvoiceID,
		InvoiceNumber:    &invoiceNumber,
		OutstandingMinor: balanceDueMinor,
		DueDate:          dueDate.UTC(),
		Channel:          input.Channel,
		Status:           status,
		LastSentAt:       lastSentAt,
		ScheduledFor:     normalizedScheduled,
		Message:          msg,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO payment_reminders (
			id, business_id, customer_id, invoice_id, channel, status,
			outstanding_minor, due_date, message, scheduled_for, last_sent_at,
			created_by, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14
		)
	`,
		reminder.ID, reminder.BusinessID, reminder.CustomerID, reminder.InvoiceID,
		string(reminder.Channel), string(reminder.Status),
		reminder.OutstandingMinor, reminder.DueDate, reminder.Message,
		reminder.ScheduledFor, reminder.LastSentAt,
		actorPtr, reminder.CreatedAt, reminder.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("insert payment reminder: %w", err)
	}

	if err := insertAuditAndOutboxTxWithAvailability(ctx, tx, businessID, actorPtr, "payment_reminder", reminder.ID, eventType, map[string]any{
		"customerId":       reminder.CustomerID,
		"invoiceId":        reminder.InvoiceID,
		"invoiceNumber":    invoiceNumber,
		"channel":          reminder.Channel,
		"status":           reminder.Status,
		"outstandingMinor": reminder.OutstandingMinor,
		"scheduledFor":     reminder.ScheduledFor,
	}, availableAt, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 201, reminder, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return lookupIdempotencyCommitted[PaymentReminder](ctx, r.pool, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create payment reminder: %w", err)
	}
	return reminder, nil
}

func (r *Repository) ListReminders(ctx context.Context, businessID string, q ListRemindersQuery) ([]PaymentReminder, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorCreatedAt, cursorID := decodeCursor(q.Cursor)

	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT
			r.id, r.business_id, r.customer_id, c.name, c.phone, c.email,
			r.invoice_id, i.invoice_number, r.outstanding_minor, r.due_date,
			r.channel, r.status, r.last_sent_at, r.scheduled_for, r.message,
			r.created_at, r.updated_at
		FROM payment_reminders r
		LEFT JOIN customers c ON c.id = r.customer_id AND c.business_id = r.business_id
		LEFT JOIN invoices i ON i.id = r.invoice_id AND i.business_id = r.business_id
		WHERE r.business_id = $1
	`)

	if q.Status != "" {
		args = append(args, q.Status)
		fmt.Fprintf(&qb, " AND r.status = $%d", len(args))
	}
	if q.Channel != "" {
		args = append(args, q.Channel)
		fmt.Fprintf(&qb, " AND r.channel = $%d", len(args))
	}
	if q.CustomerID != "" {
		args = append(args, q.CustomerID)
		fmt.Fprintf(&qb, " AND r.customer_id = $%d", len(args))
	}
	if q.InvoiceID != "" {
		args = append(args, q.InvoiceID)
		fmt.Fprintf(&qb, " AND r.invoice_id = $%d", len(args))
	}
	if !cursorCreatedAt.IsZero() && cursorID != "" {
		args = append(args, cursorCreatedAt, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (r.created_at, r.id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY r.created_at DESC, r.id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list payment reminders: %w", err)
	}
	defer rows.Close()

	list := make([]PaymentReminder, 0, limit)
	for rows.Next() {
		rem, err := scanReminderRow(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan payment reminder: %w", err)
		}
		list = append(list, *rem)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate payment reminders: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return list, nextCursor, nil
}

func (r *Repository) CancelReminder(
	ctx context.Context,
	businessID string,
	reminderID string,
	actorID string,
	idempotencyKey *string,
	meta RequestMeta,
) (*PaymentReminder, error) {
	endpoint := fmt.Sprintf("payment_reminders.%s.cancel", reminderID)
	reqHash := hashRequest(map[string]any{"reminderId": reminderID})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin cancel reminder tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if idempotencyKey != nil && *idempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[PaymentReminder](ctx, tx, businessID, endpoint, *idempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	rem, err := scanReminderRow(tx.QueryRow(ctx, `
		SELECT
			r.id, r.business_id, r.customer_id, c.name, c.phone, c.email,
			r.invoice_id, i.invoice_number, r.outstanding_minor, r.due_date,
			r.channel, r.status, r.last_sent_at, r.scheduled_for, r.message,
			r.created_at, r.updated_at
		FROM payment_reminders r
		LEFT JOIN customers c ON c.id = r.customer_id AND c.business_id = r.business_id
		LEFT JOIN invoices i ON i.id = r.invoice_id AND i.business_id = r.business_id
		WHERE r.id = $1 AND r.business_id = $2
		FOR UPDATE OF r
	`, reminderID, businessID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrReminderNotFound
		}
		return nil, fmt.Errorf("lock payment reminder: %w", err)
	}
	if idempotencyKey != nil && *idempotencyKey != "" {
		replay, found, err := checkIdempotencyTx[PaymentReminder](ctx, tx, businessID, endpoint, *idempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if rem.Status != ReminderDraft && rem.Status != ReminderScheduled {
		return nil, ErrInvalidReminderState
	}

	now := time.Now().UTC()
	rem.Status = ReminderCancelled
	rem.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE payment_reminders
		SET status = 'cancelled', updated_at = $1
		WHERE id = $2 AND business_id = $3
	`, now, rem.ID, businessID); err != nil {
		return nil, fmt.Errorf("cancel payment reminder: %w", err)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "payment_reminder.cancelled",
		AggregateType: "payment_reminder",
		AggregateID:   &rem.ID,
		Metadata: map[string]any{
			"invoiceId": rem.InvoiceID,
			"channel":   rem.Channel,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if idempotencyKey != nil && *idempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *idempotencyKey, reqHash, 200, rem, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return lookupIdempotencyCommitted[PaymentReminder](ctx, r.pool, businessID, endpoint, *idempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit cancel reminder: %w", err)
	}
	return rem, nil
}

// ProcessScheduledReminder executes a due scheduled reminder from the outbox worker.
func (r *Repository) ProcessScheduledReminder(ctx context.Context, businessID, reminderID string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin process scheduled reminder tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var invoiceID, remStatus string
	err = tx.QueryRow(ctx, `
		SELECT invoice_id, status
		FROM payment_reminders
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, reminderID, businessID).Scan(&invoiceID, &remStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("lock scheduled reminder: %w", err)
	}
	if remStatus != string(ReminderScheduled) {
		return nil
	}

	var invStatus string
	var balanceDueMinor int64
	err = tx.QueryRow(ctx, `
		SELECT status, balance_due_minor
		FROM invoices
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, invoiceID, businessID).Scan(&invStatus, &balanceDueMinor)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("lock invoice for scheduled reminder: %w", err)
	}

	now := time.Now().UTC()
	if invStatus == "cancelled" || invStatus == "paid" || balanceDueMinor <= 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE payment_reminders
			SET status = 'cancelled', updated_at = $1
			WHERE id = $2 AND business_id = $3
		`, now, reminderID, businessID); err != nil {
			return fmt.Errorf("auto-cancel settled reminder: %w", err)
		}
		return tx.Commit(ctx)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE payment_reminders
		SET status = 'sent', outstanding_minor = $1, last_sent_at = $2, updated_at = $2
		WHERE id = $3 AND business_id = $4
	`, balanceDueMinor, now, reminderID, businessID); err != nil {
		return fmt.Errorf("mark scheduled reminder sent: %w", err)
	}
	return tx.Commit(ctx)
}

// SyncOverdueInvoices transitions past-due open invoices to overdue and updates unpaid linked orders.
func (r *Repository) SyncOverdueInvoices(ctx context.Context) (int, error) {
	count, _, err := r.SyncOverdueInvoicesWithBusinesses(ctx)
	return count, err
}

// SyncOverdueInvoicesWithBusinesses transitions past-due open invoices to overdue and returns affected business IDs.
func (r *Repository) SyncOverdueInvoicesWithBusinesses(ctx context.Context) (int, []string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin sync overdue invoices tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	rows, err := tx.Query(ctx, `
		UPDATE invoices
		SET status = 'overdue', updated_at = NOW()
		WHERE status IN ('sent', 'partially_paid')
		  AND balance_due_minor > 0
		  AND due_date < NOW()
		RETURNING id, business_id, order_id, invoice_number, customer_id, balance_due_minor, currency
	`)
	if err != nil {
		return 0, nil, fmt.Errorf("mark overdue invoices: %w", err)
	}
	defer rows.Close()

	type overdueRow struct {
		id         string
		businessID string
		orderID    *string
		number     string
		customerID string
		balanceDue int64
		currency   string
	}
	var updated []overdueRow
	bizSeen := make(map[string]struct{})
	var affectedBusinesses []string
	for rows.Next() {
		var row overdueRow
		if err := rows.Scan(&row.id, &row.businessID, &row.orderID, &row.number, &row.customerID, &row.balanceDue, &row.currency); err != nil {
			return 0, nil, fmt.Errorf("scan overdue invoice: %w", err)
		}
		updated = append(updated, row)
		if _, ok := bizSeen[row.businessID]; !ok {
			bizSeen[row.businessID] = struct{}{}
			affectedBusinesses = append(affectedBusinesses, row.businessID)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("iterate overdue invoices: %w", err)
	}

	for _, row := range updated {
		if row.orderID != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE orders
				SET payment_status = 'overdue', updated_at = NOW()
				WHERE id = $1 AND business_id = $2 AND payment_status = 'unpaid'
			`, *row.orderID, row.businessID); err != nil {
				return 0, nil, fmt.Errorf("sync overdue order payment status: %w", err)
			}
		}
		payloadBytes, err := json.Marshal(map[string]any{
			"invoiceNumber":   row.number,
			"customerId":      row.customerID,
			"balanceDueMinor": row.balanceDue,
			"currency":        row.currency,
		})
		if err != nil {
			payloadBytes = []byte("{}")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO outbox_events (
				id, business_id, aggregate_type, aggregate_id, event_type, payload, available_at, created_at
			) VALUES ($1, $2, 'invoice', $3, 'invoice.overdue', $4, NOW(), NOW())
		`, uuid.NewString(), row.businessID, row.id, payloadBytes); err != nil {
			return 0, nil, fmt.Errorf("enqueue invoice.overdue outbox event: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, nil, fmt.Errorf("commit sync overdue invoices: %w", err)
	}
	return len(updated), affectedBusinesses, nil
}

func ensureActiveCustomerTx(ctx context.Context, tx pgx.Tx, businessID, customerID string) (string, error) {
	var name string
	err := tx.QueryRow(ctx, `
		SELECT name
		FROM customers
		WHERE id = $1 AND business_id = $2 AND archived_at IS NULL
	`, customerID, businessID).Scan(&name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrCustomerNotFound
		}
		return "", fmt.Errorf("check active customer: %w", err)
	}
	return name, nil
}

func lockPaymentForUpdateTx(ctx context.Context, tx pgx.Tx, businessID, paymentID string) (*Payment, error) {
	payment, err := scanPaymentRow(tx.QueryRow(ctx, `
		SELECT
			p.id, p.business_id, p.customer_id, c.name, p.payment_number,
			p.method, p.status, p.amount_minor, p.allocated_minor,
			p.currency, p.reference, p.notes, p.received_at,
			p.created_by, u.full_name, p.version, p.created_at, p.updated_at
		FROM payments p
		LEFT JOIN customers c ON c.id = p.customer_id AND c.business_id = p.business_id
		LEFT JOIN users u ON u.id = p.created_by
		WHERE p.id = $1 AND p.business_id = $2
		FOR UPDATE OF p
	`, paymentID, businessID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPaymentNotFound
		}
		return nil, fmt.Errorf("lock payment for update: %w", err)
	}

	allocs, err := loadAllocationsForPayments(ctx, tx, businessID, []string{payment.ID})
	if err != nil {
		return nil, err
	}
	if list, ok := allocs[payment.ID]; ok {
		payment.Allocations = list
	}
	return payment, nil
}

func lockInvoicesForAllocationTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	allocations []PaymentAllocationInput,
) (map[string]*lockedInvoice, error) {
	ids := make([]string, 0, len(allocations))
	for _, a := range allocations {
		ids = append(ids, a.InvoiceID)
	}
	sort.Strings(ids)

	result := make(map[string]*lockedInvoice, len(ids))
	for _, invoiceID := range ids {
		var inv lockedInvoice
		err := tx.QueryRow(ctx, `
			SELECT
				id, customer_id, order_id, invoice_number, status,
				due_date, total_minor, amount_paid_minor, balance_due_minor, currency
			FROM invoices
			WHERE id = $1 AND business_id = $2
			FOR UPDATE
		`, invoiceID, businessID).Scan(
			&inv.ID, &inv.CustomerID, &inv.OrderID, &inv.InvoiceNumber, &inv.Status,
			&inv.DueDate, &inv.TotalMinor, &inv.AmountPaidMinor, &inv.BalanceDueMinor, &inv.Currency,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrInvoiceNotFound
			}
			return nil, fmt.Errorf("lock invoice for allocation: %w", err)
		}
		result[invoiceID] = &inv
	}
	return result, nil
}

func applyAllocationsTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	paymentID string,
	paymentCustomerID string,
	paymentCurrency string,
	actorPtr *string,
	allocations []PaymentAllocationInput,
	lockedInvoices map[string]*lockedInvoice,
	now time.Time,
) ([]PaymentAllocation, error) {
	applied := make([]PaymentAllocation, 0, len(allocations))
	for _, a := range allocations {
		inv := lockedInvoices[a.InvoiceID]
		if inv == nil {
			return nil, ErrInvoiceNotFound
		}
		if inv.CustomerID != paymentCustomerID {
			return nil, ErrInvoiceCustomerMismatch
		}
		if inv.Currency != paymentCurrency {
			return nil, ErrCurrencyMismatch
		}
		if inv.Status == "draft" || inv.Status == "cancelled" || inv.Status == "paid" || inv.BalanceDueMinor <= 0 {
			return nil, ErrInvalidInvoiceState
		}
		if a.AmountMinor > inv.BalanceDueMinor {
			return nil, ErrAllocationExceedsInvoice
		}

		allocID := uuid.NewString()
		if _, err := tx.Exec(ctx, `
			INSERT INTO payment_allocations (
				id, business_id, payment_id, invoice_id, amount_minor, created_by, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, allocID, businessID, paymentID, inv.ID, a.AmountMinor, actorPtr, now); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return nil, ErrDuplicateAllocation
			}
			return nil, fmt.Errorf("insert payment allocation: %w", err)
		}

		newPaid := inv.AmountPaidMinor + a.AmountMinor
		newDue := inv.TotalMinor - newPaid
		nextInvStatus, nextOrderPayStatus := DeriveInvoicePaymentState(newPaid, newDue, inv.DueDate, now)

		if _, err := tx.Exec(ctx, `
			UPDATE invoices
			SET amount_paid_minor = $1,
			    balance_due_minor = $2,
			    status = $3,
			    version = version + 1,
			    updated_at = $4
			WHERE id = $5 AND business_id = $6
		`, newPaid, newDue, nextInvStatus, now, inv.ID, businessID); err != nil {
			return nil, fmt.Errorf("update invoice payment balance: %w", err)
		}

		if newDue == 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE payment_reminders
				SET status = 'cancelled', updated_at = $1
				WHERE business_id = $2 AND invoice_id = $3 AND status = 'scheduled'
			`, now, businessID, inv.ID); err != nil {
				return nil, fmt.Errorf("cancel settled invoice reminders: %w", err)
			}
		}

		if inv.OrderID != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE orders
				SET payment_status = $1, updated_at = $2
				WHERE id = $3 AND business_id = $4
			`, nextOrderPayStatus, now, *inv.OrderID, businessID); err != nil {
				return nil, fmt.Errorf("sync order payment status: %w", err)
			}
		}

		invNum := inv.InvoiceNumber
		applied = append(applied, PaymentAllocation{
			ID:            allocID,
			PaymentID:     paymentID,
			InvoiceID:     inv.ID,
			InvoiceNumber: &invNum,
			AmountMinor:   a.AmountMinor,
			CreatedAt:     now,
		})
	}
	return applied, nil
}

type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadAllocationsForPayments(ctx context.Context, q rowsQuerier, businessID string, paymentIDs []string) (map[string][]PaymentAllocation, error) {
	rows, err := q.Query(ctx, `
		SELECT pa.id, pa.payment_id, pa.invoice_id, i.invoice_number, pa.amount_minor, pa.created_at
		FROM payment_allocations pa
		LEFT JOIN invoices i ON i.id = pa.invoice_id AND i.business_id = pa.business_id
		WHERE pa.business_id = $1 AND pa.payment_id = ANY($2::uuid[])
		ORDER BY pa.created_at ASC, pa.id ASC
	`, businessID, paymentIDs)
	if err != nil {
		return nil, fmt.Errorf("load payment allocations: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]PaymentAllocation, len(paymentIDs))
	for rows.Next() {
		var alloc PaymentAllocation
		if err := rows.Scan(
			&alloc.ID, &alloc.PaymentID, &alloc.InvoiceID, &alloc.InvoiceNumber,
			&alloc.AmountMinor, &alloc.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan payment allocation: %w", err)
		}
		result[alloc.PaymentID] = append(result[alloc.PaymentID], alloc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate payment allocations: %w", err)
	}
	return result, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPaymentRow(row rowScanner) (*Payment, error) {
	var p Payment
	var methodStr, statusStr string
	err := row.Scan(
		&p.ID, &p.BusinessID, &p.CustomerID, &p.CustomerName, &p.PaymentNumber,
		&methodStr, &statusStr, &p.AmountMinor, &p.AllocatedMinor,
		&p.Currency, &p.Reference, &p.Notes, &p.ReceivedAt,
		&p.RecordedBy, &p.RecordedByName, &p.Version, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	p.Method = PaymentMethod(methodStr)
	p.Status = PaymentTransactionStatus(statusStr)
	p.UnallocatedMinor = p.AmountMinor - p.AllocatedMinor
	p.Allocations = make([]PaymentAllocation, 0)
	return &p, nil
}

func scanReminderRow(row rowScanner) (*PaymentReminder, error) {
	var rem PaymentReminder
	var channelStr, statusStr string
	err := row.Scan(
		&rem.ID, &rem.BusinessID, &rem.CustomerID, &rem.CustomerName, &rem.CustomerMobile, &rem.CustomerEmail,
		&rem.InvoiceID, &rem.InvoiceNumber, &rem.OutstandingMinor, &rem.DueDate,
		&channelStr, &statusStr, &rem.LastSentAt, &rem.ScheduledFor, &rem.Message,
		&rem.CreatedAt, &rem.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rem.Channel = ReminderChannel(channelStr)
	rem.Status = ReminderStatus(statusStr)
	return &rem, nil
}

func insertAuditAndOutboxTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	actorPtr *string,
	aggregateType string,
	aggregateID string,
	eventType string,
	metadata map[string]any,
	meta RequestMeta,
) error {
	return insertAuditAndOutboxTxWithAvailability(ctx, tx, businessID, actorPtr, aggregateType, aggregateID, eventType, metadata, time.Now().UTC(), meta)
}

func insertAuditAndOutboxTxWithAvailability(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	actorPtr *string,
	aggregateType string,
	aggregateID string,
	eventType string,
	metadata map[string]any,
	availableAt time.Time,
	meta RequestMeta,
) error {
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        eventType,
		AggregateType: aggregateType,
		AggregateID:   &aggregateID,
		Metadata:      metadata,
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return err
	}

	payloadBytes, err := json.Marshal(metadata)
	if err != nil {
		payloadBytes = []byte("{}")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (
			id, business_id, aggregate_type, aggregate_id, event_type, payload, available_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
	`, uuid.NewString(), businessID, aggregateType, aggregateID, eventType, payloadBytes, availableAt.UTC()); err != nil {
		return fmt.Errorf("insert outbox event: %w", err)
	}
	return nil
}

func hashRequest(payload any) string {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func checkIdempotencyTx[T any](ctx context.Context, tx pgx.Tx, businessID, endpoint, key, reqHash string) (*T, bool, error) {
	var storedHash string
	var bodyBytes []byte
	err := tx.QueryRow(ctx, `
		SELECT request_hash, response_body
		FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
	`, businessID, endpoint, key).Scan(&storedHash, &bodyBytes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("check idempotency key: %w", err)
	}
	if storedHash != reqHash {
		return nil, false, ErrIdempotencyConflict
	}
	var out T
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return nil, false, fmt.Errorf("decode idempotent response: %w", err)
	}
	return &out, true, nil
}

func saveIdempotencyTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	actorPtr *string,
	endpoint string,
	key string,
	reqHash string,
	statusCode int,
	payload any,
	now time.Time,
) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at <= NOW()
	`, businessID, endpoint, key); err != nil {
		return fmt.Errorf("prune expired idempotency key: %w", err)
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal idempotent response: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO idempotency_keys (
			id, business_id, user_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, uuid.NewString(), businessID, actorPtr, key, endpoint, reqHash, statusCode, bodyBytes, now.Add(idempotencyTTL), now)
	return err
}

func lookupIdempotencyCommitted[T any](ctx context.Context, pool *pgxpool.Pool, businessID, endpoint, key, reqHash string) (*T, error) {
	var storedHash string
	var bodyBytes []byte
	err := pool.QueryRow(ctx, `
		SELECT request_hash, response_body
		FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
	`, businessID, endpoint, key).Scan(&storedHash, &bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("lookup committed idempotency key: %w", err)
	}
	if storedHash != reqHash {
		return nil, ErrIdempotencyConflict
	}
	var out T
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return nil, fmt.Errorf("decode committed idempotent response: %w", err)
	}
	return &out, nil
}

func encodeCursor(ts time.Time, id string) string {
	raw := fmt.Sprintf("%s#%s", ts.UTC().Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cursor string) (time.Time, string) {
	if cursor == "" {
		return time.Time{}, ""
	}
	decoded, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, ""
	}
	parts := strings.Split(string(decoded), "#")
	if len(parts) != 2 {
		return time.Time{}, ""
	}
	parsedTime, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, ""
	}
	return parsedTime, parts[1]
}
