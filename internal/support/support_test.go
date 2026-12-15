package support

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
)

type stubStore struct {
	tickets        []SupportTicket
	createdTicket  *SupportTicket
	createdContact *ContactInquiryResult
	lastBusinessID string
	lastTicketNum  string
	lastTicketIn   CreateSupportTicketInput
	lastRefCode    string
	lastContactIn  ContactInquiryInput
	lastIP         string
}

func (s *stubStore) ListTickets(_ context.Context, businessID string) ([]SupportTicket, error) {
	s.lastBusinessID = businessID
	out := make([]SupportTicket, 0, len(s.tickets))
	for _, t := range s.tickets {
		if t.BusinessID == businessID {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *stubStore) CreateTicket(_ context.Context, businessID, _ string, ticketNumber string, input CreateSupportTicketInput, _ RequestMeta) (*SupportTicket, error) {
	s.lastBusinessID = businessID
	s.lastTicketNum = ticketNumber
	s.lastTicketIn = input
	now := time.Now().UTC()
	ticket := &SupportTicket{
		ID:             "11111111-1111-1111-1111-111111111111",
		BusinessID:     businessID,
		TicketNumber:   ticketNumber,
		Subject:        input.Subject,
		Category:       input.Category,
		Priority:       input.Priority,
		ReplyEmail:     input.Email,
		Reference:      input.Reference,
		Description:    input.Description,
		AttachmentName: input.AttachmentName,
		Status:         "open",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.createdTicket = ticket
	s.tickets = append(s.tickets, *ticket)
	return ticket, nil
}

func (s *stubStore) CreateContactInquiry(_ context.Context, referenceCode string, input ContactInquiryInput, ipAddress string) (*ContactInquiryResult, error) {
	s.lastRefCode = referenceCode
	s.lastContactIn = input
	s.lastIP = ipAddress
	result := &ContactInquiryResult{
		ID:            "22222222-2222-2222-2222-222222222222",
		ReferenceCode: referenceCode,
		CreatedAt:     time.Now().UTC(),
	}
	s.createdContact = result
	return result, nil
}

func TestSupportTicketHandlerValidationAndTenantScope(t *testing.T) {
	store := &stubStore{}
	svc := NewService(store)
	h := NewHandler(svc, nil)
	router := h.TicketRoutes()

	t.Run("rejects missing tenant context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", rec.Code)
		}
	})

	t.Run("rejects invalid ticket payload with 422", func(t *testing.T) {
		body := `{"subject":"bad","category":"unknown","priority":"low","email":"not-an-email","description":"too short"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx := authctx.WithTenant(req.Context(), authctx.TenantContext{BusinessID: "biz-1", Role: "owner"})
		ctx = authctx.WithAuth(ctx, authctx.AuthUser{ID: "usr-1", Email: "owner@example.com"})
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req.WithContext(ctx))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", rec.Code, rec.Body.String())
		}

		var payload struct {
			Error struct {
				Code        string            `json:"code"`
				FieldErrors map[string]string `json:"fieldErrors"`
			} `json:"error"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		if payload.Error.Code != "validation_failed" {
			t.Fatalf("expected validation_failed, got %q", payload.Error.Code)
		}
		for _, field := range []string{"subject", "category", "priority", "email", "description"} {
			if payload.Error.FieldErrors[field] == "" {
				t.Fatalf("expected field error for %q", field)
			}
		}
	})

	t.Run("creates and lists ticket scoped to active business", func(t *testing.T) {
		body := `{"subject":"GST export mismatch","category":"invoices","priority":"urgent","email":"ops@acme.test","reference":"  INV-1042  ","description":"Invoice PDF export shows rounded tax mismatch on inter-state GST items.","attachmentName":"  " }`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx := authctx.WithTenant(req.Context(), authctx.TenantContext{BusinessID: "biz-1", Role: "owner"})
		ctx = authctx.WithAuth(ctx, authctx.AuthUser{ID: "usr-1", Email: "ops@acme.test"})
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req.WithContext(ctx))
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%s)", rec.Code, rec.Body.String())
		}
		if !strings.HasPrefix(store.lastTicketNum, "SUP-") {
			t.Fatalf("expected SUP- ticket number, got %q", store.lastTicketNum)
		}
		if store.lastTicketIn.Reference == nil || *store.lastTicketIn.Reference != "INV-1042" {
			t.Fatalf("expected trimmed reference INV-1042, got %#v", store.lastTicketIn.Reference)
		}
		if store.lastTicketIn.AttachmentName != nil {
			t.Fatalf("expected whitespace attachmentName normalized to nil, got %v", *store.lastTicketIn.AttachmentName)
		}

		// Tenant 2 should see zero tickets from tenant 1.
		listReq := httptest.NewRequest(http.MethodGet, "/", nil)
		ctxOther := authctx.WithTenant(listReq.Context(), authctx.TenantContext{BusinessID: "biz-2", Role: "owner"})
		listRec := httptest.NewRecorder()
		router.ServeHTTP(listRec, listReq.WithContext(ctxOther))
		if listRec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", listRec.Code)
		}
		var listResp struct {
			Data struct {
				Tickets []SupportTicket `json:"tickets"`
			} `json:"data"`
		}
		if err := json.NewDecoder(listRec.Body).Decode(&listResp); err != nil {
			t.Fatalf("decode list response: %v", err)
		}
		if len(listResp.Data.Tickets) != 0 {
			t.Fatalf("expected 0 tickets for other tenant, got %d", len(listResp.Data.Tickets))
		}
	})
}

type stubRateLimiter struct {
	counts map[string]int64
}

func (l *stubRateLimiter) Allow(_ context.Context, key string, maxAttempts int64, _ time.Duration) (bool, error) {
	if l.counts == nil {
		l.counts = make(map[string]int64)
	}
	l.counts[key]++
	return l.counts[key] <= maxAttempts, nil
}

func TestContactInquiryHandlerAndRateLimit(t *testing.T) {
	store := &stubStore{}
	svc := NewService(store)
	h := NewHandler(svc, &stubRateLimiter{})
	router := h.ContactRoutes()

	validBody := []byte(`{"name":"Asha Patel","email":"asha@pateltraders.in","businessName":"Patel Traders","subject":"Enterprise rollout","message":"We operate three distribution depots and want onboarding guidance."}`)

	for i := int64(0); i < contactRateLimitMaxAttempts; i++ {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(validBody))
		req.RemoteAddr = "203.0.113.10:54321"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("attempt %d: expected 201, got %d (%s)", i+1, rec.Code, rec.Body.String())
		}
		if store.lastIP != "203.0.113.10" {
			t.Fatalf("expected IP without port, got %q", store.lastIP)
		}
		if !strings.HasPrefix(store.lastRefCode, "AIB-") {
			t.Fatalf("expected AIB- reference code, got %q", store.lastRefCode)
		}
	}

	// Next request from same IP hits rate limit.
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(validBody))
	req.RemoteAddr = "203.0.113.10:54322"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th attempt, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Different IP with unknown JSON field fails with 400.
	badReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Asha","extra":"nope"}`))
	badReq.RemoteAddr = "203.0.113.11:1234"
	badRec := httptest.NewRecorder()
	router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d", badRec.Code)
	}
}
