package orders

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
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const idempotencyTTL = 24 * time.Hour

type stockAdjustmentMode int

const (
	stockModeReserve stockAdjustmentMode = iota
	stockModeReleaseReserved
	stockModeDeductReserved
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

type businessOrderConfig struct {
	Currency      string
	OrderPrefix   string
	OrderSequence int
}

type productSnapshot struct {
	ID             string
	Name           string
	SKU            string
	Unit           string
	SalePriceMinor int64
	Currency       string
}

func (r *Repository) CreateOrder(
	ctx context.Context,
	businessID string,
	actorID string,
	input CreateOrderInput,
	orderDate time.Time,
	status OrderStatus,
	source OrderSource,
	meta RequestMeta,
) (*Order, error) {
	endpoint := "orders.create"
	reqHash := hashRequest(map[string]any{
		"customerId":    input.CustomerID,
		"orderNumber":   input.OrderNumber,
		"orderDate":     input.OrderDate,
		"status":        status,
		"discountMinor": input.DiscountMinor,
		"notes":         input.Notes,
		"source":        source,
		"items":         input.Items,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create order tx: %w", err)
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

	customerName, err := ensureActiveCustomerTx(ctx, tx, businessID, input.CustomerID)
	if err != nil {
		return nil, err
	}

	bizCfg, err := fetchBusinessOrderConfigTx(ctx, tx, businessID, input.OrderNumber == nil)
	if err != nil {
		return nil, err
	}

	orderNumber := ""
	if input.OrderNumber != nil && strings.TrimSpace(*input.OrderNumber) != "" {
		orderNumber = strings.TrimSpace(*input.OrderNumber)
	} else {
		orderNumber = fmt.Sprintf("%s%d", bizCfg.OrderPrefix, bizCfg.OrderSequence)
		if _, err := tx.Exec(ctx, `
			UPDATE businesses
			SET order_sequence = order_sequence + 1, updated_at = NOW()
			WHERE id = $1
		`, businessID); err != nil {
			return nil, fmt.Errorf("increment order sequence: %w", err)
		}
	}

	pricedLines, totals, err := buildPricedLinesTx(ctx, tx, businessID, bizCfg.Currency, input.Items, input.DiscountMinor)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	order := &Order{
		ID:            uuid.NewString(),
		BusinessID:    businessID,
		CustomerID:    input.CustomerID,
		CustomerName:  &customerName,
		OrderNumber:   orderNumber,
		Status:        status,
		PaymentStatus: PaymentStatusUnpaid,
		SubtotalMinor: totals.SubtotalMinor,
		DiscountMinor: totals.DiscountMinor,
		TotalMinor:    totals.TotalMinor,
		Currency:      bizCfg.Currency,
		Notes:         input.Notes,
		Source:        source,
		OrderDate:     orderDate.UTC(),
		Version:       1,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	insertOrderQuery := `
		INSERT INTO orders (
			id, business_id, customer_id, order_number, status, payment_status,
			subtotal_minor, discount_minor, total_minor, currency, notes, source,
			order_date, created_by, version, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
	`
	if _, err := tx.Exec(ctx, insertOrderQuery,
		order.ID,
		order.BusinessID,
		order.CustomerID,
		order.OrderNumber,
		string(order.Status),
		string(order.PaymentStatus),
		order.SubtotalMinor,
		order.DiscountMinor,
		order.TotalMinor,
		order.Currency,
		order.Notes,
		string(order.Source),
		order.OrderDate,
		actorPtr,
		order.Version,
		order.CreatedAt,
		order.UpdatedAt,
	); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrOrderNumberExists
		}
		return nil, fmt.Errorf("insert order: %w", err)
	}

	items, err := insertOrderItemsTx(ctx, tx, businessID, order.ID, pricedLines, now)
	if err != nil {
		return nil, err
	}
	order.Items = items

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, order.ID, "order.created", map[string]any{
		"orderNumber":   order.OrderNumber,
		"customerId":    order.CustomerID,
		"status":        order.Status,
		"totalMinor":    order.TotalMinor,
		"currency":      order.Currency,
		"itemCount":     len(order.Items),
		"paymentStatus": order.PaymentStatus,
	}, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 201, order, now); err != nil {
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
		return nil, fmt.Errorf("commit create order: %w", err)
	}
	return order, nil
}

func (r *Repository) GetOrderByID(ctx context.Context, businessID, orderID string) (*Order, error) {
	query := `
		SELECT
			o.id, o.business_id, o.customer_id, c.name, o.order_number, o.invoice_id, o.status, o.payment_status,
			o.subtotal_minor, o.discount_minor, o.total_minor, o.currency, o.notes, o.source,
			o.order_date, o.confirmed_at, o.completed_at, o.cancelled_at, o.version, o.created_at, o.updated_at
		FROM orders o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.business_id = o.business_id
		WHERE o.id = $1 AND o.business_id = $2
	`
	order, err := scanOrderRow(r.pool.QueryRow(ctx, query, orderID, businessID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOrderNotFound
		}
		return nil, fmt.Errorf("get order by id: %w", err)
	}

	items, err := loadOrderItems(ctx, r.pool, businessID, order.ID)
	if err != nil {
		return nil, err
	}
	order.Items = items
	return order, nil
}

func (r *Repository) ListOrders(ctx context.Context, businessID string, q ListOrdersQuery) ([]Order, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorCreatedAt, cursorID := decodeCursor(q.Cursor)

	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT
			o.id, o.business_id, o.customer_id, c.name, o.order_number, o.invoice_id, o.status, o.payment_status,
			o.subtotal_minor, o.discount_minor, o.total_minor, o.currency, o.notes, o.source,
			o.order_date, o.confirmed_at, o.completed_at, o.cancelled_at, o.version, o.created_at, o.updated_at
		FROM orders o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.business_id = o.business_id
		WHERE o.business_id = $1
	`)

	if strings.TrimSpace(q.Query) != "" {
		args = append(args, "%"+strings.TrimSpace(q.Query)+"%")
		idx := len(args)
		fmt.Fprintf(&qb, " AND (o.order_number ILIKE $%d OR c.name ILIKE $%d)", idx, idx)
	}
	if q.Status != "" {
		args = append(args, q.Status)
		fmt.Fprintf(&qb, " AND o.status = $%d", len(args))
	}
	if q.CustomerID != "" {
		args = append(args, q.CustomerID)
		fmt.Fprintf(&qb, " AND o.customer_id = $%d", len(args))
	}
	if q.From != nil {
		args = append(args, q.From.UTC())
		fmt.Fprintf(&qb, " AND o.order_date >= $%d", len(args))
	}
	if q.To != nil {
		args = append(args, q.To.UTC())
		fmt.Fprintf(&qb, " AND o.order_date <= $%d", len(args))
	}
	if !cursorCreatedAt.IsZero() && cursorID != "" {
		args = append(args, cursorCreatedAt, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (o.created_at, o.id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY o.created_at DESC, o.id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list orders: %w", err)
	}
	defer rows.Close()

	orders := make([]Order, 0, limit)
	for rows.Next() {
		order, err := scanOrderRow(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan order: %w", err)
		}
		order.Items = make([]OrderItem, 0)
		orders = append(orders, *order)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate orders: %w", err)
	}

	nextCursor := ""
	if len(orders) > limit {
		last := orders[limit-1]
		orders = orders[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}

	if len(orders) > 0 {
		ids := make([]string, len(orders))
		for i := range orders {
			ids[i] = orders[i].ID
		}
		itemsByOrder, err := loadItemsForOrders(ctx, r.pool, businessID, ids)
		if err != nil {
			return nil, "", err
		}
		for i := range orders {
			if items, ok := itemsByOrder[orders[i].ID]; ok {
				orders[i].Items = items
			}
		}
	}

	return orders, nextCursor, nil
}

func (r *Repository) UpdateOrder(
	ctx context.Context,
	businessID string,
	orderID string,
	actorID string,
	input UpdateOrderInput,
	parsedDate *time.Time,
	meta RequestMeta,
) (*Order, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin update order tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	order, err := lockOrderForUpdateTx(ctx, tx, businessID, orderID)
	if err != nil {
		return nil, err
	}

	if input.ExpectedVersion != nil && order.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if !IsEditableStatus(order.Status) {
		return nil, ErrInvalidOrderState
	}

	if input.CustomerID != nil && *input.CustomerID != order.CustomerID {
		customerName, err := ensureActiveCustomerTx(ctx, tx, businessID, *input.CustomerID)
		if err != nil {
			return nil, err
		}
		order.CustomerID = *input.CustomerID
		order.CustomerName = &customerName
	}
	if parsedDate != nil {
		order.OrderDate = parsedDate.UTC()
	}
	if input.Status != nil {
		if !IsEditableStatus(*input.Status) {
			return nil, ErrInvalidOrderState
		}
		order.Status = *input.Status
	}
	if input.NotesProvided {
		order.Notes = input.Notes
	}

	discountToApply := order.DiscountMinor
	if input.DiscountMinor != nil {
		discountToApply = *input.DiscountMinor
	}

	now := time.Now().UTC()
	if input.Items != nil {
		pricedLines, totals, err := buildPricedLinesTx(ctx, tx, businessID, order.Currency, input.Items, discountToApply)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM order_items WHERE order_id = $1 AND business_id = $2`, order.ID, businessID); err != nil {
			return nil, fmt.Errorf("replace order items: %w", err)
		}
		newItems, err := insertOrderItemsTx(ctx, tx, businessID, order.ID, pricedLines, now)
		if err != nil {
			return nil, err
		}
		order.Items = newItems
		order.SubtotalMinor = totals.SubtotalMinor
		order.DiscountMinor = totals.DiscountMinor
		order.TotalMinor = totals.TotalMinor
	} else if input.DiscountMinor != nil {
		if discountToApply > order.SubtotalMinor {
			return nil, &ValidationError{
				Message:     "Order discount cannot exceed subtotal",
				FieldErrors: map[string]string{"discountMinor": "cannot exceed subtotal"},
			}
		}
		order.DiscountMinor = discountToApply
		order.TotalMinor = order.SubtotalMinor - discountToApply
	}

	order.Version++
	order.UpdatedAt = now

	updateQuery := `
		UPDATE orders
		SET customer_id = $1, status = $2, subtotal_minor = $3, discount_minor = $4,
		    total_minor = $5, notes = $6, order_date = $7, version = $8, updated_at = $9
		WHERE id = $10 AND business_id = $11
	`
	if _, err := tx.Exec(ctx, updateQuery,
		order.CustomerID,
		string(order.Status),
		order.SubtotalMinor,
		order.DiscountMinor,
		order.TotalMinor,
		order.Notes,
		order.OrderDate,
		order.Version,
		order.UpdatedAt,
		order.ID,
		businessID,
	); err != nil {
		return nil, fmt.Errorf("update order: %w", err)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "order.updated",
		AggregateType: "order",
		AggregateID:   &order.ID,
		Metadata: map[string]any{
			"orderNumber": order.OrderNumber,
			"status":      order.Status,
			"totalMinor":  order.TotalMinor,
			"version":     order.Version,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit update order: %w", err)
	}
	return order, nil
}

func (r *Repository) TransitionOrder(
	ctx context.Context,
	businessID string,
	orderID string,
	actorID string,
	targetStatus OrderStatus,
	input TransitionOrderInput,
	meta RequestMeta,
) (*Order, error) {
	endpoint := fmt.Sprintf("orders.%s.%s", orderID, targetStatus)
	reqHash := hashRequest(map[string]any{
		"orderId":         orderID,
		"targetStatus":    targetStatus,
		"expectedVersion": input.ExpectedVersion,
		"reason":          input.Reason,
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transition order tx: %w", err)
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

	order, err := lockOrderForUpdateTx(ctx, tx, businessID, orderID)
	if err != nil {
		return nil, err
	}

	// Re-check idempotency after acquiring the row lock in case a concurrent duplicate just committed.
	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		replay, found, err := checkIdempotencyTx(ctx, tx, businessID, endpoint, *input.IdempotencyKey, reqHash)
		if err != nil {
			return nil, err
		}
		if found {
			return replay, nil
		}
	}

	if input.ExpectedVersion != nil && order.Version != *input.ExpectedVersion {
		return nil, ErrVersionConflict
	}
	if !CanTransition(order.Status, targetStatus) {
		return nil, ErrInvalidOrderState
	}

	previousStatus := order.Status
	now := time.Now().UTC()
	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	switch targetStatus {
	case StatusConfirmed:
		if err := adjustInventoryForOrderTx(ctx, tx, businessID, order.ID, order.Items, actorPtr, stockModeReserve, now); err != nil {
			return nil, err
		}
		order.ConfirmedAt = &now
	case StatusCompleted:
		if err := adjustInventoryForOrderTx(ctx, tx, businessID, order.ID, order.Items, actorPtr, stockModeDeductReserved, now); err != nil {
			return nil, err
		}
		order.CompletedAt = &now
	case StatusCancelled:
		if previousStatus == StatusConfirmed || previousStatus == StatusProcessing {
			if err := adjustInventoryForOrderTx(ctx, tx, businessID, order.ID, order.Items, actorPtr, stockModeReleaseReserved, now); err != nil {
				return nil, err
			}
		}
		order.CancelledAt = &now
	}

	order.Status = targetStatus
	order.Version++
	order.UpdatedAt = now

	updateQuery := `
		UPDATE orders
		SET status = $1, confirmed_at = $2, completed_at = $3, cancelled_at = $4, version = $5, updated_at = $6
		WHERE id = $7 AND business_id = $8
	`
	if _, err := tx.Exec(ctx, updateQuery,
		string(order.Status),
		order.ConfirmedAt,
		order.CompletedAt,
		order.CancelledAt,
		order.Version,
		order.UpdatedAt,
		order.ID,
		businessID,
	); err != nil {
		return nil, fmt.Errorf("update order status: %w", err)
	}

	eventName := "order." + string(targetStatus)
	eventMeta := map[string]any{
		"orderNumber":    order.OrderNumber,
		"customerId":     order.CustomerID,
		"previousStatus": previousStatus,
		"status":         order.Status,
		"totalMinor":     order.TotalMinor,
		"currency":       order.Currency,
		"version":        order.Version,
	}
	if input.Reason != nil && strings.TrimSpace(*input.Reason) != "" {
		eventMeta["reason"] = strings.TrimSpace(*input.Reason)
	}

	if err := insertAuditAndOutboxTx(ctx, tx, businessID, actorPtr, order.ID, eventName, eventMeta, meta); err != nil {
		return nil, err
	}

	if input.IdempotencyKey != nil && *input.IdempotencyKey != "" {
		if err := saveIdempotencyTx(ctx, tx, businessID, actorPtr, endpoint, *input.IdempotencyKey, reqHash, 200, order, now); err != nil {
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
		return nil, fmt.Errorf("commit transition order: %w", err)
	}
	return order, nil
}

func ensureActiveCustomerTx(ctx context.Context, tx pgx.Tx, businessID, customerID string) (string, error) {
	var name string
	err := tx.QueryRow(ctx, `
		SELECT name FROM customers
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

func fetchBusinessOrderConfigTx(ctx context.Context, tx pgx.Tx, businessID string, lockRow bool) (businessOrderConfig, error) {
	query := `SELECT currency, order_prefix, order_sequence FROM businesses WHERE id = $1`
	if lockRow {
		query += ` FOR UPDATE`
	}
	var cfg businessOrderConfig
	if err := tx.QueryRow(ctx, query, businessID).Scan(&cfg.Currency, &cfg.OrderPrefix, &cfg.OrderSequence); err != nil {
		return businessOrderConfig{}, fmt.Errorf("fetch business order config: %w", err)
	}
	return cfg, nil
}

func buildPricedLinesTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	businessCurrency string,
	lineInputs []OrderLineInput,
	orderDiscountMinor int64,
) ([]PricedLine, OrderTotals, error) {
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
		return nil, OrderTotals{}, fmt.Errorf("fetch order products: %w", err)
	}
	defer rows.Close()

	productsByID := make(map[string]productSnapshot, len(uniqueIDs))
	for rows.Next() {
		var p productSnapshot
		if err := rows.Scan(&p.ID, &p.Name, &p.SKU, &p.Unit, &p.SalePriceMinor, &p.Currency); err != nil {
			return nil, OrderTotals{}, fmt.Errorf("scan product snapshot: %w", err)
		}
		productsByID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, OrderTotals{}, fmt.Errorf("iterate order products: %w", err)
	}

	pricedLines := make([]PricedLine, 0, len(lineInputs))
	for _, input := range lineInputs {
		prod, ok := productsByID[input.ProductID]
		if !ok {
			return nil, OrderTotals{}, ErrProductNotFound
		}
		if prod.Currency != businessCurrency {
			return nil, OrderTotals{}, ErrCurrencyMismatch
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

	totals, err := CalculateOrderTotals(pricedLines, orderDiscountMinor)
	if err != nil {
		return nil, OrderTotals{}, err
	}
	return pricedLines, totals, nil
}

func insertOrderItemsTx(ctx context.Context, tx pgx.Tx, businessID, orderID string, lines []PricedLine, now time.Time) ([]OrderItem, error) {
	items := make([]OrderItem, 0, len(lines))
	insertQuery := `
		INSERT INTO order_items (
			id, business_id, order_id, product_id, product_name, sku, unit,
			quantity, unit_price_minor, discount_minor, line_total_minor, sort_order, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`
	for idx, line := range lines {
		item := OrderItem{
			ID:             uuid.NewString(),
			ProductID:      line.ProductID,
			ProductName:    line.ProductName,
			SKU:            line.SKU,
			Unit:           line.Unit,
			Quantity:       line.Quantity,
			UnitPriceMinor: line.UnitPriceMinor,
			DiscountMinor:  line.DiscountMinor,
			LineTotalMinor: line.LineTotalMinor,
		}
		if _, err := tx.Exec(ctx, insertQuery,
			item.ID,
			businessID,
			orderID,
			item.ProductID,
			item.ProductName,
			item.SKU,
			item.Unit,
			item.Quantity,
			item.UnitPriceMinor,
			item.DiscountMinor,
			item.LineTotalMinor,
			idx,
			now,
		); err != nil {
			return nil, fmt.Errorf("insert order item: %w", err)
		}
		items = append(items, item)
	}
	return items, nil
}

func lockOrderForUpdateTx(ctx context.Context, tx pgx.Tx, businessID, orderID string) (*Order, error) {
	query := `
		SELECT
			o.id, o.business_id, o.customer_id, c.name, o.order_number, o.invoice_id, o.status, o.payment_status,
			o.subtotal_minor, o.discount_minor, o.total_minor, o.currency, o.notes, o.source,
			o.order_date, o.confirmed_at, o.completed_at, o.cancelled_at, o.version, o.created_at, o.updated_at
		FROM orders o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.business_id = o.business_id
		WHERE o.id = $1 AND o.business_id = $2
		FOR UPDATE OF o
	`
	order, err := scanOrderRow(tx.QueryRow(ctx, query, orderID, businessID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOrderNotFound
		}
		return nil, fmt.Errorf("lock order for update: %w", err)
	}

	items, err := loadOrderItems(ctx, tx, businessID, order.ID)
	if err != nil {
		return nil, err
	}
	order.Items = items
	return order, nil
}

type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadOrderItems(ctx context.Context, q rowsQuerier, businessID, orderID string) ([]OrderItem, error) {
	rows, err := q.Query(ctx, `
		SELECT id, product_id, product_name, sku, unit, quantity, unit_price_minor, discount_minor, line_total_minor
		FROM order_items
		WHERE order_id = $1 AND business_id = $2
		ORDER BY sort_order ASC, id ASC
	`, orderID, businessID)
	if err != nil {
		return nil, fmt.Errorf("load order items: %w", err)
	}
	defer rows.Close()

	items := make([]OrderItem, 0)
	for rows.Next() {
		var item OrderItem
		if err := rows.Scan(
			&item.ID,
			&item.ProductID,
			&item.ProductName,
			&item.SKU,
			&item.Unit,
			&item.Quantity,
			&item.UnitPriceMinor,
			&item.DiscountMinor,
			&item.LineTotalMinor,
		); err != nil {
			return nil, fmt.Errorf("scan order item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate order items: %w", err)
	}
	return items, nil
}

func loadItemsForOrders(ctx context.Context, q rowsQuerier, businessID string, orderIDs []string) (map[string][]OrderItem, error) {
	rows, err := q.Query(ctx, `
		SELECT order_id, id, product_id, product_name, sku, unit, quantity, unit_price_minor, discount_minor, line_total_minor
		FROM order_items
		WHERE business_id = $1 AND order_id = ANY($2::uuid[])
		ORDER BY order_id, sort_order ASC, id ASC
	`, businessID, orderIDs)
	if err != nil {
		return nil, fmt.Errorf("load order items batch: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]OrderItem, len(orderIDs))
	for rows.Next() {
		var orderID string
		var item OrderItem
		if err := rows.Scan(
			&orderID,
			&item.ID,
			&item.ProductID,
			&item.ProductName,
			&item.SKU,
			&item.Unit,
			&item.Quantity,
			&item.UnitPriceMinor,
			&item.DiscountMinor,
			&item.LineTotalMinor,
		); err != nil {
			return nil, fmt.Errorf("scan order item batch: %w", err)
		}
		result[orderID] = append(result[orderID], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate order items batch: %w", err)
	}
	return result, nil
}

// adjustInventoryForOrderTx locks product balances in deterministic product ID order to prevent deadlocks.
func adjustInventoryForOrderTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	orderID string,
	items []OrderItem,
	actorPtr *string,
	mode stockAdjustmentMode,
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

		newOnHand := onHand
		newReserved := reserved

		switch mode {
		case stockModeReserve:
			if onHand-reserved < qty {
				return ErrInsufficientStock
			}
			newReserved = reserved + qty
		case stockModeReleaseReserved:
			if reserved < qty {
				return ErrInsufficientStock
			}
			newReserved = reserved - qty
		case stockModeDeductReserved:
			if reserved < qty || onHand < qty {
				return ErrInsufficientStock
			}
			newOnHand = onHand - qty
			newReserved = reserved - qty

			if _, err := tx.Exec(ctx, `
				INSERT INTO stock_movements (
					id, business_id, product_id, quantity, movement_type,
					source_type, source_id, notes, created_by, occurred_at, created_at
				) VALUES ($1, $2, $3, $4, 'sale', 'order', $5, $6, $7, $8, $8)
			`, uuid.NewString(), businessID, productID, -qty, orderID, "Order fulfillment deduction", actorPtr, now); err != nil {
				return fmt.Errorf("insert order sale stock movement: %w", err)
			}
		}

		if _, err := tx.Exec(ctx, `
			UPDATE inventory_balances
			SET on_hand = $1, reserved = $2, version = version + 1, updated_at = $3
			WHERE business_id = $4 AND product_id = $5
		`, newOnHand, newReserved, now, businessID, productID); err != nil {
			return fmt.Errorf("update inventory balance: %w", err)
		}

		if err := outbox.EmitLowStockIfCrossedTx(ctx, tx, businessID, productID, onHand-reserved, newOnHand-newReserved, newOnHand, newReserved, now); err != nil {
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
	orderID string,
	eventType string,
	metadata map[string]any,
	meta RequestMeta,
) error {
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        eventType,
		AggregateType: "order",
		AggregateID:   &orderID,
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
		) VALUES ($1, $2, 'order', $3, $4, $5, NOW(), NOW())
	`, uuid.NewString(), businessID, orderID, eventType, payloadBytes); err != nil {
		return fmt.Errorf("insert outbox event: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOrderRow(row rowScanner) (*Order, error) {
	var o Order
	var statusStr, paymentStr, sourceStr string
	err := row.Scan(
		&o.ID,
		&o.BusinessID,
		&o.CustomerID,
		&o.CustomerName,
		&o.OrderNumber,
		&o.InvoiceID,
		&statusStr,
		&paymentStr,
		&o.SubtotalMinor,
		&o.DiscountMinor,
		&o.TotalMinor,
		&o.Currency,
		&o.Notes,
		&sourceStr,
		&o.OrderDate,
		&o.ConfirmedAt,
		&o.CompletedAt,
		&o.CancelledAt,
		&o.Version,
		&o.CreatedAt,
		&o.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	o.Status = OrderStatus(statusStr)
	o.PaymentStatus = PaymentStatus(paymentStr)
	o.Source = OrderSource(sourceStr)
	return &o, nil
}

func hashRequest(payload any) string {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func checkIdempotencyTx(ctx context.Context, tx pgx.Tx, businessID, endpoint, key, reqHash string) (*Order, bool, error) {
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
	var order Order
	if err := json.Unmarshal(bodyBytes, &order); err != nil {
		return nil, false, fmt.Errorf("decode idempotent response: %w", err)
	}
	return &order, true, nil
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
	order *Order,
	now time.Time,
) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at <= NOW()
	`, businessID, endpoint, key); err != nil {
		return fmt.Errorf("prune expired idempotency key: %w", err)
	}

	bodyBytes, err := json.Marshal(order)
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

func (r *Repository) lookupIdempotencyCommitted(ctx context.Context, businessID, endpoint, key, reqHash string) (*Order, error) {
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
	var order Order
	if err := json.Unmarshal(bodyBytes, &order); err != nil {
		return nil, fmt.Errorf("decode committed idempotent response: %w", err)
	}
	return &order, nil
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
