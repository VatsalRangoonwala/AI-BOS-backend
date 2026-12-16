package invoices_test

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

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type stubInvoiceRepo struct {
	createFn func(ctx context.Context, businessID, actorID string, input invoices.CreateInvoiceInput, invoiceDate, dueDate time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error)
	getFn    func(ctx context.Context, businessID, invoiceID string) (*invoices.Invoice, error)
	getPDFFn func(ctx context.Context, businessID, invoiceID string) (*invoices.Invoice, invoices.BusinessSnapshot, error)
	listFn   func(ctx context.Context, businessID string, query invoices.ListInvoicesQuery) ([]invoices.Invoice, string, error)
	updateFn func(ctx context.Context, businessID, invoiceID, actorID string, input invoices.UpdateInvoiceInput, parsedInvoiceDate, parsedDueDate *time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error)
	issueFn  func(ctx context.Context, businessID, invoiceID, actorID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error)
	voidFn   func(ctx context.Context, businessID, invoiceID, actorID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error)
	shareFn  func(ctx context.Context, businessID, invoiceID, actorID string, channel invoices.ShareChannel, meta invoices.RequestMeta) (*invoices.ShareInvoiceResult, error)
}

func (s *stubInvoiceRepo) CreateInvoice(ctx context.Context, businessID, actorID string, input invoices.CreateInvoiceInput, invoiceDate, dueDate time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error) {
	return s.createFn(ctx, businessID, actorID, input, invoiceDate, dueDate, meta)
}

func (s *stubInvoiceRepo) GetInvoiceByID(ctx context.Context, businessID, invoiceID string) (*invoices.Invoice, error) {
	return s.getFn(ctx, businessID, invoiceID)
}

func (s *stubInvoiceRepo) GetInvoiceForPDF(ctx context.Context, businessID, invoiceID string) (*invoices.Invoice, invoices.BusinessSnapshot, error) {
	return s.getPDFFn(ctx, businessID, invoiceID)
}

func (s *stubInvoiceRepo) ListInvoices(ctx context.Context, businessID string, query invoices.ListInvoicesQuery) ([]invoices.Invoice, string, error) {
	return s.listFn(ctx, businessID, query)
}

func (s *stubInvoiceRepo) UpdateInvoice(ctx context.Context, businessID, invoiceID, actorID string, input invoices.UpdateInvoiceInput, parsedInvoiceDate, parsedDueDate *time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error) {
	return s.updateFn(ctx, businessID, invoiceID, actorID, input, parsedInvoiceDate, parsedDueDate, meta)
}

func (s *stubInvoiceRepo) IssueInvoice(ctx context.Context, businessID, invoiceID, actorID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error) {
	return s.issueFn(ctx, businessID, invoiceID, actorID, input, meta)
}

func (s *stubInvoiceRepo) VoidInvoice(ctx context.Context, businessID, invoiceID, actorID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error) {
	return s.voidFn(ctx, businessID, invoiceID, actorID, input, meta)
}

func (s *stubInvoiceRepo) ShareInvoice(ctx context.Context, businessID, invoiceID, actorID string, channel invoices.ShareChannel, meta invoices.RequestMeta) (*invoices.ShareInvoiceResult, error) {
	return s.shareFn(ctx, businessID, invoiceID, actorID, channel, meta)
}

func TestCalculateInvoiceTotals(t *testing.T) {
	t.Parallel()

	t.Run("Computes multi-line subtotal, discount, and 18% GST with half-up rounding", func(t *testing.T) {
		t.Parallel()
		lines := []invoices.PricedLine{
			{ProductID: "p1", Quantity: 2, UnitPriceMinor: 100000, DiscountMinor: 5000},
			{ProductID: "p2", Quantity: 1, UnitPriceMinor: 3333, DiscountMinor: 0},
		}
		// Line 1: 195000, Line 2: 3333 -> Subtotal: 198333, Invoice discount: 1000 -> Taxable: 197333
		// Tax @ 1800 bps (18%): (197333 * 1800 + 5000) / 10000 = 355199400 + 5000 = 355204400 / 10000 = 35519? Wait: 197333*1800 = 355199400 -> 355204400 / 10000 = 35520
		totals, err := invoices.CalculateInvoiceTotals(lines, 1000, 1800)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if totals.SubtotalMinor != 198333 {
			t.Fatalf("subtotal = %d, want 198333", totals.SubtotalMinor)
		}
		if totals.TaxAmountMinor != 35520 {
			t.Fatalf("tax = %d, want 35520", totals.TaxAmountMinor)
		}
		if totals.TotalMinor != 197333+35520 {
			t.Fatalf("total = %d, want %d", totals.TotalMinor, 197333+35520)
		}
		// Line 2 tax @ 1800 bps: (3333 * 1800 + 5000) / 10000 = (5999400 + 5000) / 10000 = 600
		if lines[1].TaxAmountMinor != 600 {
			t.Fatalf("line 2 tax = %d, want 600", lines[1].TaxAmountMinor)
		}
	})

	t.Run("Rejects invalid tax rate basis points", func(t *testing.T) {
		t.Parallel()
		_, err := invoices.CalculateInvoiceTotals([]invoices.PricedLine{
			{ProductID: "p1", Quantity: 1, UnitPriceMinor: 1000},
		}, 0, 10001)
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})

	t.Run("Rejects invoice discount exceeding subtotal", func(t *testing.T) {
		t.Parallel()
		_, err := invoices.CalculateInvoiceTotals([]invoices.PricedLine{
			{ProductID: "p1", Quantity: 1, UnitPriceMinor: 5000, DiscountMinor: 0},
		}, 5001, 0)
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})

	t.Run("Rejects line total overflow", func(t *testing.T) {
		t.Parallel()
		_, err := invoices.CalculateLineTotal(math.MaxInt64/2+1, 2, 0)
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
	})
}

func TestEffectiveStatusAndCanVoid(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	past := now.Add(-24 * time.Hour)
	future := now.Add(24 * time.Hour)

	if got := invoices.EffectiveInvoiceStatus(invoices.StatusSent, past, 1000, now); got != invoices.StatusOverdue {
		t.Fatalf("sent past due = %s, want overdue", got)
	}
	if got := invoices.EffectiveInvoiceStatus(invoices.StatusPartiallyPaid, past, 500, now); got != invoices.StatusOverdue {
		t.Fatalf("partially_paid past due = %s, want overdue", got)
	}
	if got := invoices.EffectiveInvoiceStatus(invoices.StatusSent, past, 0, now); got != invoices.StatusSent {
		t.Fatalf("sent zero balance = %s, want sent", got)
	}
	if got := invoices.EffectiveInvoiceStatus(invoices.StatusDraft, past, 1000, now); got != invoices.StatusDraft {
		t.Fatalf("draft past due = %s, want draft", got)
	}
	if got := invoices.EffectiveInvoiceStatus(invoices.StatusSent, future, 1000, now); got != invoices.StatusSent {
		t.Fatalf("sent future due = %s, want sent", got)
	}

	if err := invoices.CanVoidInvoice(invoices.StatusCancelled, 0); !errors.Is(err, invoices.ErrInvalidInvoiceState) {
		t.Fatalf("cancelled void = %v, want ErrInvalidInvoiceState", err)
	}
	if err := invoices.CanVoidInvoice(invoices.StatusPartiallyPaid, 100); !errors.Is(err, invoices.ErrInvoiceHasPayments) {
		t.Fatalf("paid invoice void = %v, want ErrInvoiceHasPayments", err)
	}
	if err := invoices.CanVoidInvoice(invoices.StatusSent, 0); err != nil {
		t.Fatalf("sent zero-paid void = %v, want nil", err)
	}
}

func TestRenderInvoicePDF(t *testing.T) {
	t.Parallel()

	custName := "Verma Electronics (Pvt) Ltd"
	billingAddr := "14 MG Road, Indore"
	notes := "Thank you \\ prompt payment appreciated"
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

	inv := &invoices.Invoice{
		ID:                 uuid.NewString(),
		BusinessID:         uuid.NewString(),
		CustomerID:         uuid.NewString(),
		CustomerName:       &custName,
		InvoiceNumber:      "INV-1001",
		BillingAddress:     &billingAddr,
		Status:             invoices.StatusSent,
		DeliveryStatus:     invoices.DeliveryNotSent,
		InvoiceDate:        now,
		DueDate:            now.Add(7 * 24 * time.Hour),
		Notes:              &notes,
		SubtotalMinor:      100000,
		DiscountMinor:      5000,
		TaxRateBasisPoints: 1800,
		TaxAmountMinor:     17100,
		TotalMinor:         112100,
		AmountPaidMinor:    0,
		BalanceDueMinor:    112100,
		Currency:           "INR",
		Version:            2,
		Items: []invoices.InvoiceItem{
			{
				ID:                 uuid.NewString(),
				ProductID:          uuid.NewString(),
				ProductName:        "Bluetooth Speaker",
				SKU:                "SPK-01",
				Unit:               "pcs",
				Quantity:           2,
				UnitPriceMinor:     50000,
				DiscountMinor:      0,
				TaxRateBasisPoints: 1800,
				TaxAmountMinor:     18000,
				LineTotalMinor:     100000,
			},
		},
	}
	legal := "Kiran Enterprises LLP"
	pdfBytes, err := invoices.RenderInvoicePDF(inv, invoices.BusinessSnapshot{
		Name:      "Kiran Store",
		LegalName: &legal,
		Currency:  "INR",
	})
	if err != nil {
		t.Fatalf("RenderInvoicePDF error: %v", err)
	}
	pdfText := string(pdfBytes)
	if !strings.HasPrefix(pdfText, "%PDF-1.4\n") {
		t.Fatalf("PDF missing header: %q", pdfText[:20])
	}
	if !strings.HasSuffix(strings.TrimSpace(pdfText), "%%EOF") {
		t.Fatalf("PDF missing %%%%EOF trailer")
	}
	for _, needle := range []string{"INV-1001", "Kiran Enterprises LLP", `Verma Electronics \(Pvt\) Ltd`, "Bluetooth Speaker", "xref", "startxref"} {
		if !strings.Contains(pdfText, needle) {
			t.Fatalf("PDF missing expected content %q", needle)
		}
	}
}

func TestServiceValidation(t *testing.T) {
	t.Parallel()

	bizID := uuid.NewString()
	userID := uuid.NewString()
	customerID := uuid.NewString()
	orderID := uuid.NewString()
	productID := uuid.NewString()

	t.Run("Allows omitted items when orderId is provided and requires items otherwise", func(t *testing.T) {
		t.Parallel()
		called := false
		svc := invoices.NewService(&stubInvoiceRepo{
			createFn: func(ctx context.Context, businessID, actorID string, input invoices.CreateInvoiceInput, invoiceDate, dueDate time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error) {
				called = true
				return &invoices.Invoice{ID: uuid.NewString(), BusinessID: businessID, Status: invoices.StatusDraft, Items: []invoices.InvoiceItem{}}, nil
			},
		})

		_, err := svc.CreateInvoice(context.Background(), bizID, userID, invoices.CreateInvoiceInput{
			CustomerID: customerID,
		}, invoices.RequestMeta{})
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) || valErr.FieldErrors["items"] == "" {
			t.Fatalf("expected items validation error, got %v", err)
		}
		if called {
			t.Fatal("repo should not be called on invalid create input")
		}

		_, err = svc.CreateInvoice(context.Background(), bizID, userID, invoices.CreateInvoiceInput{
			CustomerID:         customerID,
			OrderID:            &orderID,
			TaxRateBasisPoints: 1800,
		}, invoices.RequestMeta{})
		if err != nil {
			t.Fatalf("order-linked invoice failed: %v", err)
		}
		if !called {
			t.Fatal("expected repo.CreateInvoice to be called for order-linked invoice")
		}
	})

	t.Run("Rejects dueDate before invoiceDate", func(t *testing.T) {
		t.Parallel()
		svc := invoices.NewService(&stubInvoiceRepo{})
		invDate := "2026-11-29"
		dueDate := "2026-11-28"
		_, err := svc.CreateInvoice(context.Background(), bizID, userID, invoices.CreateInvoiceInput{
			CustomerID:  customerID,
			InvoiceDate: &invDate,
			DueDate:     &dueDate,
			Items:       []invoices.InvoiceLineInput{{ProductID: productID, Quantity: 1}},
		}, invoices.RequestMeta{})
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) || valErr.FieldErrors["dueDate"] == "" {
			t.Fatalf("expected dueDate validation error, got %v", err)
		}
	})

	t.Run("Validates ListInvoices query parameters and ShareInvoice channel", func(t *testing.T) {
		t.Parallel()
		var sharedChannel invoices.ShareChannel
		svc := invoices.NewService(&stubInvoiceRepo{
			shareFn: func(ctx context.Context, businessID, invoiceID, actorID string, channel invoices.ShareChannel, meta invoices.RequestMeta) (*invoices.ShareInvoiceResult, error) {
				sharedChannel = channel
				return &invoices.ShareInvoiceResult{InvoiceID: invoiceID, Channel: channel, DeliveryStatus: invoices.DeliveryNotSent, ShareURL: "https://example.test/i/" + invoiceID}, nil
			},
		})

		if _, _, err := svc.ListInvoices(context.Background(), bizID, invoices.ListInvoicesQuery{Status: "unknown"}); !errors.Is(err, invoices.ErrInvalidQueryParameter) {
			t.Fatalf("invalid status = %v, want ErrInvalidQueryParameter", err)
		}
		if _, _, err := svc.ListInvoices(context.Background(), bizID, invoices.ListInvoicesQuery{OrderID: "not-uuid"}); !errors.Is(err, invoices.ErrInvalidQueryParameter) {
			t.Fatalf("invalid orderId = %v, want ErrInvalidQueryParameter", err)
		}

		res, err := svc.ShareInvoice(context.Background(), bizID, uuid.NewString(), userID, invoices.ShareInvoiceInput{}, invoices.RequestMeta{})
		if err != nil || sharedChannel != invoices.ChannelLink || res.Channel != invoices.ChannelLink {
			t.Fatalf("expected default link share channel, got res=%+v err=%v", res, err)
		}

		_, err = svc.ShareInvoice(context.Background(), bizID, uuid.NewString(), userID, invoices.ShareInvoiceInput{Channel: "sms"}, invoices.RequestMeta{})
		var valErr *invoices.ValidationError
		if !errors.As(err, &valErr) || valErr.FieldErrors["channel"] == "" {
			t.Fatalf("expected channel validation error, got %v", err)
		}
	})
}

func TestHandlerTransportAndErrorMapping(t *testing.T) {
	t.Parallel()

	bizID := uuid.NewString()
	userID := uuid.NewString()
	invoiceID := uuid.NewString()
	customerID := uuid.NewString()
	productID := uuid.NewString()

	withTenantCtx := func(req *http.Request) *http.Request {
		ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: userID, Email: "owner@example.com"})
		ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: "owner"})
		return req.WithContext(ctx)
	}

	t.Run("Rejects unknown JSON fields and client-supplied totals on create", func(t *testing.T) {
		t.Parallel()
		h := invoices.NewHandler(invoices.NewService(&stubInvoiceRepo{}))
		r := chi.NewRouter()
		r.Mount("/invoices", h.Routes())

		body := `{"customerId":"` + customerID + `","totalMinor":1,"items":[{"productId":"` + productID + `","quantity":1}]}`
		req := withTenantCtx(httptest.NewRequest(http.MethodPost, "/invoices", strings.NewReader(body)))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("UpdateInvoice distinguishes null reference and notes vs omitted", func(t *testing.T) {
		t.Parallel()
		var captured invoices.UpdateInvoiceInput
		repo := &stubInvoiceRepo{
			updateFn: func(ctx context.Context, businessID, id, actorID string, input invoices.UpdateInvoiceInput, parsedInvoiceDate, parsedDueDate *time.Time, meta invoices.RequestMeta) (*invoices.Invoice, error) {
				captured = input
				return &invoices.Invoice{ID: id, BusinessID: businessID, Status: invoices.StatusDraft, Items: []invoices.InvoiceItem{}, Version: 2}, nil
			},
		}
		h := invoices.NewHandler(invoices.NewService(repo))
		r := chi.NewRouter()
		r.Mount("/invoices", h.Routes())

		req := withTenantCtx(httptest.NewRequest(http.MethodPatch, "/invoices/"+invoiceID, strings.NewReader(`{"notes":null}`)))
		req.Header.Set("If-Match", `"1"`)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !captured.NotesProvided || captured.Notes != nil {
			t.Fatalf("expected NotesProvided=true and Notes=nil, got %+v", captured)
		}
		if captured.ReferenceProvided {
			t.Fatalf("expected ReferenceProvided=false when omitted")
		}
		if captured.ExpectedVersion == nil || *captured.ExpectedVersion != 1 {
			t.Fatalf("expected ExpectedVersion=1, got %v", captured.ExpectedVersion)
		}
	})

	t.Run("DownloadPDF returns binary PDF headers and payload", func(t *testing.T) {
		t.Parallel()
		cust := "Mehta Traders"
		repo := &stubInvoiceRepo{
			getPDFFn: func(ctx context.Context, businessID, id string) (*invoices.Invoice, invoices.BusinessSnapshot, error) {
				return &invoices.Invoice{
					ID:            id,
					BusinessID:    businessID,
					InvoiceNumber: "INV-1042\r\n",
					CustomerName:  &cust,
					InvoiceDate:   time.Now().UTC(),
					DueDate:       time.Now().UTC().Add(24 * time.Hour),
					Currency:      "INR",
					Items:         []invoices.InvoiceItem{{ProductName: "Tea", Quantity: 1, UnitPriceMinor: 1000, LineTotalMinor: 1000}},
				}, invoices.BusinessSnapshot{Name: "AIBOS Demo", Currency: "INR"}, nil
			},
		}
		h := invoices.NewHandler(invoices.NewService(repo))
		r := chi.NewRouter()
		r.Mount("/invoices", h.Routes())

		req := withTenantCtx(httptest.NewRequest(http.MethodGet, "/invoices/"+invoiceID+"/pdf", nil))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
			t.Fatalf("Content-Type = %q, want application/pdf", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, `"INV-1042.pdf"`) {
			t.Fatalf("Content-Disposition = %q, expected sanitized filename INV-1042.pdf", got)
		}
		if !bytes.HasPrefix(rec.Body.Bytes(), []byte("%PDF-1.4")) {
			t.Fatalf("unexpected PDF prefix: %q", rec.Body.Bytes()[:10])
		}
	})

	t.Run("Maps conflict errors and masks internal errors", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			repoErr  error
			wantCode int
			wantErr  string
		}{
			{name: "insufficient stock", repoErr: invoices.ErrInsufficientStock, wantCode: http.StatusConflict, wantErr: "insufficient_stock"},
			{name: "invalid state", repoErr: invoices.ErrInvalidInvoiceState, wantCode: http.StatusConflict, wantErr: "invalid_invoice_state"},
			{name: "has payments", repoErr: invoices.ErrInvoiceHasPayments, wantCode: http.StatusConflict, wantErr: "invoice_has_payments"},
			{name: "order invoiced", repoErr: invoices.ErrOrderAlreadyInvoiced, wantCode: http.StatusConflict, wantErr: "order_already_invoiced"},
			{name: "internal masked", repoErr: errors.New("pq: secret connection string leak"), wantCode: http.StatusInternalServerError, wantErr: "database_error"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repo := &stubInvoiceRepo{
					issueFn: func(ctx context.Context, businessID, id, actorID string, input invoices.TransitionInvoiceInput, meta invoices.RequestMeta) (*invoices.Invoice, error) {
						return nil, tc.repoErr
					},
				}
				h := invoices.NewHandler(invoices.NewService(repo))
				r := chi.NewRouter()
				r.Mount("/invoices", h.Routes())

				req := withTenantCtx(httptest.NewRequest(http.MethodPost, "/invoices/"+invoiceID+"/issue", bytes.NewReader(nil)))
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
				if tc.wantCode == http.StatusInternalServerError && strings.Contains(payload.Error.Message, "secret") {
					t.Fatal("internal error details leaked to client")
				}
			})
		}
	})

	t.Run("DownloadPDF format=url handles disabled storage, invalid format, and signed URLs", func(t *testing.T) {
		t.Parallel()
		fileID := uuid.NewString()
		store := &stubObjectStore{
			enabled: true,
			objects: map[string][]byte{
				"businesses/" + uuid.Nil.String() + "/invoices/" + invoiceID + "/v1.pdf": []byte("%PDF-1.4\nstored"),
			},
		}

		repo := &stubInvoiceFileRepo{
			stubInvoiceRepo: stubInvoiceRepo{
				getFn: func(ctx context.Context, businessID, id string) (*invoices.Invoice, error) {
					return &invoices.Invoice{
						ID:            id,
						BusinessID:    businessID,
						InvoiceNumber: "INV-2001",
						Status:        invoices.StatusSent,
						PDFFileID:     &fileID,
						Items:         []invoices.InvoiceItem{},
					}, nil
				},
				getPDFFn: func(ctx context.Context, businessID, id string) (*invoices.Invoice, invoices.BusinessSnapshot, error) {
					return &invoices.Invoice{
						ID:            id,
						BusinessID:    businessID,
						InvoiceNumber: "INV-2001",
						Status:        invoices.StatusSent,
						PDFFileID:     &fileID,
						Items:         []invoices.InvoiceItem{},
					}, invoices.BusinessSnapshot{Name: "AIBOS Demo", Currency: "INR"}, nil
				},
				shareFn: func(ctx context.Context, businessID, id, actorID string, channel invoices.ShareChannel, meta invoices.RequestMeta) (*invoices.ShareInvoiceResult, error) {
					return &invoices.ShareInvoiceResult{
						InvoiceID:      id,
						Channel:        channel,
						DeliveryStatus: invoices.DeliverySent,
						ShareURL:       "/fallback/share",
					}, nil
				},
			},
			ensureFn: func(ctx context.Context, businessID, id string) (string, error) {
				return fileID, nil
			},
			keyFn: func(ctx context.Context, businessID, fid string) (string, error) {
				return "businesses/" + uuid.Nil.String() + "/invoices/" + invoiceID + "/v1.pdf", nil
			},
		}

		// Disabled storage returns 503 on ?format=url and 400 on invalid format
		svcDisabled := invoices.NewService(repo)
		hDisabled := invoices.NewHandler(svcDisabled)
		rDisabled := chi.NewRouter()
		rDisabled.Mount("/invoices", hDisabled.Routes())

		req503 := withTenantCtx(httptest.NewRequest(http.MethodGet, "/invoices/"+invoiceID+"/pdf?format=url", nil))
		rec503 := httptest.NewRecorder()
		rDisabled.ServeHTTP(rec503, req503)
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", rec503.Code, rec503.Body.String())
		}

		req400 := withTenantCtx(httptest.NewRequest(http.MethodGet, "/invoices/"+invoiceID+"/pdf?format=csv", nil))
		rec400 := httptest.NewRecorder()
		rDisabled.ServeHTTP(rec400, req400)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec400.Code, rec400.Body.String())
		}

		// Enabled storage returns signed URL JSON on ?format=url, stored object on ?format=pdf, and signed shareUrl
		svcEnabled := invoices.NewService(repo)
		svcEnabled.SetObjectStore(store, 15*time.Minute)
		hEnabled := invoices.NewHandler(svcEnabled)
		rEnabled := chi.NewRouter()
		rEnabled.Mount("/invoices", hEnabled.Routes())

		reqURL := withTenantCtx(httptest.NewRequest(http.MethodGet, "/invoices/"+invoiceID+"/pdf?format=url", nil))
		recURL := httptest.NewRecorder()
		rEnabled.ServeHTTP(recURL, reqURL)
		if recURL.Code != http.StatusOK {
			t.Fatalf("format=url status = %d, want 200; body=%s", recURL.Code, recURL.Body.String())
		}
		var urlResp struct {
			Data invoices.PDFURLResult `json:"data"`
		}
		if err := json.Unmarshal(recURL.Body.Bytes(), &urlResp); err != nil {
			t.Fatalf("decode urlResp: %v", err)
		}
		if !strings.HasPrefix(urlResp.Data.URL, "https://storage.example.test/signed/") || urlResp.Data.FileID != fileID {
			t.Fatalf("unexpected urlResp: %+v", urlResp.Data)
		}

		reqBin := withTenantCtx(httptest.NewRequest(http.MethodGet, "/invoices/"+invoiceID+"/pdf", nil))
		recBin := httptest.NewRecorder()
		rEnabled.ServeHTTP(recBin, reqBin)
		if recBin.Code != http.StatusOK || recBin.Body.String() != "%PDF-1.4\nstored" {
			t.Fatalf("binary download got code=%d body=%q", recBin.Code, recBin.Body.String())
		}

		reqShare := withTenantCtx(httptest.NewRequest(http.MethodPost, "/invoices/"+invoiceID+"/share", strings.NewReader(`{"channel":"link"}`)))
		recShare := httptest.NewRecorder()
		rEnabled.ServeHTTP(recShare, reqShare)
		if recShare.Code != http.StatusOK {
			t.Fatalf("share status = %d: %s", recShare.Code, recShare.Body.String())
		}
		var shareResp struct {
			Data invoices.ShareInvoiceResult `json:"data"`
		}
		_ = json.Unmarshal(recShare.Body.Bytes(), &shareResp)
		if !strings.HasPrefix(shareResp.Data.ShareURL, "https://storage.example.test/signed/") {
			t.Fatalf("expected signed shareUrl, got %q", shareResp.Data.ShareURL)
		}
	})

	t.Run("VoidInvoice requires owner role and rejects staff and admin", func(t *testing.T) {
		t.Parallel()
		voidCalled := false
		repo := &stubInvoiceRepo{
			voidFn: func(_ context.Context, businessID, id, _ string, _ invoices.TransitionInvoiceInput, _ invoices.RequestMeta) (*invoices.Invoice, error) {
				voidCalled = true
				return &invoices.Invoice{ID: id, BusinessID: businessID, Status: invoices.StatusCancelled, Items: []invoices.InvoiceItem{}, Version: 2}, nil
			},
		}
		h := invoices.NewHandler(invoices.NewService(repo))
		r := chi.NewRouter()
		r.Mount("/invoices", h.Routes())

		for _, role := range []string{"staff", "admin"} {
			req := httptest.NewRequest(http.MethodPost, "/invoices/"+invoiceID+"/void", strings.NewReader(`{"reason":"Test"}`))
			ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: userID, Email: role + "@example.com"})
			ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: role})
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req.WithContext(ctx))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("role %s void status = %d, want 403; body=%s", role, rec.Code, rec.Body.String())
			}
		}
		if voidCalled {
			t.Fatal("expected service VoidInvoice not to be called for non-owner role")
		}

		reqOwner := withTenantCtx(httptest.NewRequest(http.MethodPost, "/invoices/"+invoiceID+"/void", strings.NewReader(`{"reason":"Approved void"}`)))
		recOwner := httptest.NewRecorder()
		r.ServeHTTP(recOwner, reqOwner)
		if recOwner.Code != http.StatusOK || !voidCalled {
			t.Fatalf("owner void status = %d voidCalled=%v; body=%s", recOwner.Code, voidCalled, recOwner.Body.String())
		}
	})
}

type stubInvoiceFileRepo struct {
	stubInvoiceRepo
	ensureFn func(ctx context.Context, businessID, invoiceID string) (string, error)
	keyFn    func(ctx context.Context, businessID, fileID string) (string, error)
}

func (s *stubInvoiceFileRepo) EnsureInvoicePDFFile(ctx context.Context, businessID, invoiceID string) (string, error) {
	return s.ensureFn(ctx, businessID, invoiceID)
}

func (s *stubInvoiceFileRepo) GetInvoiceFileObjectKey(ctx context.Context, businessID, fileID string) (string, error) {
	return s.keyFn(ctx, businessID, fileID)
}

type stubObjectStore struct {
	enabled bool
	objects map[string][]byte
}

func (s *stubObjectStore) Enabled() bool { return s.enabled }

func (s *stubObjectStore) PutObject(_ context.Context, key, _ string, data []byte) error {
	s.objects[key] = data
	return nil
}

func (s *stubObjectStore) GetObject(_ context.Context, key string) ([]byte, error) {
	v, ok := s.objects[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return v, nil
}

func (s *stubObjectStore) PresignGetURL(key string, ttl time.Duration, _ string) (string, time.Time, error) {
	return "https://storage.example.test/signed/" + key, time.Now().UTC().Add(ttl), nil
}
