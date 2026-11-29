package orders_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type stubOrderRepo struct {
	createFn     func(ctx context.Context, businessID, actorID string, input orders.CreateOrderInput, orderDate time.Time, status orders.OrderStatus, source orders.OrderSource, meta orders.RequestMeta) (*orders.Order, error)
	getFn        func(ctx context.Context, businessID, orderID string) (*orders.Order, error)
	listFn       func(ctx context.Context, businessID string, query orders.ListOrdersQuery) ([]orders.Order, string, error)
	updateFn     func(ctx context.Context, businessID, orderID, actorID string, input orders.UpdateOrderInput, parsedDate *time.Time, meta orders.RequestMeta) (*orders.Order, error)
	transitionFn func(ctx context.Context, businessID, orderID, actorID string, targetStatus orders.OrderStatus, input orders.TransitionOrderInput, meta orders.RequestMeta) (*orders.Order, error)
}

func (s *stubOrderRepo) CreateOrder(ctx context.Context, businessID, actorID string, input orders.CreateOrderInput, orderDate time.Time, status orders.OrderStatus, source orders.OrderSource, meta orders.RequestMeta) (*orders.Order, error) {
	return s.createFn(ctx, businessID, actorID, input, orderDate, status, source, meta)
}

func (s *stubOrderRepo) GetOrderByID(ctx context.Context, businessID, orderID string) (*orders.Order, error) {
	return s.getFn(ctx, businessID, orderID)
}

func (s *stubOrderRepo) ListOrders(ctx context.Context, businessID string, query orders.ListOrdersQuery) ([]orders.Order, string, error) {
	return s.listFn(ctx, businessID, query)
}

func (s *stubOrderRepo) UpdateOrder(ctx context.Context, businessID, orderID, actorID string, input orders.UpdateOrderInput, parsedDate *time.Time, meta orders.RequestMeta) (*orders.Order, error) {
	return s.updateFn(ctx, businessID, orderID, actorID, input, parsedDate, meta)
}

func (s *stubOrderRepo) TransitionOrder(ctx context.Context, businessID, orderID, actorID string, targetStatus orders.OrderStatus, input orders.TransitionOrderInput, meta orders.RequestMeta) (*orders.Order, error) {
	return s.transitionFn(ctx, businessID, orderID, actorID, targetStatus, input, meta)
}

func TestCalculateOrderTotals(t *testing.T) {
	t.Parallel()

	t.Run("Computes multi-line subtotal and order discount", func(t *testing.T) {
		t.Parallel()
		lines := []orders.PricedLine{
			{ProductID: "p1", Quantity: 2, UnitPriceMinor: 150000, DiscountMinor: 10000},
			{ProductID: "p2", Quantity: 1, UnitPriceMinor: 50000, DiscountMinor: 0},
		}
		totals, err := orders.CalculateOrderTotals(lines, 20000)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if lines[0].LineTotalMinor != 290000 || lines[1].LineTotalMinor != 50000 {
			t.Fatalf("unexpected line totals: %+v", lines)
		}
		if totals.SubtotalMinor != 340000 || totals.DiscountMinor != 20000 || totals.TotalMinor != 320000 {
			t.Fatalf("unexpected totals: %+v", totals)
		}
	})

	t.Run("Rejects line discount exceeding line gross", func(t *testing.T) {
		t.Parallel()
		_, err := orders.CalculateOrderTotals([]orders.PricedLine{
			{ProductID: "p1", Quantity: 2, UnitPriceMinor: 1000, DiscountMinor: 2001},
		}, 0)
		var valErr *orders.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})

	t.Run("Rejects order discount exceeding subtotal", func(t *testing.T) {
		t.Parallel()
		_, err := orders.CalculateOrderTotals([]orders.PricedLine{
			{ProductID: "p1", Quantity: 1, UnitPriceMinor: 1000, DiscountMinor: 0},
		}, 1001)
		var valErr *orders.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})

	t.Run("Rejects line overflow", func(t *testing.T) {
		t.Parallel()
		_, err := orders.CalculateLineTotal(math.MaxInt64/2+1, 2, 0)
		var valErr *orders.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})
}

func TestOrderStateMachine(t *testing.T) {
	t.Parallel()

	allowed := map[orders.OrderStatus][]orders.OrderStatus{
		orders.StatusDraft:      {orders.StatusPending, orders.StatusConfirmed, orders.StatusCancelled},
		orders.StatusPending:    {orders.StatusDraft, orders.StatusConfirmed, orders.StatusCancelled},
		orders.StatusConfirmed:  {orders.StatusProcessing, orders.StatusCompleted, orders.StatusCancelled},
		orders.StatusProcessing: {orders.StatusCompleted, orders.StatusCancelled},
		orders.StatusCompleted:  {},
		orders.StatusCancelled:  {},
	}

	allStatuses := []orders.OrderStatus{
		orders.StatusDraft,
		orders.StatusPending,
		orders.StatusConfirmed,
		orders.StatusProcessing,
		orders.StatusCompleted,
		orders.StatusCancelled,
	}

	for _, from := range allStatuses {
		wantAllowed := make(map[orders.OrderStatus]bool)
		for _, to := range allowed[from] {
			wantAllowed[to] = true
		}
		for _, to := range allStatuses {
			got := orders.CanTransition(from, to)
			if got != wantAllowed[to] {
				t.Fatalf("CanTransition(%q, %q) = %v, want %v", from, to, got, wantAllowed[to])
			}
		}
	}
}

func TestParsers(t *testing.T) {
	t.Parallel()

	v, err := orders.ParseIfMatchVersion(`W/"12"`)
	if err != nil || v == nil || *v != 12 {
		t.Fatalf("ParseIfMatchVersion weak etag = %v, %v", v, err)
	}
	v, err = orders.ParseIfMatchVersion("7")
	if err != nil || v == nil || *v != 7 {
		t.Fatalf("ParseIfMatchVersion numeric = %v, %v", v, err)
	}
	if _, err := orders.ParseIfMatchVersion("0"); !errors.Is(err, orders.ErrInvalidIfMatch) {
		t.Fatalf("expected ErrInvalidIfMatch for 0, got %v", err)
	}
	if _, err := orders.ParseIfMatchVersion("invalid"); !errors.Is(err, orders.ErrInvalidIfMatch) {
		t.Fatalf("expected ErrInvalidIfMatch for invalid, got %v", err)
	}

	d, err := orders.ParseOrderDate("2026-08-01")
	if err != nil || d.Format("2006-01-02") != "2026-08-01" {
		t.Fatalf("ParseOrderDate YYYY-MM-DD failed: %v, %v", d, err)
	}
	if _, err := orders.ParseOrderDate("not-a-date"); err == nil {
		t.Fatal("expected ParseOrderDate error for invalid date")
	}
}

func TestServiceValidation(t *testing.T) {
	t.Parallel()

	svc := orders.NewService(&stubOrderRepo{})
	validCustomerID := uuid.NewString()
	validProductID := uuid.NewString()

	t.Run("Rejects invalid CreateOrder fields", func(t *testing.T) {
		t.Parallel()
		confirmed := orders.StatusConfirmed
		_, err := svc.CreateOrder(context.Background(), uuid.NewString(), uuid.NewString(), orders.CreateOrderInput{
			CustomerID: "bad-uuid",
			Status:     &confirmed,
			Items:      nil,
		}, orders.RequestMeta{})

		var valErr *orders.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
		if valErr.FieldErrors["customerId"] == "" || valErr.FieldErrors["status"] == "" || valErr.FieldErrors["items"] == "" {
			t.Fatalf("expected field errors for customerId, status, items; got %+v", valErr.FieldErrors)
		}
	})

	t.Run("Rejects oversized Idempotency-Key", func(t *testing.T) {
		t.Parallel()
		longKey := strings.Repeat("k", 129)
		_, err := svc.CreateOrder(context.Background(), uuid.NewString(), uuid.NewString(), orders.CreateOrderInput{
			CustomerID:     validCustomerID,
			IdempotencyKey: &longKey,
			Items:          []orders.OrderLineInput{{ProductID: validProductID, Quantity: 1}},
		}, orders.RequestMeta{})
		if !errors.Is(err, orders.ErrInvalidIdempotencyKey) {
			t.Fatalf("expected ErrInvalidIdempotencyKey, got %v", err)
		}
	})

	t.Run("Rejects invalid orderId UUID as ErrOrderNotFound", func(t *testing.T) {
		t.Parallel()
		_, err := svc.GetOrder(context.Background(), uuid.NewString(), "not-a-uuid")
		if !errors.Is(err, orders.ErrOrderNotFound) {
			t.Fatalf("expected ErrOrderNotFound, got %v", err)
		}
	})

	t.Run("Rejects invalid ListOrders filters", func(t *testing.T) {
		t.Parallel()
		_, _, err := svc.ListOrders(context.Background(), uuid.NewString(), orders.ListOrdersQuery{Status: "bogus"})
		if !errors.Is(err, orders.ErrInvalidQueryParameter) {
			t.Fatalf("expected ErrInvalidQueryParameter for status, got %v", err)
		}
		_, _, err = svc.ListOrders(context.Background(), uuid.NewString(), orders.ListOrdersQuery{CustomerID: "bad"})
		if !errors.Is(err, orders.ErrInvalidQueryParameter) {
			t.Fatalf("expected ErrInvalidQueryParameter for customerId, got %v", err)
		}
	})
}

func TestHandlerTransportAndErrorMapping(t *testing.T) {
	t.Parallel()

	bizID := uuid.NewString()
	userID := uuid.NewString()
	orderID := uuid.NewString()
	customerID := uuid.NewString()
	productID := uuid.NewString()

	withTenantCtx := func(req *http.Request) *http.Request {
		ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: userID, Email: "owner@example.com"})
		ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: "owner"})
		return req.WithContext(ctx)
	}

	t.Run("Missing tenant context returns 403", func(t *testing.T) {
		t.Parallel()
		h := orders.NewHandler(orders.NewService(&stubOrderRepo{}))
		r := chi.NewRouter()
		r.Mount("/orders", h.Routes())

		req := httptest.NewRequest(http.MethodGet, "/orders", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("Unknown JSON fields return 400", func(t *testing.T) {
		t.Parallel()
		h := orders.NewHandler(orders.NewService(&stubOrderRepo{}))
		r := chi.NewRouter()
		r.Mount("/orders", h.Routes())

		body := `{"customerId":"` + customerID + `","totalMinor":1,"items":[{"productId":"` + productID + `","quantity":1}]}`
		req := withTenantCtx(httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader(body)))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("UpdateOrder distinguishes null notes vs omitted notes", func(t *testing.T) {
		t.Parallel()
		var captured orders.UpdateOrderInput
		repo := &stubOrderRepo{
			updateFn: func(ctx context.Context, businessID, oID, actorID string, input orders.UpdateOrderInput, parsedDate *time.Time, meta orders.RequestMeta) (*orders.Order, error) {
				captured = input
				return &orders.Order{ID: oID, BusinessID: businessID, Status: orders.StatusDraft, Items: []orders.OrderItem{}, Version: 2}, nil
			},
		}
		h := orders.NewHandler(orders.NewService(repo))
		r := chi.NewRouter()
		r.Mount("/orders", h.Routes())

		req := withTenantCtx(httptest.NewRequest(http.MethodPatch, "/orders/"+orderID, strings.NewReader(`{"notes":null}`)))
		req.Header.Set("If-Match", `"1"`)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !captured.NotesProvided || captured.Notes != nil {
			t.Fatalf("expected NotesProvided=true and Notes=nil, got %+v", captured)
		}
		if captured.ExpectedVersion == nil || *captured.ExpectedVersion != 1 {
			t.Fatalf("expected ExpectedVersion=1, got %v", captured.ExpectedVersion)
		}
	})

	t.Run("Maps insufficient stock, invalid state, and internal errors safely", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			repoErr  error
			wantCode int
			wantErr  string
		}{
			{name: "insufficient stock", repoErr: orders.ErrInsufficientStock, wantCode: http.StatusConflict, wantErr: "insufficient_stock"},
			{name: "invalid state", repoErr: orders.ErrInvalidOrderState, wantCode: http.StatusConflict, wantErr: "invalid_order_state"},
			{name: "version conflict", repoErr: orders.ErrVersionConflict, wantCode: http.StatusConflict, wantErr: "version_conflict"},
			{name: "idempotency conflict", repoErr: orders.ErrIdempotencyConflict, wantCode: http.StatusConflict, wantErr: "idempotency_conflict"},
			{name: "internal error masked", repoErr: errors.New("pq: password authentication failed"), wantCode: http.StatusInternalServerError, wantErr: "database_error"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repo := &stubOrderRepo{
					transitionFn: func(ctx context.Context, businessID, oID, actorID string, targetStatus orders.OrderStatus, input orders.TransitionOrderInput, meta orders.RequestMeta) (*orders.Order, error) {
						return nil, tc.repoErr
					},
				}
				h := orders.NewHandler(orders.NewService(repo))
				r := chi.NewRouter()
				r.Mount("/orders", h.Routes())

				req := withTenantCtx(httptest.NewRequest(http.MethodPost, "/orders/"+orderID+"/confirm", bytes.NewReader(nil)))
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				if rec.Code != tc.wantCode {
					t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantCode, rec.Body.String())
				}
				var payload struct {
					Error struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &payload)
				if payload.Error.Code != tc.wantErr {
					t.Fatalf("error.code = %q, want %q", payload.Error.Code, tc.wantErr)
				}
				if tc.wantCode == http.StatusInternalServerError && strings.Contains(payload.Error.Message, "password") {
					t.Fatal("internal error details leaked to client")
				}
			})
		}
	})
}
