package analytics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/go-chi/chi/v5"
)

type stubStore struct {
	cfg           BusinessConfig
	cfgErr        error
	summaryCalls  int
	salesCalls    int
	invCalls      int
	customerCalls int
}

func (s *stubStore) GetBusinessConfig(context.Context, string) (BusinessConfig, error) {
	if s.cfgErr != nil {
		return BusinessConfig{}, s.cfgErr
	}
	return s.cfg, nil
}

func (s *stubStore) GetDashboardSummary(_ context.Context, businessID string, cfg BusinessConfig, period Period, _ *time.Location, _ time.Time) (*DashboardSummary, error) {
	s.summaryCalls++
	return &DashboardSummary{
		BusinessID:      businessID,
		Currency:        cfg.Currency,
		Timezone:        cfg.Timezone,
		Period:          period,
		GrossSalesMinor: 150000,
		CollectedMinor:  90000,
	}, nil
}

func (s *stubStore) GetSalesAnalytics(_ context.Context, businessID string, cfg BusinessConfig, granularity Granularity, period Period, _ time.Time) (*SalesAnalytics, error) {
	s.salesCalls++
	return &SalesAnalytics{
		BusinessID:  businessID,
		Currency:    cfg.Currency,
		Timezone:    cfg.Timezone,
		Granularity: granularity,
		Period:      period,
	}, nil
}

func (s *stubStore) GetInventoryAnalytics(_ context.Context, businessID string, cfg BusinessConfig, period Period, _ int) (*InventoryAnalytics, error) {
	s.invCalls++
	return &InventoryAnalytics{
		BusinessID: businessID,
		Currency:   cfg.Currency,
		Period:     period,
	}, nil
}

func (s *stubStore) GetCustomerAnalytics(_ context.Context, businessID string, cfg BusinessConfig, period Period, _ *time.Location, _ time.Time, _ int) (*CustomerAnalytics, error) {
	s.customerCalls++
	return &CustomerAnalytics{
		BusinessID: businessID,
		Currency:   cfg.Currency,
		Timezone:   cfg.Timezone,
		Period:     period,
	}, nil
}

type memoryCache struct {
	data map[string][]byte
}

func (m *memoryCache) Get(_ context.Context, businessID, scope string, dst any) bool {
	raw, ok := m.data[businessID+":"+scope]
	if !ok {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}

func (m *memoryCache) Set(_ context.Context, businessID, scope string, value any) {
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	raw, err := json.Marshal(value)
	if err == nil {
		m.data[businessID+":"+scope] = raw
	}
}

func (m *memoryCache) InvalidateBusiness(_ context.Context, businessID string) {
	prefix := businessID + ":"
	for k := range m.data {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(m.data, k)
		}
	}
}

func TestPeriodAndMathHelpers(t *testing.T) {
	t.Parallel()

	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load IST: %v", err)
	}

	from, err := ParseDateBound("2026-08-01", ist, false)
	if err != nil {
		t.Fatalf("ParseDateBound start error: %v", err)
	}
	to, err := ParseDateBound("2026-08-10", ist, true)
	if err != nil {
		t.Fatalf("ParseDateBound end error: %v", err)
	}

	period, err := ResolvePeriod(&from, &to, time.Now().UTC(), ist)
	if err != nil {
		t.Fatalf("ResolvePeriod error: %v", err)
	}
	if period.Days != 10 {
		t.Fatalf("Days = %d, want 10", period.Days)
	}
	if !period.PreviousTo.Before(period.From) {
		t.Fatalf("PreviousTo %s should precede From %s", period.PreviousTo, period.From)
	}

	if _, err := ResolvePeriod(&to, &from, time.Now().UTC(), ist); err == nil {
		t.Fatal("expected error when to < from")
	}

	if got := ClassifyStockStatus(0, 5); got != StockOutOfStock {
		t.Fatalf("ClassifyStockStatus(0, 5) = %s, want out_of_stock", got)
	}
	if got := ClassifyStockStatus(5, 5); got != StockLowStock {
		t.Fatalf("ClassifyStockStatus(5, 5) = %s, want low_stock", got)
	}
	if got := ClassifyStockStatus(6, 5); got != StockInStock {
		t.Fatalf("ClassifyStockStatus(6, 5) = %s, want in_stock", got)
	}

	if got := ComputeGrowthPercent(125, 100); got != 25 {
		t.Fatalf("ComputeGrowthPercent(125, 100) = %v, want 25", got)
	}
	if got := ComputeGrowthPercent(100, 0); got != 100 {
		t.Fatalf("ComputeGrowthPercent(100, 0) = %v, want 100", got)
	}
	if got := ComputePercent(50, 200); got != 25 {
		t.Fatalf("ComputePercent(50, 200) = %v, want 25", got)
	}
	if got := ComputeSuggestedReorder(2, 5, 4.0); got <= 0 {
		t.Fatalf("ComputeSuggestedReorder expected positive reorder qty, got %d", got)
	}

	insights := BuildInsights(&DashboardSummary{
		Currency:            "INR",
		OutOfStockCount:     1,
		LowStockCount:       2,
		OverdueInvoiceCount: 1,
		OverdueMinor:        350000,
		CollectedMinor:      500000,
		PaymentMethodTotals: []PaymentMethodTotal{
			{Method: "upi", AmountMinor: 400000, Count: 2},
			{Method: "cash", AmountMinor: 100000, Count: 1},
		},
	})
	if len(insights) != 4 {
		t.Fatalf("expected 4 insights, got %d: %v", len(insights), insights)
	}
}

func TestServiceCachingAndHandlerValidation(t *testing.T) {
	t.Parallel()

	store := &stubStore{cfg: BusinessConfig{Currency: "INR", Timezone: "Asia/Kolkata"}}
	cache := &memoryCache{}
	svc := NewService(store, cache)
	svc.nowFn = func() time.Time { return time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC) }

	bizID := "11111111-1111-1111-1111-111111111111"
	s1, err := svc.GetDashboardSummary(context.Background(), bizID, "", "")
	if err != nil {
		t.Fatalf("first GetDashboardSummary error: %v", err)
	}
	s2, err := svc.GetDashboardSummary(context.Background(), bizID, "", "")
	if err != nil {
		t.Fatalf("second GetDashboardSummary error: %v", err)
	}
	if store.summaryCalls != 1 || s1.GrossSalesMinor != s2.GrossSalesMinor {
		t.Fatalf("expected cache hit on second call; summaryCalls=%d", store.summaryCalls)
	}

	cache.InvalidateBusiness(context.Background(), bizID)
	if _, err := svc.GetDashboardSummary(context.Background(), bizID, "", ""); err != nil {
		t.Fatalf("third GetDashboardSummary error: %v", err)
	}
	if store.summaryCalls != 2 {
		t.Fatalf("expected cache miss after invalidation; summaryCalls=%d", store.summaryCalls)
	}

	handler := NewHandler(svc)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := authctx.WithTenant(req.Context(), authctx.TenantContext{BusinessID: bizID, Role: "staff"})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Mount("/dashboard", handler.Routes())

	badGran := httptest.NewRecorder()
	r.ServeHTTP(badGran, httptest.NewRequest(http.MethodGet, "/dashboard/sales?granularity=year", nil))
	if badGran.Code != http.StatusBadRequest {
		t.Fatalf("invalid granularity = %d, want 400", badGran.Code)
	}

	badLimit := httptest.NewRecorder()
	r.ServeHTTP(badLimit, httptest.NewRequest(http.MethodGet, "/dashboard/inventory?limit=abc", nil))
	if badLimit.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit = %d, want 400", badLimit.Code)
	}

	okSales := httptest.NewRecorder()
	r.ServeHTTP(okSales, httptest.NewRequest(http.MethodGet, "/dashboard/sales?granularity=week", nil))
	if okSales.Code != http.StatusOK {
		t.Fatalf("valid sales request = %d, want 200: %s", okSales.Code, okSales.Body.String())
	}
}
