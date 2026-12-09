package analytics

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

type BusinessConfig struct {
	Currency string
	Timezone string
}

func (r *Repository) GetBusinessConfig(ctx context.Context, businessID string) (BusinessConfig, error) {
	var cfg BusinessConfig
	err := r.pool.QueryRow(ctx, `
		SELECT currency, timezone
		FROM businesses
		WHERE id = $1
	`, businessID).Scan(&cfg.Currency, &cfg.Timezone)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BusinessConfig{}, ErrBusinessNotFound
		}
		return BusinessConfig{}, fmt.Errorf("fetch business config: %w", err)
	}
	if cfg.Currency == "" {
		cfg.Currency = "INR"
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "Asia/Kolkata"
	}
	return cfg, nil
}

func (r *Repository) GetDashboardSummary(ctx context.Context, businessID string, cfg BusinessConfig, period Period, loc *time.Location, now time.Time) (*DashboardSummary, error) {
	localNow := now.In(loc)
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).UTC()
	todayEnd := todayStart.Add(24*time.Hour - time.Nanosecond)
	yesterdayStart := todayStart.AddDate(0, 0, -1)
	yesterdayEnd := todayStart.Add(-time.Nanosecond)

	summary := &DashboardSummary{
		BusinessID:          businessID,
		Currency:            cfg.Currency,
		Timezone:            cfg.Timezone,
		Period:              period,
		RevenueTrend:        make([]TrendPoint, 0),
		TopProducts:         make([]RankedProduct, 0),
		TopCustomers:        make([]RankedCustomer, 0),
		PaymentMethodTotals: make([]PaymentMethodTotal, 0),
		RecentOrders:        make([]RecentOrderSummary, 0),
		LowStockProducts:    make([]LowStockProduct, 0),
		OutstandingInvoices: make([]OutstandingInvoice, 0),
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $2 AND COALESCE(issued_at, invoice_date) <= $3 THEN total_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $4 AND COALESCE(issued_at, invoice_date) <= $5 THEN total_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $6 AND COALESCE(issued_at, invoice_date) <= $7 THEN total_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $8 AND COALESCE(issued_at, invoice_date) <= $9 THEN total_minor ELSE 0 END), 0),
			COUNT(*) FILTER (WHERE COALESCE(issued_at, invoice_date) >= $6 AND COALESCE(issued_at, invoice_date) <= $7),
			COALESCE(SUM(balance_due_minor), 0),
			COALESCE(SUM(CASE WHEN balance_due_minor > 0 AND (status = 'overdue' OR due_date < $10) THEN balance_due_minor ELSE 0 END), 0),
			COUNT(*) FILTER (WHERE balance_due_minor > 0 AND (status = 'overdue' OR due_date < $10))
		FROM invoices
		WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
	`, businessID, todayStart, todayEnd, yesterdayStart, yesterdayEnd, period.From, period.To, period.PreviousFrom, period.PreviousTo, now).Scan(
		&summary.TodaySalesMinor,
		&summary.YesterdaySalesMinor,
		&summary.GrossSalesMinor,
		&summary.PreviousGrossSalesMinor,
		&summary.TotalInvoices,
		&summary.OutstandingMinor,
		&summary.OverdueMinor,
		&summary.OverdueInvoiceCount,
	); err != nil {
		return nil, fmt.Errorf("query invoice summary metrics: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN received_at >= $2 AND received_at <= $3 THEN amount_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN received_at >= $4 AND received_at <= $5 THEN amount_minor ELSE 0 END), 0)
		FROM payments
		WHERE business_id = $1 AND status = 'completed'
	`, businessID, period.From, period.To, period.PreviousFrom, period.PreviousTo).Scan(
		&summary.CollectedMinor,
		&summary.PreviousCollectedMinor,
	); err != nil {
		return nil, fmt.Errorf("query payment summary metrics: %w", err)
	}

	var periodOrderTotal int64
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE order_date >= $2 AND order_date <= $3 AND status <> 'cancelled'),
			COUNT(*) FILTER (WHERE status IN ('pending', 'confirmed', 'processing')),
			COUNT(*) FILTER (WHERE order_date >= $2 AND order_date <= $3 AND status = 'completed'),
			COALESCE(SUM(CASE WHEN order_date >= $2 AND order_date <= $3 AND status <> 'cancelled' THEN total_minor ELSE 0 END), 0)
		FROM orders
		WHERE business_id = $1
	`, businessID, period.From, period.To).Scan(
		&summary.TotalOrders,
		&summary.PendingOrders,
		&summary.CompletedOrders,
		&periodOrderTotal,
	); err != nil {
		return nil, fmt.Errorf("query order summary metrics: %w", err)
	}

	summary.TodaySalesGrowthPercent = ComputeGrowthPercent(summary.TodaySalesMinor, summary.YesterdaySalesMinor)
	summary.SalesGrowthPercent = ComputeGrowthPercent(summary.GrossSalesMinor, summary.PreviousGrossSalesMinor)
	summary.CollectedGrowthPercent = ComputeGrowthPercent(summary.CollectedMinor, summary.PreviousCollectedMinor)
	if summary.TotalInvoices > 0 {
		summary.AverageOrderValueMinor = summary.GrossSalesMinor / int64(summary.TotalInvoices)
	} else if summary.TotalOrders > 0 {
		summary.AverageOrderValueMinor = periodOrderTotal / int64(summary.TotalOrders)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at <= $3)
		FROM customers
		WHERE business_id = $1 AND archived_at IS NULL
	`, businessID, period.From, period.To).Scan(
		&summary.TotalCustomers,
		&summary.NewCustomers,
	); err != nil {
		return nil, fmt.Errorf("query customer counts: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		WITH tx_counts AS (
			SELECT customer_id, COUNT(*) AS tx_count
			FROM (
				SELECT customer_id FROM invoices WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled') AND COALESCE(issued_at, invoice_date) <= $2
				UNION ALL
				SELECT customer_id FROM orders WHERE business_id = $1 AND status <> 'cancelled' AND invoice_id IS NULL AND order_date <= $2
			) t
			GROUP BY customer_id
		)
		SELECT COUNT(*)
		FROM customers c
		INNER JOIN tx_counts tc ON tc.customer_id = c.id
		WHERE c.business_id = $1 AND c.archived_at IS NULL AND tc.tx_count >= 2
	`, businessID, period.To).Scan(&summary.ReturningCustomers); err != nil {
		return nil, fmt.Errorf("query returning customer count: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.cost_price_minor), 0),
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.sale_price_minor), 0),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) > 0 AND (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= p.reorder_level),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= 0)
		FROM products p
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		WHERE p.business_id = $1 AND p.archived_at IS NULL
	`, businessID).Scan(
		&summary.InventoryCostValueMinor,
		&summary.InventoryRetailValueMinor,
		&summary.LowStockCount,
		&summary.OutOfStockCount,
	); err != nil {
		return nil, fmt.Errorf("query inventory valuation summary: %w", err)
	}
	summary.StockAlertCount = summary.LowStockCount + summary.OutOfStockCount

	granularity := GranularityDay
	if period.Days > 365 {
		granularity = GranularityMonth
	} else if period.Days > 90 {
		granularity = GranularityWeek
	}

	trend, err := r.queryTrend(ctx, businessID, cfg.Timezone, granularity, period)
	if err != nil {
		return nil, err
	}
	summary.RevenueTrend = trend

	topProducts, err := r.queryTopProducts(ctx, businessID, period.From, period.To, 5)
	if err != nil {
		return nil, err
	}
	summary.TopProducts = topProducts

	topCustomers, err := r.queryRankedCustomers(ctx, businessID, now, 5)
	if err != nil {
		return nil, err
	}
	summary.TopCustomers = topCustomers

	paymentMethods, err := r.queryPaymentMethodTotals(ctx, businessID, period.From, period.To)
	if err != nil {
		return nil, err
	}
	summary.PaymentMethodTotals = paymentMethods

	recentOrders, err := r.queryRecentOrders(ctx, businessID, 5)
	if err != nil {
		return nil, err
	}
	summary.RecentOrders = recentOrders

	lowStockProducts, err := r.queryLowStockProducts(ctx, businessID, 5)
	if err != nil {
		return nil, err
	}
	summary.LowStockProducts = lowStockProducts

	outstandingInvoices, err := r.queryOutstandingInvoices(ctx, businessID, now, 5)
	if err != nil {
		return nil, err
	}
	summary.OutstandingInvoices = outstandingInvoices

	summary.Insights = BuildInsights(summary)
	return summary, nil
}

func (r *Repository) GetSalesAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, granularity Granularity, period Period, now time.Time) (*SalesAnalytics, error) {
	out := &SalesAnalytics{
		BusinessID:        businessID,
		Currency:          cfg.Currency,
		Timezone:          cfg.Timezone,
		Granularity:       granularity,
		Period:            period,
		Trend:             make([]TrendPoint, 0),
		CategoryBreakdown: make([]CategorySalesItem, 0),
		TopProducts:       make([]RankedProduct, 0),
		PaymentMethods:    make([]PaymentMethodTotal, 0),
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $2 AND COALESCE(issued_at, invoice_date) <= $3 THEN total_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(issued_at, invoice_date) >= $4 AND COALESCE(issued_at, invoice_date) <= $5 THEN total_minor ELSE 0 END), 0),
			COUNT(*) FILTER (WHERE COALESCE(issued_at, invoice_date) >= $2 AND COALESCE(issued_at, invoice_date) <= $3),
			COALESCE(SUM(balance_due_minor), 0),
			COALESCE(SUM(CASE WHEN balance_due_minor > 0 AND (status = 'overdue' OR due_date < $6) THEN balance_due_minor ELSE 0 END), 0)
		FROM invoices
		WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
	`, businessID, period.From, period.To, period.PreviousFrom, period.PreviousTo, now).Scan(
		&out.GrossSalesMinor,
		&out.PreviousGrossSalesMinor,
		&out.TotalInvoices,
		&out.OutstandingMinor,
		&out.OverdueMinor,
	); err != nil {
		return nil, fmt.Errorf("query sales invoice metrics: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN received_at >= $2 AND received_at <= $3 THEN amount_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN received_at >= $4 AND received_at <= $5 THEN amount_minor ELSE 0 END), 0)
		FROM payments
		WHERE business_id = $1 AND status = 'completed'
	`, businessID, period.From, period.To, period.PreviousFrom, period.PreviousTo).Scan(
		&out.CollectedMinor,
		&out.PreviousCollectedMinor,
	); err != nil {
		return nil, fmt.Errorf("query sales payment metrics: %w", err)
	}

	var periodOrderTotal int64
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE order_date >= $2 AND order_date <= $3 AND status <> 'cancelled'),
			COALESCE(SUM(CASE WHEN order_date >= $2 AND order_date <= $3 AND status <> 'cancelled' THEN total_minor ELSE 0 END), 0)
		FROM orders
		WHERE business_id = $1
	`, businessID, period.From, period.To).Scan(&out.TotalOrders, &periodOrderTotal); err != nil {
		return nil, fmt.Errorf("query sales order metrics: %w", err)
	}

	out.SalesGrowthPercent = ComputeGrowthPercent(out.GrossSalesMinor, out.PreviousGrossSalesMinor)
	if out.TotalInvoices > 0 {
		out.AverageOrderValueMinor = out.GrossSalesMinor / int64(out.TotalInvoices)
	} else if out.TotalOrders > 0 {
		out.AverageOrderValueMinor = periodOrderTotal / int64(out.TotalOrders)
	}
	out.CollectionRatePercent = ComputePercent(out.CollectedMinor, out.GrossSalesMinor)

	trend, err := r.queryTrend(ctx, businessID, cfg.Timezone, granularity, period)
	if err != nil {
		return nil, err
	}
	out.Trend = trend

	catRows, err := r.pool.Query(ctx, `
		SELECT
			COALESCE(p.category, 'General') AS category,
			COALESCE(SUM(ii.line_total_minor), 0) AS sales_minor,
			COALESCE(SUM(ii.quantity), 0) AS units_sold
		FROM invoice_items ii
		INNER JOIN invoices i ON i.id = ii.invoice_id AND i.business_id = ii.business_id
		LEFT JOIN products p ON p.id = ii.product_id AND p.business_id = ii.business_id
		WHERE ii.business_id = $1
		  AND i.status NOT IN ('draft', 'cancelled')
		  AND COALESCE(i.issued_at, i.invoice_date) >= $2
		  AND COALESCE(i.issued_at, i.invoice_date) <= $3
		GROUP BY COALESCE(p.category, 'General')
		ORDER BY sales_minor DESC, category ASC
	`, businessID, period.From, period.To)
	if err != nil {
		return nil, fmt.Errorf("query category sales breakdown: %w", err)
	}
	defer catRows.Close()

	var totalCatSales int64
	for catRows.Next() {
		var item CategorySalesItem
		if err := catRows.Scan(&item.Category, &item.SalesMinor, &item.UnitsSold); err != nil {
			return nil, fmt.Errorf("scan category sales item: %w", err)
		}
		totalCatSales += item.SalesMinor
		out.CategoryBreakdown = append(out.CategoryBreakdown, item)
	}
	if err := catRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate category sales breakdown: %w", err)
	}
	for i := range out.CategoryBreakdown {
		out.CategoryBreakdown[i].SharePercent = ComputePercent(out.CategoryBreakdown[i].SalesMinor, totalCatSales)
	}

	topProducts, err := r.queryTopProducts(ctx, businessID, period.From, period.To, 20)
	if err != nil {
		return nil, err
	}
	out.TopProducts = topProducts

	paymentMethods, err := r.queryPaymentMethodTotals(ctx, businessID, period.From, period.To)
	if err != nil {
		return nil, err
	}
	out.PaymentMethods = paymentMethods

	return out, nil
}

func (r *Repository) GetInventoryAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, period Period, limit int) (*InventoryAnalytics, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	out := &InventoryAnalytics{
		BusinessID: businessID,
		Currency:   cfg.Currency,
		Period:     period,
		ByCategory: make([]CategoryInventoryItem, 0),
		Items:      make([]InventoryVelocityItem, 0),
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) > p.reorder_level),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) > 0 AND (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= p.reorder_level),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= 0),
			COALESCE(SUM(COALESCE(ib.on_hand, 0)), 0),
			COALESCE(SUM(COALESCE(ib.reserved, 0)), 0),
			COALESCE(SUM(COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)), 0),
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.cost_price_minor), 0),
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.sale_price_minor), 0)
		FROM products p
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		WHERE p.business_id = $1 AND p.archived_at IS NULL
	`, businessID).Scan(
		&out.TotalProducts,
		&out.HealthyStockCount,
		&out.LowStockCount,
		&out.OutOfStockCount,
		&out.TotalOnHand,
		&out.TotalReserved,
		&out.TotalAvailable,
		&out.CostValueMinor,
		&out.RetailValueMinor,
	); err != nil {
		return nil, fmt.Errorf("query inventory summary: %w", err)
	}

	catRows, err := r.pool.Query(ctx, `
		SELECT
			p.category,
			COUNT(*),
			COALESCE(SUM(COALESCE(ib.on_hand, 0)), 0),
			COALESCE(SUM(COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)), 0),
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.cost_price_minor), 0),
			COALESCE(SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.sale_price_minor), 0),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) > 0 AND (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= p.reorder_level),
			COUNT(*) FILTER (WHERE (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= 0)
		FROM products p
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		WHERE p.business_id = $1 AND p.archived_at IS NULL
		GROUP BY p.category
		ORDER BY SUM(GREATEST(COALESCE(ib.on_hand, 0), 0)::bigint * p.sale_price_minor) DESC, p.category ASC
	`, businessID)
	if err != nil {
		return nil, fmt.Errorf("query category inventory rollup: %w", err)
	}
	defer catRows.Close()

	for catRows.Next() {
		var item CategoryInventoryItem
		if err := catRows.Scan(
			&item.Category,
			&item.ProductCount,
			&item.OnHand,
			&item.Available,
			&item.CostValueMinor,
			&item.RetailValueMinor,
			&item.LowStockCount,
			&item.OutOfStockCount,
		); err != nil {
			return nil, fmt.Errorf("scan category inventory item: %w", err)
		}
		out.ByCategory = append(out.ByCategory, item)
	}
	if err := catRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate category inventory rollup: %w", err)
	}

	weeks := float64(period.Days) / 7.0
	if weeks < 1.0/7.0 {
		weeks = 1.0
	}

	itemRows, err := r.pool.Query(ctx, `
		WITH sold_units AS (
			SELECT
				product_id,
				COALESCE(SUM(ABS(quantity)), 0) AS units_sold
			FROM stock_movements
			WHERE business_id = $1
			  AND movement_type = 'sale'
			  AND occurred_at >= $2
			  AND occurred_at <= $3
			GROUP BY product_id
		)
		SELECT
			p.id, p.name, p.sku, p.category, p.unit,
			COALESCE(ib.on_hand, 0) AS on_hand,
			COALESCE(ib.reserved, 0) AS reserved,
			(COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) AS available,
			p.reorder_level, p.cost_price_minor, p.sale_price_minor,
			COALESCE(su.units_sold, 0) AS units_sold
		FROM products p
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		LEFT JOIN sold_units su ON su.product_id = p.id
		WHERE p.business_id = $1 AND p.archived_at IS NULL
		ORDER BY
			CASE
				WHEN (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= 0 THEN 0
				WHEN (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= p.reorder_level THEN 1
				ELSE 2
			END ASC,
			COALESCE(su.units_sold, 0) DESC,
			p.name ASC
		LIMIT $4
	`, businessID, period.From, period.To, limit)
	if err != nil {
		return nil, fmt.Errorf("query inventory velocity items: %w", err)
	}
	defer itemRows.Close()

	for itemRows.Next() {
		var item InventoryVelocityItem
		if err := itemRows.Scan(
			&item.ProductID,
			&item.Name,
			&item.SKU,
			&item.Category,
			&item.Unit,
			&item.OnHand,
			&item.Reserved,
			&item.Available,
			&item.ReorderLevel,
			&item.CostPriceMinor,
			&item.SalePriceMinor,
			&item.UnitsSold,
		); err != nil {
			return nil, fmt.Errorf("scan inventory velocity item: %w", err)
		}
		item.WeeklyVelocity = math.Round((float64(item.UnitsSold)/weeks)*100) / 100
		if item.WeeklyVelocity >= 2 {
			out.FastMovingCount++
		}
		item.StockStatus = ClassifyStockStatus(item.Available, item.ReorderLevel)
		item.SuggestedReorderQty = ComputeSuggestedReorder(item.Available, item.ReorderLevel, item.WeeklyVelocity)
		out.Items = append(out.Items, item)
	}
	if err := itemRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate inventory velocity items: %w", err)
	}

	return out, nil
}

func (r *Repository) GetCustomerAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, period Period, loc *time.Location, now time.Time, limit int) (*CustomerAnalytics, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	out := &CustomerAnalytics{
		BusinessID:       businessID,
		Currency:         cfg.Currency,
		Timezone:         cfg.Timezone,
		Period:           period,
		AcquisitionTrend: make([]CustomerAcquisitionPoint, 0),
		TopCustomers:     make([]RankedCustomer, 0),
	}

	if err := r.pool.QueryRow(ctx, `
		WITH active_tx_customers AS (
			SELECT DISTINCT customer_id
			FROM (
				SELECT customer_id FROM invoices WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled') AND COALESCE(issued_at, invoice_date) >= $2 AND COALESCE(issued_at, invoice_date) <= $3
				UNION ALL
				SELECT customer_id FROM orders WHERE business_id = $1 AND status <> 'cancelled' AND order_date >= $2 AND order_date <= $3
				UNION ALL
				SELECT customer_id FROM payments WHERE business_id = $1 AND status = 'completed' AND received_at >= $2 AND received_at <= $3
			) active
		),
		tx_counts AS (
			SELECT customer_id, COUNT(*) AS tx_count
			FROM (
				SELECT customer_id FROM invoices WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled') AND COALESCE(issued_at, invoice_date) <= $3
				UNION ALL
				SELECT customer_id FROM orders WHERE business_id = $1 AND status <> 'cancelled' AND invoice_id IS NULL AND order_date <= $3
			) t
			GROUP BY customer_id
		)
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE ac.customer_id IS NOT NULL),
			COUNT(*) FILTER (WHERE c.created_at >= $2 AND c.created_at <= $3),
			COUNT(*) FILTER (WHERE COALESCE(tc.tx_count, 0) >= 2)
		FROM customers c
		LEFT JOIN active_tx_customers ac ON ac.customer_id = c.id
		LEFT JOIN tx_counts tc ON tc.customer_id = c.id
		WHERE c.business_id = $1 AND c.archived_at IS NULL
	`, businessID, period.From, period.To).Scan(
		&out.TotalCustomers,
		&out.ActiveCustomers,
		&out.NewCustomers,
		&out.ReturningCustomers,
	); err != nil {
		return nil, fmt.Errorf("query customer analytics counts: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(total_minor), 0),
			COALESCE(SUM(balance_due_minor), 0),
			COALESCE(SUM(CASE WHEN balance_due_minor > 0 AND (status = 'overdue' OR due_date < $2) THEN balance_due_minor ELSE 0 END), 0)
		FROM invoices
		WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
	`, businessID, now).Scan(&out.TotalBilledMinor, &out.OutstandingMinor, &out.OverdueMinor); err != nil {
		return nil, fmt.Errorf("query customer invoice totals: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(amount_minor), 0),
			COALESCE(SUM(amount_minor - allocated_minor), 0)
		FROM payments
		WHERE business_id = $1 AND status = 'completed'
	`, businessID).Scan(&out.TotalPaidMinor, &out.UnallocatedCreditMinor); err != nil {
		return nil, fmt.Errorf("query customer payment totals: %w", err)
	}

	localNow := now.In(loc)
	monthStart := time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, loc)
	trendStart := monthStart.AddDate(0, -5, 0).UTC()
	trendEnd := monthStart.AddDate(0, 1, 0).Add(-time.Nanosecond).UTC()

	trendRows, err := r.pool.Query(ctx, `
		WITH buckets AS (
			SELECT generate_series(
				date_trunc('month', $2::timestamptz AT TIME ZONE $4),
				date_trunc('month', $3::timestamptz AT TIME ZONE $4),
				interval '1 month'
			) AS bucket_local
		),
		new_cust AS (
			SELECT
				date_trunc('month', created_at AT TIME ZONE $4) AS bucket_local,
				COUNT(*) AS cnt
			FROM customers
			WHERE business_id = $1 AND archived_at IS NULL AND created_at >= $2 AND created_at <= $3
			GROUP BY 1
		),
		first_tx AS (
			SELECT customer_id, MIN(tx_at) AS first_tx_at
			FROM (
				SELECT customer_id, COALESCE(issued_at, invoice_date) AS tx_at
				FROM invoices
				WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
				UNION ALL
				SELECT customer_id, order_date AS tx_at
				FROM orders
				WHERE business_id = $1 AND status <> 'cancelled'
			) all_tx
			GROUP BY customer_id
		),
		returning_cust AS (
			SELECT
				b.bucket_local,
				COUNT(DISTINCT tx.customer_id) AS cnt
			FROM buckets b
			LEFT JOIN (
				SELECT customer_id, date_trunc('month', COALESCE(issued_at, invoice_date) AT TIME ZONE $4) AS tx_bucket
				FROM invoices
				WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
				UNION ALL
				SELECT customer_id, date_trunc('month', order_date AT TIME ZONE $4) AS tx_bucket
				FROM orders
				WHERE business_id = $1 AND status <> 'cancelled'
			) tx ON tx.tx_bucket = b.bucket_local
			LEFT JOIN first_tx ft ON ft.customer_id = tx.customer_id
			WHERE ft.first_tx_at IS NOT NULL
			  AND date_trunc('month', ft.first_tx_at AT TIME ZONE $4) < b.bucket_local
			GROUP BY b.bucket_local
		)
		SELECT
			to_char(b.bucket_local, 'Mon YYYY') AS label,
			(b.bucket_local AT TIME ZONE $4) AS bucket_start,
			COALESCE(nc.cnt, 0) AS new_customers,
			COALESCE(rc.cnt, 0) AS returning_customers
		FROM buckets b
		LEFT JOIN new_cust nc ON nc.bucket_local = b.bucket_local
		LEFT JOIN returning_cust rc ON rc.bucket_local = b.bucket_local
		ORDER BY b.bucket_local ASC
	`, businessID, trendStart, trendEnd, cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("query customer acquisition trend: %w", err)
	}
	defer trendRows.Close()

	for trendRows.Next() {
		var pt CustomerAcquisitionPoint
		if err := trendRows.Scan(&pt.Label, &pt.BucketStart, &pt.NewCustomers, &pt.ReturningCustomers); err != nil {
			return nil, fmt.Errorf("scan customer acquisition point: %w", err)
		}
		out.AcquisitionTrend = append(out.AcquisitionTrend, pt)
	}
	if err := trendRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate customer acquisition trend: %w", err)
	}

	topCustomers, err := r.queryRankedCustomers(ctx, businessID, now, limit)
	if err != nil {
		return nil, err
	}
	out.TopCustomers = topCustomers

	return out, nil
}

func (r *Repository) queryTrend(ctx context.Context, businessID, tz string, granularity Granularity, period Period) ([]TrendPoint, error) {
	truncUnit := "day"
	stepInterval := "1 day"
	labelFormat := "DD Mon"
	switch granularity {
	case GranularityWeek:
		truncUnit = "week"
		stepInterval = "1 week"
		labelFormat = "DD Mon"
	case GranularityMonth:
		truncUnit = "month"
		stepInterval = "1 month"
		labelFormat = "Mon YYYY"
	}

	shiftDur := period.From.Sub(period.PreviousFrom)

	rows, err := r.pool.Query(ctx, `
		WITH buckets AS (
			SELECT generate_series(
				date_trunc($2, $3::timestamptz AT TIME ZONE $6),
				date_trunc($2, $4::timestamptz AT TIME ZONE $6),
				$5::interval
			) AS bucket_local
		),
		cur_inv AS (
			SELECT
				date_trunc($2, COALESCE(issued_at, invoice_date) AT TIME ZONE $6) AS bucket_local,
				COALESCE(SUM(total_minor), 0) AS sales_minor,
				COALESCE(SUM(GREATEST(balance_due_minor, 0)), 0) AS outstanding_minor,
				COUNT(*) AS inv_count
			FROM invoices
			WHERE business_id = $1
			  AND status NOT IN ('draft', 'cancelled')
			  AND COALESCE(issued_at, invoice_date) >= $3
			  AND COALESCE(issued_at, invoice_date) <= $4
			GROUP BY 1
		),
		prev_inv AS (
			SELECT
				date_trunc($2, (COALESCE(issued_at, invoice_date) + $9::interval) AT TIME ZONE $6) AS bucket_local,
				COALESCE(SUM(total_minor), 0) AS sales_minor
			FROM invoices
			WHERE business_id = $1
			  AND status NOT IN ('draft', 'cancelled')
			  AND COALESCE(issued_at, invoice_date) >= $7
			  AND COALESCE(issued_at, invoice_date) <= $8
			GROUP BY 1
		),
		cur_pay AS (
			SELECT
				date_trunc($2, received_at AT TIME ZONE $6) AS bucket_local,
				COALESCE(SUM(amount_minor), 0) AS collected_minor
			FROM payments
			WHERE business_id = $1
			  AND status = 'completed'
			  AND received_at >= $3
			  AND received_at <= $4
			GROUP BY 1
		),
		cur_ord AS (
			SELECT
				date_trunc($2, order_date AT TIME ZONE $6) AS bucket_local,
				COUNT(*) AS order_count
			FROM orders
			WHERE business_id = $1
			  AND status <> 'cancelled'
			  AND order_date >= $3
			  AND order_date <= $4
			GROUP BY 1
		)
		SELECT
			to_char(b.bucket_local, $10) AS label,
			(b.bucket_local AT TIME ZONE $6) AS bucket_start,
			COALESCE(ci.sales_minor, 0) AS value_minor,
			COALESCE(pi.sales_minor, 0) AS previous_value_minor,
			COALESCE(cp.collected_minor, 0) AS collected_minor,
			COALESCE(ci.outstanding_minor, 0) AS outstanding_minor,
			COALESCE(co.order_count, 0) AS order_count,
			COALESCE(ci.inv_count, 0) AS invoice_count
		FROM buckets b
		LEFT JOIN cur_inv ci ON ci.bucket_local = b.bucket_local
		LEFT JOIN prev_inv pi ON pi.bucket_local = b.bucket_local
		LEFT JOIN cur_pay cp ON cp.bucket_local = b.bucket_local
		LEFT JOIN cur_ord co ON co.bucket_local = b.bucket_local
		ORDER BY b.bucket_local ASC
	`, businessID, truncUnit, period.From, period.To, stepInterval, tz, period.PreviousFrom, period.PreviousTo, shiftDur, labelFormat)
	if err != nil {
		return nil, fmt.Errorf("query sales trend: %w", err)
	}
	defer rows.Close()

	points := make([]TrendPoint, 0)
	for rows.Next() {
		var pt TrendPoint
		if err := rows.Scan(
			&pt.Label,
			&pt.BucketStart,
			&pt.ValueMinor,
			&pt.PreviousValueMinor,
			&pt.CollectedMinor,
			&pt.OutstandingMinor,
			&pt.OrderCount,
			&pt.InvoiceCount,
		); err != nil {
			return nil, fmt.Errorf("scan trend point: %w", err)
		}
		points = append(points, pt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trend points: %w", err)
	}
	return points, nil
}

func (r *Repository) queryTopProducts(ctx context.Context, businessID string, from, to time.Time, limit int) ([]RankedProduct, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT
			p.id,
			p.name,
			p.sku,
			p.category,
			COALESCE(SUM(ii.line_total_minor), 0) AS sales_minor,
			COALESCE(SUM(ii.quantity), 0) AS units_sold,
			(COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) AS available_stock,
			p.reorder_level
		FROM invoice_items ii
		INNER JOIN invoices i ON i.id = ii.invoice_id AND i.business_id = ii.business_id
		INNER JOIN products p ON p.id = ii.product_id AND p.business_id = ii.business_id
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		WHERE ii.business_id = $1
		  AND i.status NOT IN ('draft', 'cancelled')
		  AND COALESCE(i.issued_at, i.invoice_date) >= $2
		  AND COALESCE(i.issued_at, i.invoice_date) <= $3
		GROUP BY p.id, p.name, p.sku, p.category, ib.on_hand, ib.reserved, p.reorder_level
		ORDER BY sales_minor DESC, units_sold DESC, p.name ASC
		LIMIT $4
	`, businessID, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("query top products: %w", err)
	}
	defer rows.Close()

	products := make([]RankedProduct, 0)
	for rows.Next() {
		var p RankedProduct
		if err := rows.Scan(
			&p.ProductID,
			&p.Name,
			&p.SKU,
			&p.Category,
			&p.SalesMinor,
			&p.UnitsSold,
			&p.AvailableStock,
			&p.ReorderLevel,
		); err != nil {
			return nil, fmt.Errorf("scan top product: %w", err)
		}
		p.StockStatus = ClassifyStockStatus(p.AvailableStock, p.ReorderLevel)
		products = append(products, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate top products: %w", err)
	}
	return products, nil
}

func (r *Repository) queryRankedCustomers(ctx context.Context, businessID string, now time.Time, limit int) ([]RankedCustomer, error) {
	rows, err := r.pool.Query(ctx, `
		WITH inv_agg AS (
			SELECT
				customer_id,
				COALESCE(SUM(total_minor), 0) AS total_billed_minor,
				COALESCE(SUM(balance_due_minor), 0) AS outstanding_minor,
				COALESCE(SUM(CASE WHEN balance_due_minor > 0 AND (status = 'overdue' OR due_date < $2) THEN balance_due_minor ELSE 0 END), 0) AS overdue_minor,
				COUNT(*) AS invoice_count,
				MAX(COALESCE(issued_at, invoice_date)) AS max_inv_at
			FROM invoices
			WHERE business_id = $1 AND status NOT IN ('draft', 'cancelled')
			GROUP BY customer_id
		),
		pay_agg AS (
			SELECT
				customer_id,
				COALESCE(SUM(amount_minor), 0) AS total_paid_minor,
				MAX(received_at) AS max_pay_at
			FROM payments
			WHERE business_id = $1 AND status = 'completed'
			GROUP BY customer_id
		),
		ord_agg AS (
			SELECT customer_id, COUNT(*) AS order_count
			FROM orders
			WHERE business_id = $1 AND status <> 'cancelled'
			GROUP BY customer_id
		)
		SELECT
			c.id,
			c.name,
			c.phone,
			c.email,
			COALESCE(ia.total_billed_minor, 0),
			COALESCE(pa.total_paid_minor, 0),
			COALESCE(ia.outstanding_minor, 0),
			COALESCE(ia.overdue_minor, 0),
			COALESCE(oa.order_count, 0),
			COALESCE(ia.invoice_count, 0),
			CASE
				WHEN ia.max_inv_at IS NOT NULL AND pa.max_pay_at IS NOT NULL THEN GREATEST(ia.max_inv_at, pa.max_pay_at)
				ELSE COALESCE(ia.max_inv_at, pa.max_pay_at)
			END AS last_tx_at
		FROM customers c
		LEFT JOIN inv_agg ia ON ia.customer_id = c.id
		LEFT JOIN pay_agg pa ON pa.customer_id = c.id
		LEFT JOIN ord_agg oa ON oa.customer_id = c.id
		WHERE c.business_id = $1 AND c.archived_at IS NULL
		ORDER BY COALESCE(ia.total_billed_minor, 0) DESC, COALESCE(ia.outstanding_minor, 0) DESC, c.name ASC
		LIMIT $3
	`, businessID, now, limit)
	if err != nil {
		return nil, fmt.Errorf("query ranked customers: %w", err)
	}
	defer rows.Close()

	customers := make([]RankedCustomer, 0)
	for rows.Next() {
		var c RankedCustomer
		if err := rows.Scan(
			&c.CustomerID,
			&c.Name,
			&c.Phone,
			&c.Email,
			&c.TotalBilledMinor,
			&c.TotalPaidMinor,
			&c.OutstandingMinor,
			&c.OverdueMinor,
			&c.OrderCount,
			&c.InvoiceCount,
			&c.LastTransactionAt,
		); err != nil {
			return nil, fmt.Errorf("scan ranked customer: %w", err)
		}
		c.Status = "active"
		customers = append(customers, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ranked customers: %w", err)
	}
	return customers, nil
}

func (r *Repository) queryPaymentMethodTotals(ctx context.Context, businessID string, from, to time.Time) ([]PaymentMethodTotal, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT
			method,
			COALESCE(SUM(amount_minor), 0) AS amount_minor,
			COUNT(*) AS cnt
		FROM payments
		WHERE business_id = $1
		  AND status = 'completed'
		  AND received_at >= $2
		  AND received_at <= $3
		GROUP BY method
		ORDER BY amount_minor DESC, method ASC
	`, businessID, from, to)
	if err != nil {
		return nil, fmt.Errorf("query payment method totals: %w", err)
	}
	defer rows.Close()

	totals := make([]PaymentMethodTotal, 0)
	for rows.Next() {
		var pm PaymentMethodTotal
		if err := rows.Scan(&pm.Method, &pm.AmountMinor, &pm.Count); err != nil {
			return nil, fmt.Errorf("scan payment method total: %w", err)
		}
		totals = append(totals, pm)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate payment method totals: %w", err)
	}
	return totals, nil
}

func (r *Repository) queryRecentOrders(ctx context.Context, businessID string, limit int) ([]RecentOrderSummary, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT
			o.id, o.order_number, o.customer_id, c.name, o.total_minor, o.currency, o.status, o.payment_status, o.order_date
		FROM orders o
		LEFT JOIN customers c ON c.id = o.customer_id AND c.business_id = o.business_id
		WHERE o.business_id = $1
		ORDER BY o.order_date DESC, o.created_at DESC
		LIMIT $2
	`, businessID, limit)
	if err != nil {
		return nil, fmt.Errorf("query recent orders: %w", err)
	}
	defer rows.Close()

	list := make([]RecentOrderSummary, 0)
	for rows.Next() {
		var o RecentOrderSummary
		if err := rows.Scan(
			&o.ID,
			&o.OrderNumber,
			&o.CustomerID,
			&o.CustomerName,
			&o.TotalMinor,
			&o.Currency,
			&o.Status,
			&o.PaymentStatus,
			&o.OrderDate,
		); err != nil {
			return nil, fmt.Errorf("scan recent order: %w", err)
		}
		list = append(list, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent orders: %w", err)
	}
	return list, nil
}

func (r *Repository) queryLowStockProducts(ctx context.Context, businessID string, limit int) ([]LowStockProduct, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT
			p.id, p.name, p.sku, p.category, p.unit,
			COALESCE(ib.on_hand, 0), COALESCE(ib.reserved, 0),
			(COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) AS available,
			p.reorder_level
		FROM products p
		LEFT JOIN inventory_balances ib ON ib.product_id = p.id AND ib.business_id = p.business_id
		WHERE p.business_id = $1
		  AND p.archived_at IS NULL
		  AND (COALESCE(ib.on_hand, 0) - COALESCE(ib.reserved, 0)) <= p.reorder_level
		ORDER BY available ASC, p.name ASC
		LIMIT $2
	`, businessID, limit)
	if err != nil {
		return nil, fmt.Errorf("query low stock products: %w", err)
	}
	defer rows.Close()

	list := make([]LowStockProduct, 0)
	for rows.Next() {
		var p LowStockProduct
		if err := rows.Scan(
			&p.ProductID,
			&p.Name,
			&p.SKU,
			&p.Category,
			&p.Unit,
			&p.OnHand,
			&p.Reserved,
			&p.Available,
			&p.ReorderLevel,
		); err != nil {
			return nil, fmt.Errorf("scan low stock product: %w", err)
		}
		p.StockStatus = ClassifyStockStatus(p.Available, p.ReorderLevel)
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate low stock products: %w", err)
	}
	return list, nil
}

func (r *Repository) queryOutstandingInvoices(ctx context.Context, businessID string, now time.Time, limit int) ([]OutstandingInvoice, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT
			i.id, i.invoice_number, i.customer_id, c.name, c.phone,
			i.due_date, i.total_minor, i.amount_paid_minor, i.balance_due_minor, i.currency, i.status
		FROM invoices i
		LEFT JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.business_id = $1
		  AND i.status NOT IN ('draft', 'cancelled')
		  AND i.balance_due_minor > 0
		ORDER BY i.due_date ASC, i.balance_due_minor DESC
		LIMIT $2
	`, businessID, limit)
	if err != nil {
		return nil, fmt.Errorf("query outstanding invoices: %w", err)
	}
	defer rows.Close()

	list := make([]OutstandingInvoice, 0)
	for rows.Next() {
		var inv OutstandingInvoice
		if err := rows.Scan(
			&inv.ID,
			&inv.InvoiceNumber,
			&inv.CustomerID,
			&inv.CustomerName,
			&inv.CustomerPhone,
			&inv.DueDate,
			&inv.TotalMinor,
			&inv.AmountPaidMinor,
			&inv.BalanceDueMinor,
			&inv.Currency,
			&inv.Status,
		); err != nil {
			return nil, fmt.Errorf("scan outstanding invoice: %w", err)
		}
		if inv.Status != "overdue" && inv.BalanceDueMinor > 0 && inv.DueDate.Before(now) {
			inv.Status = "overdue"
		}
		list = append(list, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outstanding invoices: %w", err)
	}
	return list, nil
}
