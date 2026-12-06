package payments_test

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

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type stubPaymentRepo struct {
	createPaymentFn  func(ctx context.Context, businessID, actorID string, input payments.CreatePaymentInput, receivedAt time.Time, allocations []payments.PaymentAllocationInput, meta payments.RequestMeta) (*payments.Payment, error)
	getPaymentFn     func(ctx context.Context, businessID, paymentID string) (*payments.Payment, error)
	listPaymentsFn   func(ctx context.Context, businessID string, query payments.ListPaymentsQuery) ([]payments.Payment, string, error)
	allocateFn       func(ctx context.Context, businessID, paymentID, actorID string, input payments.AllocatePaymentInput, meta payments.RequestMeta) (*payments.Payment, error)
	createReminderFn func(ctx context.Context, businessID, actorID string, input payments.CreateReminderInput, scheduledFor *time.Time, meta payments.RequestMeta) (*payments.PaymentReminder, error)
	listRemindersFn  func(ctx context.Context, businessID string, query payments.ListRemindersQuery) ([]payments.PaymentReminder, string, error)
	cancelReminderFn func(ctx context.Context, businessID, reminderID, actorID string, idempotencyKey *string, meta payments.RequestMeta) (*payments.PaymentReminder, error)
}

func (s *stubPaymentRepo) CreatePayment(ctx context.Context, businessID, actorID string, input payments.CreatePaymentInput, receivedAt time.Time, allocations []payments.PaymentAllocationInput, meta payments.RequestMeta) (*payments.Payment, error) {
	return s.createPaymentFn(ctx, businessID, actorID, input, receivedAt, allocations, meta)
}

func (s *stubPaymentRepo) GetPaymentByID(ctx context.Context, businessID, paymentID string) (*payments.Payment, error) {
	return s.getPaymentFn(ctx, businessID, paymentID)
}

func (s *stubPaymentRepo) ListPayments(ctx context.Context, businessID string, query payments.ListPaymentsQuery) ([]payments.Payment, string, error) {
	return s.listPaymentsFn(ctx, businessID, query)
}

func (s *stubPaymentRepo) AllocatePayment(ctx context.Context, businessID, paymentID, actorID string, input payments.AllocatePaymentInput, meta payments.RequestMeta) (*payments.Payment, error) {
	return s.allocateFn(ctx, businessID, paymentID, actorID, input, meta)
}

func (s *stubPaymentRepo) CreateReminder(ctx context.Context, businessID, actorID string, input payments.CreateReminderInput, scheduledFor *time.Time, meta payments.RequestMeta) (*payments.PaymentReminder, error) {
	return s.createReminderFn(ctx, businessID, actorID, input, scheduledFor, meta)
}

func (s *stubPaymentRepo) ListReminders(ctx context.Context, businessID string, query payments.ListRemindersQuery) ([]payments.PaymentReminder, string, error) {
	return s.listRemindersFn(ctx, businessID, query)
}

func (s *stubPaymentRepo) CancelReminder(ctx context.Context, businessID, reminderID, actorID string, idempotencyKey *string, meta payments.RequestMeta) (*payments.PaymentReminder, error) {
	return s.cancelReminderFn(ctx, businessID, reminderID, actorID, idempotencyKey, meta)
}

func TestSumAllocationsAndPaymentState(t *testing.T) {
	t.Parallel()

	t.Run("Sums valid allocations", func(t *testing.T) {
		t.Parallel()
		sum, err := payments.SumAllocations([]payments.PaymentAllocationInput{
			{InvoiceID: uuid.NewString(), AmountMinor: 15000},
			{InvoiceID: uuid.NewString(), AmountMinor: 25000},
		})
		if err != nil || sum != 40000 {
			t.Fatalf("sum=%d err=%v, want 40000", sum, err)
		}
	})

	t.Run("Rejects non-positive and overflowing allocations", func(t *testing.T) {
		t.Parallel()
		if _, err := payments.SumAllocations([]payments.PaymentAllocationInput{{InvoiceID: uuid.NewString(), AmountMinor: 0}}); err == nil {
			t.Fatal("expected error for zero allocation")
		}
		if _, err := payments.SumAllocations([]payments.PaymentAllocationInput{
			{InvoiceID: uuid.NewString(), AmountMinor: math.MaxInt64 - 5},
			{InvoiceID: uuid.NewString(), AmountMinor: 10},
		}); err == nil {
			t.Fatal("expected error for allocation overflow")
		}
	})

	t.Run("Derives invoice and order payment statuses", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		futureDue := now.Add(24 * time.Hour)
		pastDue := now.Add(-24 * time.Hour)

		invSt, ordSt := payments.DeriveInvoicePaymentState(5000, 0, pastDue, now)
		if invSt != "paid" || ordSt != "paid" {
			t.Fatalf("settled state = (%s, %s), want (paid, paid)", invSt, ordSt)
		}

		invSt, ordSt = payments.DeriveInvoicePaymentState(2000, 3000, futureDue, now)
		if invSt != "partially_paid" || ordSt != "partially_paid" {
			t.Fatalf("partial state = (%s, %s), want (partially_paid, partially_paid)", invSt, ordSt)
		}

		invSt, ordSt = payments.DeriveInvoicePaymentState(0, 5000, pastDue, now)
		if invSt != "overdue" || ordSt != "overdue" {
			t.Fatalf("overdue unpaid state = (%s, %s), want (overdue, overdue)", invSt, ordSt)
		}

		invSt, ordSt = payments.DeriveInvoicePaymentState(0, 5000, futureDue, now)
		if invSt != "sent" || ordSt != "unpaid" {
			t.Fatalf("open unpaid state = (%s, %s), want (sent, unpaid)", invSt, ordSt)
		}
	})

	t.Run("Builds default reminder message with formatted currency", func(t *testing.T) {
		t.Parallel()
		msg := payments.BuildDefaultReminderMessage("Rahul", "INV-1001", "INR", 229750)
		if !strings.Contains(msg, "₹2297.50") || !strings.Contains(msg, "INV-1001") {
			t.Fatalf("unexpected reminder message: %q", msg)
		}
		if got := payments.FormatMinorMoney("USD", 105); got != "USD 1.05" {
			t.Fatalf("FormatMinorMoney = %q, want USD 1.05", got)
		}
	})
}

func TestServiceValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bizID := uuid.NewString()
	custID := uuid.NewString()
	invID := uuid.NewString()

	t.Run("RecordPayment validates fields and converts invoiceId shortcut", func(t *testing.T) {
		t.Parallel()
		var captured []payments.PaymentAllocationInput
		svc := payments.NewService(&stubPaymentRepo{
			createPaymentFn: func(_ context.Context, _ string, _ string, input payments.CreatePaymentInput, _ time.Time, allocs []payments.PaymentAllocationInput, _ payments.RequestMeta) (*payments.Payment, error) {
				captured = allocs
				return &payments.Payment{ID: uuid.NewString(), AmountMinor: input.AmountMinor}, nil
			},
		})

		_, err := svc.RecordPayment(ctx, bizID, "user-1", payments.CreatePaymentInput{
			CustomerID:  "bad-uuid",
			AmountMinor: 0,
			Method:      "crypto",
		}, payments.RequestMeta{})
		var valErr *payments.ValidationError
		if !errors.As(err, &valErr) || valErr.FieldErrors["customerId"] == "" || valErr.FieldErrors["amountMinor"] == "" || valErr.FieldErrors["method"] == "" {
			t.Fatalf("expected validation errors, got %v", err)
		}

		_, err = svc.RecordPayment(ctx, bizID, "user-1", payments.CreatePaymentInput{
			CustomerID:  custID,
			InvoiceID:   &invID,
			AmountMinor: 5000,
			Method:      payments.MethodUPI,
			Allocations: []payments.PaymentAllocationInput{{InvoiceID: invID, AmountMinor: 5000}},
		}, payments.RequestMeta{})
		if !errors.As(err, &valErr) || valErr.FieldErrors["allocations"] == "" {
			t.Fatalf("expected conflict between invoiceId and allocations, got %v", err)
		}

		_, err = svc.RecordPayment(ctx, bizID, "user-1", payments.CreatePaymentInput{
			CustomerID:  custID,
			InvoiceID:   &invID,
			AmountMinor: 7500,
			Method:      payments.MethodCash,
		}, payments.RequestMeta{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(captured) != 1 || captured[0].InvoiceID != invID || captured[0].AmountMinor != 7500 {
			t.Fatalf("unexpected captured allocations: %+v", captured)
		}
	})

	t.Run("RecordPayment rejects duplicate invoiceIds and allocation exceeding amount", func(t *testing.T) {
		t.Parallel()
		svc := payments.NewService(&stubPaymentRepo{})
		_, err := svc.RecordPayment(ctx, bizID, "user-1", payments.CreatePaymentInput{
			CustomerID:  custID,
			AmountMinor: 5000,
			Method:      payments.MethodCard,
			Allocations: []payments.PaymentAllocationInput{
				{InvoiceID: invID, AmountMinor: 2000},
				{InvoiceID: invID, AmountMinor: 2000},
			},
		}, payments.RequestMeta{})
		var valErr *payments.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError for duplicate invoiceId, got %v", err)
		}

		_, err = svc.RecordPayment(ctx, bizID, "user-1", payments.CreatePaymentInput{
			CustomerID:  custID,
			AmountMinor: 5000,
			Method:      payments.MethodCard,
			Allocations: []payments.PaymentAllocationInput{
				{InvoiceID: invID, AmountMinor: 6000},
			},
		}, payments.RequestMeta{})
		if !errors.As(err, &valErr) || valErr.FieldErrors["allocations"] == "" {
			t.Fatalf("expected ValidationError for over-allocation, got %v", err)
		}
	})

	t.Run("AllocatePayment, ListPayments, and Reminder validations", func(t *testing.T) {
		t.Parallel()
		svc := payments.NewService(&stubPaymentRepo{})

		if _, err := svc.AllocatePayment(ctx, bizID, "bad", "u1", payments.AllocatePaymentInput{}, payments.RequestMeta{}); !errors.Is(err, payments.ErrPaymentNotFound) {
			t.Fatalf("expected ErrPaymentNotFound, got %v", err)
		}
		if _, err := svc.AllocatePayment(ctx, bizID, uuid.NewString(), "u1", payments.AllocatePaymentInput{}, payments.RequestMeta{}); err == nil {
			t.Fatal("expected error for empty allocations")
		}
		if _, _, err := svc.ListPayments(ctx, bizID, payments.ListPaymentsQuery{Method: "wire"}); !errors.Is(err, payments.ErrInvalidQueryParameter) {
			t.Fatalf("expected ErrInvalidQueryParameter, got %v", err)
		}
		if _, _, err := svc.ListReminders(ctx, bizID, payments.ListRemindersQuery{Channel: "carrier_pigeon"}); !errors.Is(err, payments.ErrInvalidQueryParameter) {
			t.Fatalf("expected ErrInvalidQueryParameter, got %v", err)
		}
		if _, err := svc.CancelReminder(ctx, bizID, "bad", "u1", nil, payments.RequestMeta{}); !errors.Is(err, payments.ErrReminderNotFound) {
			t.Fatalf("expected ErrReminderNotFound, got %v", err)
		}
		badSchedule := "not-a-date"
		_, err := svc.CreateReminder(ctx, bizID, "u1", payments.CreateReminderInput{
			InvoiceID:    "bad",
			Channel:      "fax",
			ScheduledFor: &badSchedule,
		}, payments.RequestMeta{})
		var valErr *payments.ValidationError
		if !errors.As(err, &valErr) || valErr.FieldErrors["invoiceId"] == "" || valErr.FieldErrors["channel"] == "" || valErr.FieldErrors["scheduledFor"] == "" {
			t.Fatalf("expected reminder field errors, got %v", err)
		}
	})
}

func withTenantAndUser(req *http.Request, bizID, userID string) *http.Request {
	ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: userID, Email: "owner@example.com"})
	ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: "owner"})
	return req.WithContext(ctx)
}

func mountPaymentsRouter(h *payments.Handler) http.Handler {
	r := chi.NewRouter()
	r.Mount("/payments", h.Routes())
	r.Mount("/payment-reminders", h.ReminderRoutes())
	return r
}

func TestPaymentsHandlerHTTP(t *testing.T) {
	t.Parallel()
	bizID := uuid.NewString()
	userID := uuid.NewString()
	custID := uuid.NewString()
	invID := uuid.NewString()
	payID := uuid.NewString()
	remID := uuid.NewString()

	t.Run("Rejects missing tenant context and malformed requests", func(t *testing.T) {
		t.Parallel()
		h := payments.NewHandler(payments.NewService(&stubPaymentRepo{}))
		router := mountPaymentsRouter(h)

		req := httptest.NewRequest(http.MethodGet, "/payments", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("missing tenant status = %d, want 403", rec.Code)
		}

		badLimit := withTenantAndUser(httptest.NewRequest(http.MethodGet, "/payments?limit=abc", nil), bizID, userID)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, badLimit)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad limit status = %d, want 400", rec.Code)
		}

		unknownField := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payments", strings.NewReader(`{"customerId":"`+custID+`","amountMinor":1000,"method":"upi","extra":1}`)), bizID, userID)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, unknownField)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unknown field status = %d, want 400", rec.Code)
		}

		badIfMatch := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payments/"+payID+"/allocations", strings.NewReader(`{"allocations":[]}`)), bizID, userID)
		badIfMatch.Header.Set("If-Match", "abc")
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, badIfMatch)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad If-Match status = %d, want 400", rec.Code)
		}
	})

	t.Run("Maps conflicts and succeeds for payments, allocations, and reminders", func(t *testing.T) {
		t.Parallel()
		var gotIdem string
		var gotVersion *int

		repo := &stubPaymentRepo{
			createPaymentFn: func(_ context.Context, _ string, _ string, input payments.CreatePaymentInput, _ time.Time, allocs []payments.PaymentAllocationInput, _ payments.RequestMeta) (*payments.Payment, error) {
				if input.IdempotencyKey != nil {
					gotIdem = *input.IdempotencyKey
				}
				return &payments.Payment{
					ID:            payID,
					BusinessID:    bizID,
					CustomerID:    input.CustomerID,
					PaymentNumber: "PAY-1001",
					Method:        input.Method,
					Status:        payments.StatusCompleted,
					AmountMinor:   input.AmountMinor,
					Currency:      "INR",
					Allocations:   []payments.PaymentAllocation{},
				}, nil
			},
			allocateFn: func(_ context.Context, _ string, _ string, _ string, input payments.AllocatePaymentInput, _ payments.RequestMeta) (*payments.Payment, error) {
				gotVersion = input.ExpectedVersion
				return nil, payments.ErrAllocationExceedsInvoice
			},
			listPaymentsFn: func(_ context.Context, _ string, _ payments.ListPaymentsQuery) ([]payments.Payment, string, error) {
				return []payments.Payment{{ID: payID, PaymentNumber: "PAY-1001"}}, "", nil
			},
			createReminderFn: func(_ context.Context, _ string, _ string, input payments.CreateReminderInput, _ *time.Time, _ payments.RequestMeta) (*payments.PaymentReminder, error) {
				return &payments.PaymentReminder{
					ID:               remID,
					BusinessID:       bizID,
					CustomerID:       custID,
					InvoiceID:        input.InvoiceID,
					OutstandingMinor: 5000,
					Channel:          input.Channel,
					Status:           payments.ReminderSent,
					Message:          "Reminder",
				}, nil
			},
			cancelReminderFn: func(_ context.Context, _ string, _ string, _ string, _ *string, _ payments.RequestMeta) (*payments.PaymentReminder, error) {
				return nil, payments.ErrInvalidReminderState
			},
		}
		h := payments.NewHandler(payments.NewService(repo))
		router := mountPaymentsRouter(h)

		body, _ := json.Marshal(map[string]any{
			"customerId":  custID,
			"invoiceId":   invID,
			"amountMinor": 5000,
			"method":      "upi",
			"reference":   "UPI-123",
		})
		createReq := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payments", bytes.NewReader(body)), bizID, userID)
		createReq.Header.Set("Idempotency-Key", "pay-idem-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, createReq)
		if rec.Code != http.StatusCreated || gotIdem != "pay-idem-1" {
			t.Fatalf("create status=%d idem=%q body=%s", rec.Code, gotIdem, rec.Body.String())
		}

		allocReq := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payments/"+payID+"/allocations", strings.NewReader(`{"allocations":[{"invoiceId":"`+invID+`","amountMinor":9999}]}`)), bizID, userID)
		allocReq.Header.Set("If-Match", `"2"`)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, allocReq)
		if rec.Code != http.StatusConflict || gotVersion == nil || *gotVersion != 2 {
			t.Fatalf("allocate conflict status=%d version=%v body=%s", rec.Code, gotVersion, rec.Body.String())
		}

		remReq := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payment-reminders", strings.NewReader(`{"invoiceId":"`+invID+`","channel":"whatsapp"}`)), bizID, userID)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, remReq)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create reminder status=%d body=%s", rec.Code, rec.Body.String())
		}

		cancelReq := withTenantAndUser(httptest.NewRequest(http.MethodPost, "/payment-reminders/"+remID+"/cancel", nil), bizID, userID)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, cancelReq)
		if rec.Code != http.StatusConflict {
			t.Fatalf("cancel reminder status=%d, want 409", rec.Code)
		}
	})
}
