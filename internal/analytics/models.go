package analytics

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var (
	ErrBusinessNotFound      = errors.New("business not found")
	ErrInvalidQueryParameter = errors.New("invalid query parameter")
)

type Granularity string

const (
	GranularityDay   Granularity = "day"
	GranularityWeek  Granularity = "week"
	GranularityMonth Granularity = "month"
)

type StockStatus string

const (
	StockInStock    StockStatus = "in_stock"
	StockLowStock   StockStatus = "low_stock"
	StockOutOfStock StockStatus = "out_of_stock"
)

type Period struct {
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	PreviousFrom time.Time `json:"previousFrom"`
	PreviousTo   time.Time `json:"previousTo"`
	Days         int       `json:"days"`
}

type TrendPoint struct {
	Label              string    `json:"label"`
	BucketStart        time.Time `json:"bucketStart"`
	ValueMinor         int64     `json:"valueMinor"`
	PreviousValueMinor int64     `json:"previousValueMinor"`
	CollectedMinor     int64     `json:"collectedMinor"`
	OutstandingMinor   int64     `json:"outstandingMinor"`
	OrderCount         int       `json:"orderCount"`
	InvoiceCount       int       `json:"invoiceCount"`
}

type RankedProduct struct {
	ProductID      string      `json:"productId"`
	Name           string      `json:"name"`
	SKU            string      `json:"sku"`
	Category       string      `json:"category"`
	SalesMinor     int64       `json:"salesMinor"`
	UnitsSold      int         `json:"unitsSold"`
	AvailableStock int         `json:"availableStock"`
	ReorderLevel   int         `json:"reorderLevel"`
	StockStatus    StockStatus `json:"stockStatus"`
}

type RankedCustomer struct {
	CustomerID        string     `json:"customerId"`
	Name              string     `json:"name"`
	Phone             *string    `json:"phone"`
	Email             *string    `json:"email"`
	TotalBilledMinor  int64      `json:"totalBilledMinor"`
	TotalPaidMinor    int64      `json:"totalPaidMinor"`
	OutstandingMinor  int64      `json:"outstandingMinor"`
	OverdueMinor      int64      `json:"overdueMinor"`
	OrderCount        int        `json:"orderCount"`
	InvoiceCount      int        `json:"invoiceCount"`
	LastTransactionAt *time.Time `json:"lastTransactionAt"`
	Status            string     `json:"status"`
}

type PaymentMethodTotal struct {
	Method      string `json:"method"`
	AmountMinor int64  `json:"amountMinor"`
	Count       int    `json:"count"`
}

type RecentOrderSummary struct {
	ID            string    `json:"id"`
	OrderNumber   string    `json:"orderNumber"`
	CustomerID    string    `json:"customerId"`
	CustomerName  *string   `json:"customerName"`
	TotalMinor    int64     `json:"totalMinor"`
	Currency      string    `json:"currency"`
	Status        string    `json:"status"`
	PaymentStatus string    `json:"paymentStatus"`
	OrderDate     time.Time `json:"orderDate"`
}

type LowStockProduct struct {
	ProductID    string      `json:"productId"`
	Name         string      `json:"name"`
	SKU          string      `json:"sku"`
	Category     string      `json:"category"`
	Unit         string      `json:"unit"`
	OnHand       int         `json:"onHand"`
	Reserved     int         `json:"reserved"`
	Available    int         `json:"available"`
	ReorderLevel int         `json:"reorderLevel"`
	StockStatus  StockStatus `json:"stockStatus"`
}

type OutstandingInvoice struct {
	ID              string    `json:"id"`
	InvoiceNumber   string    `json:"invoiceNumber"`
	CustomerID      string    `json:"customerId"`
	CustomerName    *string   `json:"customerName"`
	CustomerPhone   *string   `json:"customerPhone"`
	DueDate         time.Time `json:"dueDate"`
	TotalMinor      int64     `json:"totalMinor"`
	AmountPaidMinor int64     `json:"amountPaidMinor"`
	BalanceDueMinor int64     `json:"balanceDueMinor"`
	Currency        string    `json:"currency"`
	Status          string    `json:"status"`
}

type DashboardSummary struct {
	BusinessID                string               `json:"businessId"`
	Currency                  string               `json:"currency"`
	Timezone                  string               `json:"timezone"`
	Period                    Period               `json:"period"`
	TodaySalesMinor           int64                `json:"todaySalesMinor"`
	YesterdaySalesMinor       int64                `json:"yesterdaySalesMinor"`
	TodaySalesGrowthPercent   float64              `json:"todaySalesGrowthPercent"`
	GrossSalesMinor           int64                `json:"grossSalesMinor"`
	PreviousGrossSalesMinor   int64                `json:"previousGrossSalesMinor"`
	SalesGrowthPercent        float64              `json:"salesGrowthPercent"`
	CollectedMinor            int64                `json:"collectedMinor"`
	PreviousCollectedMinor    int64                `json:"previousCollectedMinor"`
	CollectedGrowthPercent    float64              `json:"collectedGrowthPercent"`
	OutstandingMinor          int64                `json:"outstandingMinor"`
	OverdueMinor              int64                `json:"overdueMinor"`
	OverdueInvoiceCount       int                  `json:"overdueInvoiceCount"`
	TotalOrders               int                  `json:"totalOrders"`
	PendingOrders             int                  `json:"pendingOrders"`
	CompletedOrders           int                  `json:"completedOrders"`
	TotalInvoices             int                  `json:"totalInvoices"`
	AverageOrderValueMinor    int64                `json:"averageOrderValueMinor"`
	TotalCustomers            int                  `json:"totalCustomers"`
	NewCustomers              int                  `json:"newCustomers"`
	ReturningCustomers        int                  `json:"returningCustomers"`
	InventoryCostValueMinor   int64                `json:"inventoryCostValueMinor"`
	InventoryRetailValueMinor int64                `json:"inventoryRetailValueMinor"`
	LowStockCount             int                  `json:"lowStockCount"`
	OutOfStockCount           int                  `json:"outOfStockCount"`
	StockAlertCount           int                  `json:"stockAlertCount"`
	RevenueTrend              []TrendPoint         `json:"revenueTrend"`
	TopProducts               []RankedProduct      `json:"topProducts"`
	TopCustomers              []RankedCustomer     `json:"topCustomers"`
	PaymentMethodTotals       []PaymentMethodTotal `json:"paymentMethodTotals"`
	RecentOrders              []RecentOrderSummary `json:"recentOrders"`
	LowStockProducts          []LowStockProduct    `json:"lowStockProducts"`
	OutstandingInvoices       []OutstandingInvoice `json:"outstandingInvoices"`
	Insights                  []string             `json:"insights"`
}

type CategorySalesItem struct {
	Category     string  `json:"category"`
	SalesMinor   int64   `json:"salesMinor"`
	UnitsSold    int     `json:"unitsSold"`
	SharePercent float64 `json:"sharePercent"`
}

type SalesAnalytics struct {
	BusinessID              string               `json:"businessId"`
	Currency                string               `json:"currency"`
	Timezone                string               `json:"timezone"`
	Granularity             Granularity          `json:"granularity"`
	Period                  Period               `json:"period"`
	GrossSalesMinor         int64                `json:"grossSalesMinor"`
	PreviousGrossSalesMinor int64                `json:"previousGrossSalesMinor"`
	SalesGrowthPercent      float64              `json:"salesGrowthPercent"`
	CollectedMinor          int64                `json:"collectedMinor"`
	PreviousCollectedMinor  int64                `json:"previousCollectedMinor"`
	OutstandingMinor        int64                `json:"outstandingMinor"`
	OverdueMinor            int64                `json:"overdueMinor"`
	TotalOrders             int                  `json:"totalOrders"`
	TotalInvoices           int                  `json:"totalInvoices"`
	AverageOrderValueMinor  int64                `json:"averageOrderValueMinor"`
	CollectionRatePercent   float64              `json:"collectionRatePercent"`
	Trend                   []TrendPoint         `json:"trend"`
	CategoryBreakdown       []CategorySalesItem  `json:"categoryBreakdown"`
	TopProducts             []RankedProduct      `json:"topProducts"`
	PaymentMethods          []PaymentMethodTotal `json:"paymentMethods"`
}

type CategoryInventoryItem struct {
	Category         string `json:"category"`
	ProductCount     int    `json:"productCount"`
	OnHand           int    `json:"onHand"`
	Available        int    `json:"available"`
	CostValueMinor   int64  `json:"costValueMinor"`
	RetailValueMinor int64  `json:"retailValueMinor"`
	LowStockCount    int    `json:"lowStockCount"`
	OutOfStockCount  int    `json:"outOfStockCount"`
}

type InventoryVelocityItem struct {
	ProductID           string      `json:"productId"`
	Name                string      `json:"name"`
	SKU                 string      `json:"sku"`
	Category            string      `json:"category"`
	Unit                string      `json:"unit"`
	OnHand              int         `json:"onHand"`
	Reserved            int         `json:"reserved"`
	Available           int         `json:"available"`
	ReorderLevel        int         `json:"reorderLevel"`
	CostPriceMinor      int64       `json:"costPriceMinor"`
	SalePriceMinor      int64       `json:"salePriceMinor"`
	UnitsSold           int         `json:"unitsSold"`
	WeeklyVelocity      float64     `json:"weeklyVelocity"`
	SuggestedReorderQty int         `json:"suggestedReorderQty"`
	StockStatus         StockStatus `json:"stockStatus"`
}

type InventoryAnalytics struct {
	BusinessID        string                  `json:"businessId"`
	Currency          string                  `json:"currency"`
	Period            Period                  `json:"period"`
	TotalProducts     int                     `json:"totalProducts"`
	HealthyStockCount int                     `json:"healthyStockCount"`
	LowStockCount     int                     `json:"lowStockCount"`
	OutOfStockCount   int                     `json:"outOfStockCount"`
	FastMovingCount   int                     `json:"fastMovingCount"`
	TotalOnHand       int                     `json:"totalOnHand"`
	TotalReserved     int                     `json:"totalReserved"`
	TotalAvailable    int                     `json:"totalAvailable"`
	CostValueMinor    int64                   `json:"costValueMinor"`
	RetailValueMinor  int64                   `json:"retailValueMinor"`
	ByCategory        []CategoryInventoryItem `json:"byCategory"`
	Items             []InventoryVelocityItem `json:"items"`
}

type CustomerAcquisitionPoint struct {
	Label              string    `json:"label"`
	BucketStart        time.Time `json:"bucketStart"`
	NewCustomers       int       `json:"newCustomers"`
	ReturningCustomers int       `json:"returningCustomers"`
}

type CustomerAnalytics struct {
	BusinessID             string                     `json:"businessId"`
	Currency               string                     `json:"currency"`
	Timezone               string                     `json:"timezone"`
	Period                 Period                     `json:"period"`
	TotalCustomers         int                        `json:"totalCustomers"`
	ActiveCustomers        int                        `json:"activeCustomers"`
	NewCustomers           int                        `json:"newCustomers"`
	ReturningCustomers     int                        `json:"returningCustomers"`
	TotalBilledMinor       int64                      `json:"totalBilledMinor"`
	TotalPaidMinor         int64                      `json:"totalPaidMinor"`
	OutstandingMinor       int64                      `json:"outstandingMinor"`
	OverdueMinor           int64                      `json:"overdueMinor"`
	UnallocatedCreditMinor int64                      `json:"unallocatedCreditMinor"`
	AcquisitionTrend       []CustomerAcquisitionPoint `json:"acquisitionTrend"`
	TopCustomers           []RankedCustomer           `json:"topCustomers"`
}

type DateRangeQuery struct {
	From *time.Time
	To   *time.Time
}

type SalesQuery struct {
	From        *time.Time
	To          *time.Time
	Granularity Granularity
}

type RankedQuery struct {
	From  *time.Time
	To    *time.Time
	Limit int
}

func IsValidGranularity(g Granularity) bool {
	return g == GranularityDay || g == GranularityWeek || g == GranularityMonth
}

// ParseDateBound parses either a YYYY-MM-DD calendar date (interpreted in loc) or an RFC3339 timestamp.
func ParseDateBound(raw string, loc *time.Location, endOfDay bool) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, ErrInvalidQueryParameter
	}
	if len(trimmed) == 10 && !strings.ContainsAny(trimmed, "Tt") {
		d, err := time.ParseInLocation("2006-01-02", trimmed, loc)
		if err != nil {
			return time.Time{}, ErrInvalidQueryParameter
		}
		if endOfDay {
			return d.Add(24*time.Hour - time.Nanosecond).UTC(), nil
		}
		return d.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, ErrInvalidQueryParameter
	}
	return ts.UTC(), nil
}

func ResolvePeriod(fromOpt, toOpt *time.Time, now time.Time, loc *time.Location) (Period, error) {
	if loc == nil {
		loc = time.UTC
	}
	localNow := now.In(loc)
	defaultEnd := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 23, 59, 59, 999999999, loc).UTC()
	defaultStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -29).UTC()

	to := defaultEnd
	if toOpt != nil {
		to = toOpt.UTC()
	}
	from := defaultStart
	if fromOpt != nil {
		from = fromOpt.UTC()
	} else if toOpt != nil {
		localTo := to.In(loc)
		from = time.Date(localTo.Year(), localTo.Month(), localTo.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -29).UTC()
	}

	if to.Before(from) {
		return Period{}, ErrInvalidQueryParameter
	}
	duration := to.Sub(from)
	days := int(math.Ceil(duration.Hours() / 24.0))
	if days < 1 {
		days = 1
	}
	if days > 3660 {
		return Period{}, ErrInvalidQueryParameter
	}

	prevTo := from.Add(-time.Nanosecond)
	prevFrom := prevTo.Add(-duration)

	return Period{
		From:         from,
		To:           to,
		PreviousFrom: prevFrom,
		PreviousTo:   prevTo,
		Days:         days,
	}, nil
}

func ClassifyStockStatus(available, reorderLevel int) StockStatus {
	if available <= 0 {
		return StockOutOfStock
	}
	if available <= reorderLevel {
		return StockLowStock
	}
	return StockInStock
}

func ComputeGrowthPercent(current, previous int64) float64 {
	if previous == 0 {
		if current == 0 {
			return 0
		}
		return 100
	}
	raw := (float64(current-previous) / float64(previous)) * 100.0
	return math.Round(raw*10) / 10
}

func ComputePercent(numerator, denominator int64) float64 {
	if denominator <= 0 {
		return 0
	}
	raw := (float64(numerator) / float64(denominator)) * 100.0
	return math.Round(raw*10) / 10
}

func ComputeSuggestedReorder(available, reorderLevel int, weeklyVelocity float64) int {
	targetStock := reorderLevel * 3
	velocityTarget := int(math.Ceil(weeklyVelocity * 3.0))
	if velocityTarget > targetStock {
		targetStock = velocityTarget
	}
	if available <= reorderLevel && targetStock <= available {
		targetStock = reorderLevel + 5
	}
	if targetStock <= available {
		return 0
	}
	return targetStock - available
}

func BuildInsights(summary *DashboardSummary) []string {
	insights := make([]string, 0, 4)

	if summary.OutOfStockCount > 0 {
		insights = append(insights, fmt.Sprintf("%d product(s) are currently out of stock and cannot be fulfilled until restocked.", summary.OutOfStockCount))
	}
	if summary.LowStockCount > 0 {
		insights = append(insights, fmt.Sprintf("%d product(s) are at or below their reorder threshold.", summary.LowStockCount))
	}
	if summary.OverdueInvoiceCount > 0 {
		insights = append(insights, fmt.Sprintf("%d invoice(s) totaling %s %.2f are overdue for collection.", summary.OverdueInvoiceCount, summary.Currency, float64(summary.OverdueMinor)/100.0))
	}
	if len(summary.PaymentMethodTotals) > 0 && summary.CollectedMinor > 0 {
		top := summary.PaymentMethodTotals[0]
		for _, pm := range summary.PaymentMethodTotals[1:] {
			if pm.AmountMinor > top.AmountMinor {
				top = pm
			}
		}
		share := ComputePercent(top.AmountMinor, summary.CollectedMinor)
		insights = append(insights, fmt.Sprintf("%s accounts for %.1f%% of collected payments in this period.", strings.ToUpper(strings.ReplaceAll(top.Method, "_", " ")), share))
	}
	if len(insights) == 0 {
		insights = append(insights, "Operations are healthy: no overdue invoices or low-stock risks detected.")
	}
	return insights
}
