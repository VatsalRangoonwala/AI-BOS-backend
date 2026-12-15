package invoices

import (
	"context"
	"crypto/rand"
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
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const idempotencyTTL = 24 * time.Hour

type stockMode int

const (
	stockModeDeduct stockMode = iota
	stockModeRestore
)

type EntitlementChecker interface {
	CheckInvoiceCreationAllowedTx(ctx context.Context, tx pgx.Tx, businessID string) error
	ConsumeInvoiceQuotaTx(ctx context.Context, tx pgx.Tx, businessID string) error
	ConsumeWhatsAppQuotaTx(ctx context.Context, tx pgx.Tx, businessID string) error
}

type ObjectStore interface {
	Enabled() bool
	PutObject(ctx context.Context, key, contentType string, data []byte) error
	GetObject(ctx context.Context, key string) ([]byte, error)
	PresignGetURL(key string, ttl time.Duration, downloadFilename string) (string, time.Time, error)
}

type Repository struct {
	pool         *pgxpool.Pool
	entitlements EntitlementChecker
	storage      ObjectStore
}

func NewRepository(pool *pgxpool.Pool, entitlements ...EntitlementChecker) *Repository {
	var ent EntitlementChecker
	if len(entitlements) > 0 {
		ent = entitlements[0]
	}
	return &Repository{pool: pool, entitlements: ent}
}

func (r *Repository) SetObjectStore(store ObjectStore) {
	r.storage = store
}

type customerSnapshot struct {
	Name    string
	Address *string
}

type productSnapshot struct {
	ID             string
	Name           string
	SKU            string
	Unit           string
	SalePriceMinor int64
	Currency       string
}

func (r *Repository) CreateInvoice(
	ctx context.Context,
	businessID string,
	actorID string,
	input CreateInvoiceInput,
	invoiceDate time.Time,
	dueDate time.Time,
	meta RequestMeta,
) (*Invoice, error) {
	endpoint := "invoices.create"
	reqHash := hashRequest(map[string]any{
		"customerId":         input.CustomerID,
		"orderId":            input.OrderID,
		"invoiceDate":        input.InvoiceDate,
		"dueDate":            input.DueDate,
		"reference":          input.Reference,
		"notes":              input.Notes,
		"discountMinor":      input.DiscountMinor,
		"taxRateBasisPoints": input.TaxRateBasisPoints,
		"items":              input.Items,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create invoice tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if r.entitlements != nil {
		if err := r.entitlements.CheckInvoiceCreationAllowedTx(ctx, tx, businessID); err != nil {
			return nil, err
		}
	}

	customer, err := ensureActiveCustomerTx(ctx, tx, businessID, input.CustomerID)
	if err != nil {
		return nil, err
	}

	var businessCurrency string
	if err := tx.QueryRow(ctx, `SELECT currency FROM businesses WHERE id = $1`, businessID).Scan(&businessCurrency); err != nil {
		return nil, fmt.Errorf("fetch business currency: %w", err)
	}

	lineInputs := input.Items
	var discountMinor int64
	if input.DiscountMinor != nil {
		discountMinor = *input.DiscountMinor
	}
	ref := input.Reference

	if input.OrderID != nil && *input.OrderID != "" {
		orderLines, orderDiscount, orderNum, err := validateAndLoadOrderForInvoiceTx(ctx, tx, businessID, *input.OrderID, input.CustomerID)
		if err != nil {
			return nil, err
		}
		if len(lineInputs) == 0 {
			lineInputs = orderLines
			if input.DiscountMinor == nil {
				discountMinor = orderDiscount
			}
		}
		if ref == nil {
			ref = &orderNum
		}
	}

	pricedLines, totals, err := buildPricedLinesTx(ctx, tx, businessID, businessCurrency, lineInputs, discountMinor, input.TaxRateBasisPoints)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	invoiceID := uuid.NewString()
	draftNumber := fmt.Sprintf("DRAFT-%s", strings.ToUpper(invoiceID[:8]))

	inv := &Invoice{
		ID:                 invoiceID,
		BusinessID:         businessID,
		CustomerID:         input.CustomerID,
		CustomerName:       &customer.Name,
		OrderID:            input.OrderID,
		InvoiceNumber:      draftNumber,
		BillingAddress:     customer.Address,
		Status:             StatusDraft,
		DeliveryStatus:     DeliveryNotSent,
		InvoiceDate:        invoiceDate.UTC(),
		DueDate:            dueDate.UTC(),
		Reference:          ref,
		Notes:              input.Notes,
		SubtotalMinor:      totals.SubtotalMinor,
		DiscountMinor:      totals.DiscountMinor,
		TaxRateBasisPoints: totals.TaxRateBasisPoints,
		TaxAmountMinor:     totals.TaxAmountMinor,
		TotalMinor:         totals.TotalMinor,
		AmountPaidMinor:    0,
		BalanceDueMinor:    totals.TotalMinor,
		Currency:           businessCurrency,
		Version:            1,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	insertQuery := `
		INSERT INTO invoices (
			id, business_id, customer_id, order_id, invoice_number, billing_address,
			status, delivery_status, invoice_date, due_date, reference, notes,
			subtotal_minor, discount_minor, tax_rate_basis_points, tax_amount_minor,
			total_minor, amount_paid_minor, balance_due_minor, currency,
			created_by, version, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16,
			$17, $18, $19, $20,
			$21, $22, $23, $24
		)
	`
	if _, err := tx.Exec(ctx, insertQuery,
		inv.ID, inv.BusinessID, inv.CustomerID, inv.OrderID, inv.InvoiceNumber, inv.BillingAddress,
		string(inv.Status), string(inv.DeliveryStatus), inv.InvoiceDate, inv.DueDate, inv.Reference, inv.Notes,
		inv.SubtotalMinor, inv.DiscountMinor, inv.TaxRateBasisPoints, inv.TaxAmountMinor,
		inv.TotalMinor, inv.AmountPaidMinor, inv.BalanceDueMinor, inv.Currency,
		actorPtr, inv.Version, inv.CreatedAt, inv.UpdatedAt,
	); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrOrderAlreadyInvoiced
		}
		return nil, fmt.Errorf("insert invoice: %w", err)
	}

	items, err := insertInvoiceItemsTx(ctx, tx, businessID, inv.ID, pricedLines, now)
	if err != nil {
		return nil, err
	}
	inv.Items = items

	if inv.OrderID != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE orders SET invoice_id = $1, updated_at = $2
			WHERE id = $3 AND business_id = $4
		`, inv.ID, now, *inv.OrderID, businessID); err != nil {
			return nil, fmt.Errorf("link invoice to order: %w", err)
		}
	}

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, inv.ID, "invoice.created", map[string]any{
		"invoiceNumber": inv.InvoiceNumber,
		"customerId":    inv.CustomerID,
		"orderId":       inv.OrderID,
		"status":        inv.Status,
		"totalMinor":    inv.TotalMinor,
		"currency":      inv.Currency,
	}, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 201, inv, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return r.lookupIdempotencyCommitted(ctx, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create invoice: %w", err)
	}
	return inv, nil
}

func (r *Repository) GetInvoiceByID(ctx context.Context, businessID, invoiceID string) (*Invoice, error) {
	query := `
		SELECT
			i.id, i.business_id, i.customer_id, c.name, i.order_id, i.invoice_number, i.billing_address,
			i.status, i.delivery_status, i.invoice_date, i.due_date, i.issued_at, i.voided_at,
			i.reference, i.notes, i.subtotal_minor, i.discount_minor, i.tax_rate_basis_points,
			i.tax_amount_minor, i.total_minor, i.amount_paid_minor, i.balance_due_minor,
			i.currency, i.pdf_file_id, i.version, i.created_at, i.updated_at
		FROM invoices i
		LEFT JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.id = $1 AND i.business_id = $2
	`
	inv, err := scanInvoiceRow(r.pool.QueryRow(ctx, query, invoiceID, businessID), time.Now().UTC())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("get invoice by id: %w", err)
	}

	items, err := loadInvoiceItems(ctx, r.pool, businessID, inv.ID)
	if err != nil {
		return nil, err
	}
	inv.Items = items
	return inv, nil
}

func (r *Repository) GetInvoiceForPDF(ctx context.Context, businessID, invoiceID string) (*Invoice, BusinessSnapshot, error) {
	inv, err := r.GetInvoiceByID(ctx, businessID, invoiceID)
	if err != nil {
		return nil, BusinessSnapshot{}, err
	}
	var biz BusinessSnapshot
	if err := r.pool.QueryRow(ctx, `
		SELECT name, legal_name, phone, address, currency
		FROM businesses
		WHERE id = $1
	`, businessID).Scan(&biz.Name, &biz.LegalName, &biz.Phone, &biz.Address, &biz.Currency); err != nil {
		return nil, BusinessSnapshot{}, fmt.Errorf("load business snapshot for pdf: %w", err)
	}
	return inv, biz, nil
}

func (r *Repository) ListInvoices(ctx context.Context, businessID string, q ListInvoicesQuery) ([]Invoice, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorCreatedAt, cursorID := decodeCursor(q.Cursor)
	now := time.Now().UTC()

	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT
			i.id, i.business_id, i.customer_id, c.name, i.order_id, i.invoice_number, i.billing_address,
			i.status, i.delivery_status, i.invoice_date, i.due_date, i.issued_at, i.voided_at,
			i.reference, i.notes, i.subtotal_minor, i.discount_minor, i.tax_rate_basis_points,
			i.tax_amount_minor, i.total_minor, i.amount_paid_minor, i.balance_due_minor,
			i.currency, i.pdf_file_id, i.version, i.created_at, i.updated_at
		FROM invoices i
		LEFT JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.business_id = $1
	`)

	if strings.TrimSpace(q.Query) != "" {
		args = append(args, "%"+strings.TrimSpace(q.Query)+"%")
		idx := len(args)
		fmt.Fprintf(&qb, " AND (i.invoice_number ILIKE $%d OR COALESCE(i.reference, '') ILIKE $%d OR COALESCE(c.name, '') ILIKE $%d)", idx, idx, idx)
	}
	if q.Status != "" {
		switch InvoiceStatus(q.Status) {
		case StatusOverdue:
			args = append(args, now)
			fmt.Fprintf(&qb, " AND (i.status = 'overdue' OR (i.status IN ('sent', 'partially_paid') AND i.balance_due_minor > 0 AND i.due_date < $%d))", len(args))
		case StatusSent, StatusPartiallyPaid:
			args = append(args, q.Status, now)
			idx := len(args)
			fmt.Fprintf(&qb, " AND i.status = $%d AND (i.balance_due_minor <= 0 OR i.due_date >= $%d)", idx-1, idx)
		default:
			args = append(args, q.Status)
			fmt.Fprintf(&qb, " AND i.status = $%d", len(args))
		}
	}
	if q.CustomerID != "" {
		args = append(args, q.CustomerID)
		fmt.Fprintf(&qb, " AND i.customer_id = $%d", len(args))
	}
	if q.OrderID != "" {
		args = append(args, q.OrderID)
		fmt.Fprintf(&qb, " AND i.order_id = $%d", len(args))
	}
	if q.From != nil {
		args = append(args, q.From.UTC())
		fmt.Fprintf(&qb, " AND i.invoice_date >= $%d", len(args))
	}
	if q.To != nil {
		args = append(args, q.To.UTC())
		fmt.Fprintf(&qb, " AND i.invoice_date <= $%d", len(args))
	}
	if !cursorCreatedAt.IsZero() && cursorID != "" {
		args = append(args, cursorCreatedAt, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (i.created_at, i.id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY i.created_at DESC, i.id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list invoices: %w", err)
	}
	defer rows.Close()

	list := make([]Invoice, 0, limit)
	for rows.Next() {
		inv, err := scanInvoiceRow(rows, now)
		if err != nil {
			return nil, "", fmt.Errorf("scan invoice: %w", err)
		}
		inv.Items = make([]InvoiceItem, 0)
		list = append(list, *inv)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate invoices: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}

	if len(list) > 0 {
		ids := make([]string, len(list))
		for i := range list {
			ids[i] = list[i].ID
		}
		itemsByInv, err := loadItemsForInvoices(ctx, r.pool, businessID, ids)
		if err != nil {
			return nil, "", err
		}
		for i := range list {
			if items, ok := itemsByInv[list[i].ID]; ok {
				list[i].Items = items
			}
		}
	}

	return list, nextCursor, nil
}

func (r *Repository) UpdateInvoice(
	ctx context.Context,
	businessID string,
	invoiceID string,
	actorID string,
	input UpdateInvoiceInput,
	parsedInvoiceDate *time.Time,
	parsedDueDate *time.Time,
	meta RequestMeta,
) (*Invoice, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin update invoice tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	inv, err := lockInvoiceForUpdateTx(ctx, tx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	if input.ExpectedVersion != nil && inv.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if inv.Status != StatusDraft {
		return nil, ErrInvalidInvoiceState
	}

	if input.CustomerID != nil && *input.CustomerID != inv.CustomerID {
		if inv.OrderID != nil {
			return nil, ErrOrderCustomerMismatch
		}
		cust, err := ensureActiveCustomerTx(ctx, tx, businessID, *input.CustomerID)
		if err != nil {
			return nil, err
		}
		inv.CustomerID = *input.CustomerID
		inv.CustomerName = &cust.Name
		inv.BillingAddress = cust.Address
	}

	if parsedInvoiceDate != nil {
		inv.InvoiceDate = parsedInvoiceDate.UTC()
	}
	if parsedDueDate != nil {
		inv.DueDate = parsedDueDate.UTC()
	}
	if inv.DueDate.Before(inv.InvoiceDate) {
		return nil, &ValidationError{
			Message:     "Due date must be on or after invoice date",
			FieldErrors: map[string]string{"dueDate": "must be on or after invoiceDate"},
		}
	}

	if input.ReferenceProvided {
		inv.Reference = input.Reference
	}
	if input.NotesProvided {
		inv.Notes = input.Notes
	}

	discountToApply := inv.DiscountMinor
	if input.DiscountMinor != nil {
		discountToApply = *input.DiscountMinor
	}
	taxToApply := inv.TaxRateBasisPoints
	if input.TaxRateBasisPoints != nil {
		taxToApply = *input.TaxRateBasisPoints
	}

	now := time.Now().UTC()
	if input.Items != nil {
		pricedLines, totals, err := buildPricedLinesTx(ctx, tx, businessID, inv.Currency, input.Items, discountToApply, taxToApply)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM invoice_items WHERE invoice_id = $1 AND business_id = $2`, inv.ID, businessID); err != nil {
			return nil, fmt.Errorf("replace invoice items: %w", err)
		}
		newItems, err := insertInvoiceItemsTx(ctx, tx, businessID, inv.ID, pricedLines, now)
		if err != nil {
			return nil, err
		}
		inv.Items = newItems
		inv.SubtotalMinor = totals.SubtotalMinor
		inv.DiscountMinor = totals.DiscountMinor
		inv.TaxRateBasisPoints = totals.TaxRateBasisPoints
		inv.TaxAmountMinor = totals.TaxAmountMinor
		inv.TotalMinor = totals.TotalMinor
		inv.BalanceDueMinor = totals.TotalMinor - inv.AmountPaidMinor
	} else if input.DiscountMinor != nil || input.TaxRateBasisPoints != nil {
		existingLines := make([]PricedLine, len(inv.Items))
		for i, item := range inv.Items {
			existingLines[i] = PricedLine{
				ProductID:      item.ProductID,
				ProductName:    item.ProductName,
				SKU:            item.SKU,
				Unit:           item.Unit,
				Quantity:       item.Quantity,
				UnitPriceMinor: item.UnitPriceMinor,
				DiscountMinor:  item.DiscountMinor,
			}
		}
		totals, err := CalculateInvoiceTotals(existingLines, discountToApply, taxToApply)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE invoice_items
			SET tax_rate_basis_points = $1,
			    tax_amount_minor = ((line_total_minor * $1) + 5000) / 10000
			WHERE invoice_id = $2 AND business_id = $3
		`, taxToApply, inv.ID, businessID); err != nil {
			return nil, fmt.Errorf("recalculate invoice item taxes: %w", err)
		}
		for i := range inv.Items {
			inv.Items[i].TaxRateBasisPoints = existingLines[i].TaxRateBasisPoints
			inv.Items[i].TaxAmountMinor = existingLines[i].TaxAmountMinor
		}
		inv.DiscountMinor = totals.DiscountMinor
		inv.TaxRateBasisPoints = totals.TaxRateBasisPoints
		inv.TaxAmountMinor = totals.TaxAmountMinor
		inv.TotalMinor = totals.TotalMinor
		inv.BalanceDueMinor = totals.TotalMinor - inv.AmountPaidMinor
	}

	inv.Version++
	inv.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE invoices
		SET customer_id = $1, billing_address = $2, invoice_date = $3, due_date = $4,
		    reference = $5, notes = $6, subtotal_minor = $7, discount_minor = $8,
		    tax_rate_basis_points = $9, tax_amount_minor = $10, total_minor = $11,
		    balance_due_minor = $12, version = $13, updated_at = $14
		WHERE id = $15 AND business_id = $16
	`,
		inv.CustomerID, inv.BillingAddress, inv.InvoiceDate, inv.DueDate,
		inv.Reference, inv.Notes, inv.SubtotalMinor, inv.DiscountMinor,
		inv.TaxRateBasisPoints, inv.TaxAmountMinor, inv.TotalMinor,
		inv.BalanceDueMinor, inv.Version, inv.UpdatedAt,
		inv.ID, businessID,
	); err != nil {
		return nil, fmt.Errorf("update draft invoice: %w", err)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "invoice.updated",
		AggregateType: "invoice",
		AggregateID:   &inv.ID,
		Metadata: map[string]any{
			"invoiceNumber": inv.InvoiceNumber,
			"totalMinor":    inv.TotalMinor,
			"version":       inv.Version,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit update invoice: %w", err)
	}
	return inv, nil
}

func (r *Repository) IssueInvoice(
	ctx context.Context,
	businessID string,
	invoiceID string,
	actorID string,
	input TransitionInvoiceInput,
	meta RequestMeta,
) (*Invoice, error) {
	endpoint := fmt.Sprintf("invoices.%s.issue", invoiceID)
	reqHash := hashRequest(map[string]any{
		"invoiceId":       invoiceID,
		"expectedVersion": input.ExpectedVersion,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin issue invoice tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	inv, err := lockInvoiceForUpdateTx(ctx, tx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if input.ExpectedVersion != nil && inv.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if inv.Status != StatusDraft {
		return nil, ErrInvalidInvoiceState
	}

	if r.entitlements != nil {
		if err := r.entitlements.ConsumeInvoiceQuotaTx(ctx, tx, businessID); err != nil {
			return nil, err
		}
	}

	var prefix string
	var seq int
	if err := tx.QueryRow(ctx, `
		SELECT invoice_prefix, invoice_sequence
		FROM businesses
		WHERE id = $1
		FOR UPDATE
	`, businessID).Scan(&prefix, &seq); err != nil {
		return nil, fmt.Errorf("lock business invoice sequence: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE businesses
		SET invoice_sequence = invoice_sequence + 1, updated_at = NOW()
		WHERE id = $1
	`, businessID); err != nil {
		return nil, fmt.Errorf("increment invoice sequence: %w", err)
	}

	now := time.Now().UTC()
	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	// Standalone invoices (no linked order) deduct stock atomically when issued.
	// Order-linked invoices leave inventory lifecycle ownership on the order itself.
	if inv.OrderID == nil {
		if err := adjustInventoryForInvoiceTx(ctx, tx, businessID, inv.ID, inv.Items, actorPtr, stockModeDeduct, now); err != nil {
			return nil, err
		}
	}

	inv.InvoiceNumber = fmt.Sprintf("%s%d", prefix, seq)
	inv.Status = EffectiveInvoiceStatus(StatusSent, inv.DueDate, inv.BalanceDueMinor, now)
	inv.IssuedAt = &now
	inv.Version++
	inv.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE invoices
		SET invoice_number = $1, status = $2, issued_at = $3, version = $4, updated_at = $5
		WHERE id = $6 AND business_id = $7
	`, inv.InvoiceNumber, string(StatusSent), inv.IssuedAt, inv.Version, inv.UpdatedAt, inv.ID, businessID); err != nil {
		return nil, fmt.Errorf("issue invoice: %w", err)
	}

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, inv.ID, "invoice.issued", map[string]any{
		"invoiceNumber": inv.InvoiceNumber,
		"customerId":    inv.CustomerID,
		"orderId":       inv.OrderID,
		"totalMinor":    inv.TotalMinor,
		"currency":      inv.Currency,
		"version":       inv.Version,
	}, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 200, inv, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return r.lookupIdempotencyCommitted(ctx, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit issue invoice: %w", err)
	}
	return inv, nil
}

func (r *Repository) VoidInvoice(
	ctx context.Context,
	businessID string,
	invoiceID string,
	actorID string,
	input TransitionInvoiceInput,
	meta RequestMeta,
) (*Invoice, error) {
	endpoint := fmt.Sprintf("invoices.%s.void", invoiceID)
	reqHash := hashRequest(map[string]any{
		"invoiceId":       invoiceID,
		"expectedVersion": input.ExpectedVersion,
		"reason":          input.Reason,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin void invoice tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	inv, err := lockInvoiceForUpdateTx(ctx, tx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if input.ExpectedVersion != nil && inv.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if err := CanVoidInvoice(inv.Status, inv.AmountPaidMinor); err != nil {
		return nil, err
	}

	wasIssued := inv.IssuedAt != nil
	now := time.Now().UTC()
	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	if wasIssued && inv.OrderID == nil {
		if err := adjustInventoryForInvoiceTx(ctx, tx, businessID, inv.ID, inv.Items, actorPtr, stockModeRestore, now); err != nil {
			return nil, err
		}
	}

	if inv.OrderID != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE orders SET invoice_id = NULL, updated_at = $1
			WHERE id = $2 AND business_id = $3 AND invoice_id = $4
		`, now, *inv.OrderID, businessID, inv.ID); err != nil {
			return nil, fmt.Errorf("unlink voided invoice from order: %w", err)
		}
	}

	inv.Status = StatusCancelled
	inv.VoidedAt = &now
	inv.BalanceDueMinor = 0
	inv.Version++
	inv.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE invoices
		SET status = 'cancelled', voided_at = $1, balance_due_minor = 0, version = $2, updated_at = $3
		WHERE id = $4 AND business_id = $5
	`, inv.VoidedAt, inv.Version, inv.UpdatedAt, inv.ID, businessID); err != nil {
		return nil, fmt.Errorf("void invoice: %w", err)
	}

	payload := map[string]any{
		"invoiceNumber": inv.InvoiceNumber,
		"customerId":    inv.CustomerID,
		"wasIssued":     wasIssued,
		"version":       inv.Version,
	}
	if input.Reason != nil && strings.TrimSpace(*input.Reason) != "" {
		payload["reason"] = strings.TrimSpace(*input.Reason)
	}
	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, inv.ID, "invoice.voided", payload, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 200, inv, now); err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				return nil, err
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				_ = tx.Rollback(ctx)
				return r.lookupIdempotencyCommitted(ctx, businessID, endpoint, *input.IdempotencyKey, reqHash)
			}
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit void invoice: %w", err)
	}
	return inv, nil
}

func (r *Repository) ShareInvoice(
	ctx context.Context,
	businessID string,
	invoiceID string,
	actorID string,
	channel ShareChannel,
	meta RequestMeta,
) (*ShareInvoiceResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin share invoice tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	inv, err := lockInvoiceForUpdateTx(ctx, tx, businessID, invoiceID)
	if err != nil {
		return nil, err
	}
	if inv.Status == StatusDraft || inv.Status == StatusCancelled {
		return nil, ErrInvalidInvoiceState
	}
	if channel == ChannelWhatsApp && r.entitlements != nil {
		if err := r.entitlements.ConsumeWhatsAppQuotaTx(ctx, tx, businessID); err != nil {
			return nil, err
		}
	}

	var existingToken *string
	if err := tx.QueryRow(ctx, `SELECT share_token FROM invoices WHERE id = $1 AND business_id = $2`, inv.ID, businessID).Scan(&existingToken); err != nil {
		return nil, fmt.Errorf("fetch invoice share token: %w", err)
	}

	token := ""
	if existingToken != nil && *existingToken != "" {
		token = *existingToken
	} else {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return nil, fmt.Errorf("generate share token: %w", err)
		}
		token = hex.EncodeToString(raw)
	}

	nextDelivery := inv.DeliveryStatus
	if (channel == ChannelEmail || channel == ChannelWhatsApp) &&
		(inv.DeliveryStatus == DeliveryNotSent || inv.DeliveryStatus == DeliveryFailed) {
		nextDelivery = DeliverySent
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE invoices
		SET share_token = $1, delivery_status = $2, version = version + 1, updated_at = $3
		WHERE id = $4 AND business_id = $5
	`, token, string(nextDelivery), now, inv.ID, businessID); err != nil {
		return nil, fmt.Errorf("update invoice share metadata: %w", err)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	shareURL := fmt.Sprintf("/api/v1/businesses/%s/invoices/%s/pdf?shareToken=%s", businessID, inv.ID, token)
	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, inv.ID, "invoice.shared", map[string]any{
		"invoiceNumber":  inv.InvoiceNumber,
		"customerId":     inv.CustomerID,
		"channel":        channel,
		"deliveryStatus": nextDelivery,
	}, meta); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit share invoice: %w", err)
	}

	return &ShareInvoiceResult{
		InvoiceID:      inv.ID,
		Channel:        channel,
		DeliveryStatus: nextDelivery,
		ShareURL:       shareURL,
	}, nil
}

// EnsureInvoicePDFFile generates, optionally uploads to object storage, and registers PDF artifact metadata in files.
func (r *Repository) EnsureInvoicePDFFile(ctx context.Context, businessID, invoiceID string) (string, error) {
	inv, biz, err := r.GetInvoiceForPDF(ctx, businessID, invoiceID)
	if err != nil {
		return "", err
	}
	pdfBytes, err := RenderInvoicePDF(inv, biz)
	if err != nil {
		return "", fmt.Errorf("render invoice pdf: %w", err)
	}

	sum := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(sum[:])
	objectKey := fmt.Sprintf("businesses/%s/invoices/%s/v%d.pdf", businessID, invoiceID, inv.Version)
	visibility := "private"

	if r.storage != nil && r.storage.Enabled() {
		if err := r.storage.PutObject(ctx, objectKey, "application/pdf", pdfBytes); err != nil {
			return "", fmt.Errorf("upload invoice pdf: %w", err)
		}
		visibility = "signed"
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin ensure pdf file tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	fileID := uuid.NewString()
	err = tx.QueryRow(ctx, `
		INSERT INTO files (
			id, business_id, object_key, media_type, size_bytes, checksum_sha256, visibility, lifecycle_status
		) VALUES ($1, $2, $3, 'application/pdf', $4, $5, $6, 'ready')
		ON CONFLICT (business_id, object_key) DO UPDATE
		SET size_bytes = EXCLUDED.size_bytes,
		    checksum_sha256 = EXCLUDED.checksum_sha256,
		    visibility = EXCLUDED.visibility,
		    lifecycle_status = 'ready'
		RETURNING id
	`, fileID, businessID, objectKey, int64(len(pdfBytes)), checksum, visibility).Scan(&fileID)
	if err != nil {
		return "", fmt.Errorf("upsert invoice pdf file: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE invoices
		SET pdf_file_id = $1, updated_at = NOW()
		WHERE id = $2 AND business_id = $3
	`, fileID, invoiceID, businessID); err != nil {
		return "", fmt.Errorf("attach pdf file to invoice: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit ensure pdf file: %w", err)
	}
	return fileID, nil
}

func (r *Repository) GetInvoiceFileObjectKey(ctx context.Context, businessID, fileID string) (string, error) {
	var objectKey string
	err := r.pool.QueryRow(ctx, `
		SELECT object_key
		FROM files
		WHERE id = $1 AND business_id = $2 AND lifecycle_status = 'ready'
	`, fileID, businessID).Scan(&objectKey)
	if err != nil {
		return "", err
	}
	return objectKey, nil
}

func ensureActiveCustomerTx(ctx context.Context, tx pgx.Tx, businessID, customerID string) (customerSnapshot, error) {
	var snap customerSnapshot
	err := tx.QueryRow(ctx, `
		SELECT name, address
		FROM customers
		WHERE id = $1 AND business_id = $2 AND archived_at IS NULL
	`, customerID, businessID).Scan(&snap.Name, &snap.Address)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return customerSnapshot{}, ErrCustomerNotFound
		}
		return customerSnapshot{}, fmt.Errorf("check active customer: %w", err)
	}
	return snap, nil
}

func validateAndLoadOrderForInvoiceTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	orderID string,
	customerID string,
) ([]InvoiceLineInput, int64, string, error) {
	var ordCustomerID, ordStatus, ordNumber string
	var ordInvoiceID *string
	var ordDiscount int64
	err := tx.QueryRow(ctx, `
		SELECT customer_id, status, order_number, invoice_id, discount_minor
		FROM orders
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, orderID, businessID).Scan(&ordCustomerID, &ordStatus, &ordNumber, &ordInvoiceID, &ordDiscount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, "", ErrOrderNotFound
		}
		return nil, 0, "", fmt.Errorf("lock linked order: %w", err)
	}
	if ordStatus == "cancelled" {
		return nil, 0, "", ErrOrderCancelled
	}
	if ordInvoiceID != nil {
		return nil, 0, "", ErrOrderAlreadyInvoiced
	}
	if ordCustomerID != customerID {
		return nil, 0, "", ErrOrderCustomerMismatch
	}

	rows, err := tx.Query(ctx, `
		SELECT product_id, quantity, discount_minor
		FROM order_items
		WHERE order_id = $1 AND business_id = $2
		ORDER BY sort_order ASC, id ASC
	`, orderID, businessID)
	if err != nil {
		return nil, 0, "", fmt.Errorf("load linked order items: %w", err)
	}
	defer rows.Close()

	lines := make([]InvoiceLineInput, 0)
	for rows.Next() {
		var l InvoiceLineInput
		if err := rows.Scan(&l.ProductID, &l.Quantity, &l.DiscountMinor); err != nil {
			return nil, 0, "", fmt.Errorf("scan linked order item: %w", err)
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, "", fmt.Errorf("iterate linked order items: %w", err)
	}

	return lines, ordDiscount, ordNumber, nil
}

func buildPricedLinesTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	businessCurrency string,
	lineInputs []InvoiceLineInput,
	invoiceDiscountMinor int64,
	taxRateBasisPoints int,
) ([]PricedLine, InvoiceTotals, error) {
	seen := make(map[string]struct{}, len(lineInputs))
	uniqueIDs := make([]string, 0, len(lineInputs))
	for _, item := range lineInputs {
		if _, ok := seen[item.ProductID]; !ok {
			seen[item.ProductID] = struct{}{}
			uniqueIDs = append(uniqueIDs, item.ProductID)
		}
	}

	rows, err := tx.Query(ctx, `
		SELECT id, name, sku, unit, sale_price_minor, currency
		FROM products
		WHERE business_id = $1 AND id = ANY($2::uuid[]) AND archived_at IS NULL
	`, businessID, uniqueIDs)
	if err != nil {
		return nil, InvoiceTotals{}, fmt.Errorf("fetch invoice products: %w", err)
	}
	defer rows.Close()

	productsByID := make(map[string]productSnapshot, len(uniqueIDs))
	for rows.Next() {
		var p productSnapshot
		if err := rows.Scan(&p.ID, &p.Name, &p.SKU, &p.Unit, &p.SalePriceMinor, &p.Currency); err != nil {
			return nil, InvoiceTotals{}, fmt.Errorf("scan invoice product: %w", err)
		}
		productsByID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, InvoiceTotals{}, fmt.Errorf("iterate invoice products: %w", err)
	}

	pricedLines := make([]PricedLine, 0, len(lineInputs))
	for _, input := range lineInputs {
		prod, ok := productsByID[input.ProductID]
		if !ok {
			return nil, InvoiceTotals{}, ErrProductNotFound
		}
		if prod.Currency != businessCurrency {
			return nil, InvoiceTotals{}, ErrCurrencyMismatch
		}
		pricedLines = append(pricedLines, PricedLine{
			ProductID:      prod.ID,
			ProductName:    prod.Name,
			SKU:            prod.SKU,
			Unit:           prod.Unit,
			Quantity:       input.Quantity,
			UnitPriceMinor: prod.SalePriceMinor,
			DiscountMinor:  input.DiscountMinor,
		})
	}

	totals, err := CalculateInvoiceTotals(pricedLines, invoiceDiscountMinor, taxRateBasisPoints)
	if err != nil {
		return nil, InvoiceTotals{}, err
	}
	return pricedLines, totals, nil
}

func insertInvoiceItemsTx(ctx context.Context, tx pgx.Tx, businessID, invoiceID string, lines []PricedLine, now time.Time) ([]InvoiceItem, error) {
	items := make([]InvoiceItem, 0, len(lines))
	insertQuery := `
		INSERT INTO invoice_items (
			id, business_id, invoice_id, product_id, product_name, sku, unit,
			quantity, unit_price_minor, discount_minor, tax_rate_basis_points,
			tax_amount_minor, line_total_minor, sort_order, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
	`
	for idx, line := range lines {
		item := InvoiceItem{
			ID:                 uuid.NewString(),
			ProductID:          line.ProductID,
			ProductName:        line.ProductName,
			SKU:                line.SKU,
			Unit:               line.Unit,
			Quantity:           line.Quantity,
			UnitPriceMinor:     line.UnitPriceMinor,
			DiscountMinor:      line.DiscountMinor,
			TaxRateBasisPoints: line.TaxRateBasisPoints,
			TaxAmountMinor:     line.TaxAmountMinor,
			LineTotalMinor:     line.LineTotalMinor,
		}
		if _, err := tx.Exec(ctx, insertQuery,
			item.ID, businessID, invoiceID, item.ProductID, item.ProductName, item.SKU, item.Unit,
			item.Quantity, item.UnitPriceMinor, item.DiscountMinor, item.TaxRateBasisPoints,
			item.TaxAmountMinor, item.LineTotalMinor, idx, now,
		); err != nil {
			return nil, fmt.Errorf("insert invoice item: %w", err)
		}
		items = append(items, item)
	}
	return items, nil
}

func lockInvoiceForUpdateTx(ctx context.Context, tx pgx.Tx, businessID, invoiceID string) (*Invoice, error) {
	query := `
		SELECT
			i.id, i.business_id, i.customer_id, c.name, i.order_id, i.invoice_number, i.billing_address,
			i.status, i.delivery_status, i.invoice_date, i.due_date, i.issued_at, i.voided_at,
			i.reference, i.notes, i.subtotal_minor, i.discount_minor, i.tax_rate_basis_points,
			i.tax_amount_minor, i.total_minor, i.amount_paid_minor, i.balance_due_minor,
			i.currency, i.pdf_file_id, i.version, i.created_at, i.updated_at
		FROM invoices i
		LEFT JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.id = $1 AND i.business_id = $2
		FOR UPDATE OF i
	`
	inv, err := scanInvoiceRow(tx.QueryRow(ctx, query, invoiceID, businessID), time.Now().UTC())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvoiceNotFound
		}
		return nil, fmt.Errorf("lock invoice for update: %w", err)
	}
	items, err := loadInvoiceItems(ctx, tx, businessID, inv.ID)
	if err != nil {
		return nil, err
	}
	inv.Items = items
	return inv, nil
}

type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadInvoiceItems(ctx context.Context, q rowsQuerier, businessID, invoiceID string) ([]InvoiceItem, error) {
	rows, err := q.Query(ctx, `
		SELECT id, product_id, product_name, sku, unit, quantity,
		       unit_price_minor, discount_minor, tax_rate_basis_points,
		       tax_amount_minor, line_total_minor
		FROM invoice_items
		WHERE invoice_id = $1 AND business_id = $2
		ORDER BY sort_order ASC, id ASC
	`, invoiceID, businessID)
	if err != nil {
		return nil, fmt.Errorf("load invoice items: %w", err)
	}
	defer rows.Close()

	items := make([]InvoiceItem, 0)
	for rows.Next() {
		var item InvoiceItem
		if err := rows.Scan(
			&item.ID, &item.ProductID, &item.ProductName, &item.SKU, &item.Unit, &item.Quantity,
			&item.UnitPriceMinor, &item.DiscountMinor, &item.TaxRateBasisPoints,
			&item.TaxAmountMinor, &item.LineTotalMinor,
		); err != nil {
			return nil, fmt.Errorf("scan invoice item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate invoice items: %w", err)
	}
	return items, nil
}

func loadItemsForInvoices(ctx context.Context, q rowsQuerier, businessID string, invoiceIDs []string) (map[string][]InvoiceItem, error) {
	rows, err := q.Query(ctx, `
		SELECT invoice_id, id, product_id, product_name, sku, unit, quantity,
		       unit_price_minor, discount_minor, tax_rate_basis_points,
		       tax_amount_minor, line_total_minor
		FROM invoice_items
		WHERE business_id = $1 AND invoice_id = ANY($2::uuid[])
		ORDER BY invoice_id, sort_order ASC, id ASC
	`, businessID, invoiceIDs)
	if err != nil {
		return nil, fmt.Errorf("load invoice items batch: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]InvoiceItem, len(invoiceIDs))
	for rows.Next() {
		var invoiceID string
		var item InvoiceItem
		if err := rows.Scan(
			&invoiceID, &item.ID, &item.ProductID, &item.ProductName, &item.SKU, &item.Unit, &item.Quantity,
			&item.UnitPriceMinor, &item.DiscountMinor, &item.TaxRateBasisPoints,
			&item.TaxAmountMinor, &item.LineTotalMinor,
		); err != nil {
			return nil, fmt.Errorf("scan invoice item batch: %w", err)
		}
		result[invoiceID] = append(result[invoiceID], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate invoice items batch: %w", err)
	}
	return result, nil
}

func adjustInventoryForInvoiceTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	invoiceID string,
	items []InvoiceItem,
	actorPtr *string,
	mode stockMode,
	now time.Time,
) error {
	qtyByProduct := make(map[string]int, len(items))
	productIDs := make([]string, 0, len(items))
	for _, item := range items {
		if _, seen := qtyByProduct[item.ProductID]; !seen {
			productIDs = append(productIDs, item.ProductID)
		}
		qtyByProduct[item.ProductID] += item.Quantity
	}
	sort.Strings(productIDs)

	for _, productID := range productIDs {
		qty := qtyByProduct[productID]
		var onHand, reserved int
		err := tx.QueryRow(ctx, `
			SELECT on_hand, reserved
			FROM inventory_balances
			WHERE business_id = $1 AND product_id = $2
			FOR UPDATE
		`, businessID, productID).Scan(&onHand, &reserved)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				var active bool
				if checkErr := tx.QueryRow(ctx, `
					SELECT EXISTS(SELECT 1 FROM products WHERE id = $1 AND business_id = $2 AND archived_at IS NULL)
				`, productID, businessID).Scan(&active); checkErr != nil {
					return fmt.Errorf("verify product existence: %w", checkErr)
				}
				if !active {
					return ErrProductNotFound
				}
				if _, initErr := tx.Exec(ctx, `
					INSERT INTO inventory_balances (business_id, product_id, on_hand, reserved, version, updated_at)
					VALUES ($1, $2, 0, 0, 1, $3)
				`, businessID, productID, now); initErr != nil {
					return fmt.Errorf("initialize inventory balance: %w", initErr)
				}
				onHand = 0
				reserved = 0
			} else {
				return fmt.Errorf("lock inventory balance: %w", err)
			}
		}

		var newOnHand, signedDelta int
		var moveType, note string

		switch mode {
		case stockModeDeduct:
			if onHand-reserved < qty {
				return ErrInsufficientStock
			}
			newOnHand = onHand - qty
			signedDelta = -qty
			moveType = "sale"
			note = "Direct invoice issue stock deduction"
		case stockModeRestore:
			newOnHand = onHand + qty
			signedDelta = qty
			moveType = "returned"
			note = "Invoice void compensating stock restoration"
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO stock_movements (
				id, business_id, product_id, quantity, movement_type,
				source_type, source_id, notes, created_by, occurred_at, created_at
			) VALUES ($1, $2, $3, $4, $5, 'invoice', $6, $7, $8, $9, $9)
		`, uuid.NewString(), businessID, productID, signedDelta, moveType, invoiceID, note, actorPtr, now); err != nil {
			return fmt.Errorf("insert invoice stock movement: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			UPDATE inventory_balances
			SET on_hand = $1, version = version + 1, updated_at = $2
			WHERE business_id = $3 AND product_id = $4
		`, newOnHand, now, businessID, productID); err != nil {
			return fmt.Errorf("update inventory balance: %w", err)
		}

		if err := outbox.EmitLowStockIfCrossedTx(ctx, tx, businessID, productID, onHand-reserved, newOnHand-reserved, newOnHand, reserved, now); err != nil {
			return err
		}
	}
	return nil
}

func insertAuditAndOutboxTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	actorPtr *string,
	invoiceID string,
	eventType string,
	metadata map[string]any,
	meta RequestMeta,
) error {
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        eventType,
		AggregateType: "invoice",
		AggregateID:   &invoiceID,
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
		) VALUES ($1, $2, 'invoice', $3, $4, $5, NOW(), NOW())
	`, uuid.NewString(), businessID, invoiceID, eventType, payloadBytes); err != nil {
		return fmt.Errorf("insert outbox event: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanInvoiceRow(row rowScanner, now time.Time) (*Invoice, error) {
	var inv Invoice
	var statusStr, deliveryStr string
	err := row.Scan(
		&inv.ID, &inv.BusinessID, &inv.CustomerID, &inv.CustomerName, &inv.OrderID,
		&inv.InvoiceNumber, &inv.BillingAddress, &statusStr, &deliveryStr,
		&inv.InvoiceDate, &inv.DueDate, &inv.IssuedAt, &inv.VoidedAt,
		&inv.Reference, &inv.Notes, &inv.SubtotalMinor, &inv.DiscountMinor,
		&inv.TaxRateBasisPoints, &inv.TaxAmountMinor, &inv.TotalMinor,
		&inv.AmountPaidMinor, &inv.BalanceDueMinor, &inv.Currency,
		&inv.PDFFileID, &inv.Version, &inv.CreatedAt, &inv.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	inv.Status = EffectiveInvoiceStatus(InvoiceStatus(statusStr), inv.DueDate, inv.BalanceDueMinor, now)
	inv.DeliveryStatus = DeliveryStatus(deliveryStr)
	return &inv, nil
}

func hashRequest(payload any) string {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func checkIdempotencyTx(ctx context.Context, tx pgx.Tx, businessID, endpoint, key, reqHash string) (*Invoice, bool, error) {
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
	var inv Invoice
	if err := json.Unmarshal(bodyBytes, &inv); err != nil {
		return nil, false, fmt.Errorf("decode idempotent response: %w", err)
	}
	return &inv, true, nil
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
	inv *Invoice,
	now time.Time,
) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at <= NOW()
	`, businessID, endpoint, key); err != nil {
		return fmt.Errorf("prune expired idempotency key: %w", err)
	}

	bodyBytes, err := json.Marshal(inv)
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

func (r *Repository) lookupIdempotencyCommitted(ctx context.Context, businessID, endpoint, key, reqHash string) (*Invoice, error) {
	var storedHash string
	var bodyBytes []byte
	err := r.pool.QueryRow(ctx, `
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
	var inv Invoice
	if err := json.Unmarshal(bodyBytes, &inv); err != nil {
		return nil, fmt.Errorf("decode committed idempotent response: %w", err)
	}
	return &inv, nil
}

func encodeCursor(createdAt time.Time, id string) string {
	raw := fmt.Sprintf("%s#%s", createdAt.UTC().Format(time.RFC3339Nano), id)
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
