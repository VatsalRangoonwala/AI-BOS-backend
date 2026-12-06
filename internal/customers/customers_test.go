package customers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type mockAuditLogger struct{}

func (m *mockAuditLogger) Log(ctx context.Context, entry audit.Entry) error {
	return nil
}

type stubCustomerStore struct {
	getLedgerFn func(ctx context.Context, businessID, customerID string, limit int) (*customers.CustomerLedgerSummary, error)
}

func (s *stubCustomerStore) Create(context.Context, *customers.Customer) error { return nil }
func (s *stubCustomerStore) GetByID(context.Context, string, string) (*customers.Customer, error) {
	return nil, customers.ErrCustomerNotFound
}
func (s *stubCustomerStore) Update(context.Context, string, string, customers.UpdateCustomerInput) (*customers.Customer, error) {
	return nil, nil
}
func (s *stubCustomerStore) Archive(context.Context, string, string) error { return nil }
func (s *stubCustomerStore) List(context.Context, string, customers.ListCustomersQuery) ([]customers.Customer, string, error) {
	return nil, "", nil
}
func (s *stubCustomerStore) GetLedger(ctx context.Context, businessID, customerID string, limit int) (*customers.CustomerLedgerSummary, error) {
	return s.getLedgerFn(ctx, businessID, customerID, limit)
}

func TestCustomerValidation(t *testing.T) {
	t.Run("Reject empty customer name", func(t *testing.T) {
		svc := customers.NewService(nil, &mockAuditLogger{})
		_, err := svc.CreateCustomer(context.Background(), "biz-1", "user-1", customers.CreateCustomerInput{
			Name: "   ",
		}, customers.RequestMeta{})
		if err != customers.ErrInvalidCustomerName {
			t.Fatalf("expected ErrInvalidCustomerName, got %v", err)
		}
	})

	t.Run("Ledger rejects non-UUID customerId and returns repository summary", func(t *testing.T) {
		bizID := uuid.NewString()
		custID := uuid.NewString()
		var gotLimit int

		svc := customers.NewService(&stubCustomerStore{
			getLedgerFn: func(_ context.Context, bID, cID string, limit int) (*customers.CustomerLedgerSummary, error) {
				gotLimit = limit
				return &customers.CustomerLedgerSummary{
					CustomerID:             cID,
					TotalBilledMinor:       429700,
					TotalPaidMinor:         200000,
					AllocatedMinor:         200000,
					UnallocatedCreditMinor: 0,
					OutstandingMinor:       229700,
					OverdueMinor:           0,
					Currency:               "INR",
					Entries: []customers.CustomerLedgerEntry{
						{
							ID:                  uuid.NewString(),
							BusinessID:          bID,
							CustomerID:          cID,
							Date:                time.Now().UTC(),
							TransactionType:     "payment",
							Description:         "Payment PAY-1001",
							CreditMinor:         200000,
							RunningBalanceMinor: 229700,
						},
					},
				}, nil
			},
		}, &mockAuditLogger{})

		if _, err := svc.GetCustomerLedger(context.Background(), bizID, "not-a-uuid", 50); err != customers.ErrCustomerNotFound {
			t.Fatalf("expected ErrCustomerNotFound, got %v", err)
		}

		summary, err := svc.GetCustomerLedger(context.Background(), bizID, custID, 50)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotLimit != 50 || summary.OutstandingMinor != 229700 || len(summary.Entries) != 1 {
			t.Fatalf("unexpected summary: limit=%d summary=%+v", gotLimit, summary)
		}
	})

	t.Run("Ledger HTTP handler validates limit and maps 200", func(t *testing.T) {
		bizID := uuid.NewString()
		custID := uuid.NewString()
		h := customers.NewHandler(customers.NewService(&stubCustomerStore{
			getLedgerFn: func(_ context.Context, _, cID string, _ int) (*customers.CustomerLedgerSummary, error) {
				return &customers.CustomerLedgerSummary{
					CustomerID:       cID,
					TotalBilledMinor: 10000,
					TotalPaidMinor:   4000,
					OutstandingMinor: 6000,
					Currency:         "INR",
					Entries:          []customers.CustomerLedgerEntry{},
				}, nil
			},
		}, &mockAuditLogger{}))

		r := chi.NewRouter()
		r.Mount("/customers", h.Routes())

		badReq := httptest.NewRequest(http.MethodGet, "/customers/"+custID+"/ledger?limit=0", nil)
		badReq = badReq.WithContext(authctx.WithTenant(badReq.Context(), authctx.TenantContext{BusinessID: bizID, Role: "owner"}))
		badRec := httptest.NewRecorder()
		r.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("invalid limit status = %d, want 400", badRec.Code)
		}

		okReq := httptest.NewRequest(http.MethodGet, "/customers/"+custID+"/ledger?limit=25", nil)
		okReq = okReq.WithContext(authctx.WithTenant(okReq.Context(), authctx.TenantContext{BusinessID: bizID, Role: "owner"}))
		okRec := httptest.NewRecorder()
		r.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("ok status = %d, body = %s", okRec.Code, okRec.Body.String())
		}
		var env struct {
			Data customers.CustomerLedgerSummary `json:"data"`
		}
		if err := json.Unmarshal(okRec.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if env.Data.OutstandingMinor != 6000 || env.Data.Entries == nil {
			t.Fatalf("unexpected ledger response: %+v", env.Data)
		}
	})
}
