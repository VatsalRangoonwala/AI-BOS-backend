package businesses_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/businesses"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/httpserver"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type stubStore struct {
	checkVerifiedFn func(ctx context.Context, userID string) error
	createFn        func(ctx context.Context, biz *businesses.Business, userID string) error
	getFn           func(ctx context.Context, businessID, callerUserID string) (*businesses.Business, string, error)
	updateFn        func(ctx context.Context, businessID, callerUserID string, input businesses.UpdateBusinessInput) (*businesses.Business, error)
	listBizFn       func(ctx context.Context, userID string) ([]businesses.UserBusinessSummary, error)
	listInvFn       func(ctx context.Context, userID string) ([]businesses.PendingInvitation, error)
	acceptInvFn     func(ctx context.Context, userID, invitationID string, idempotencyKey *string, meta businesses.RequestMeta) (*businesses.MemberDetail, error)
	listMembersFn   func(ctx context.Context, businessID, callerUserID string) ([]businesses.MemberDetail, error)
	inviteFn        func(ctx context.Context, businessID, callerUserID, email, role string) (*businesses.MemberDetail, error)
	updateMemFn     func(ctx context.Context, businessID, callerUserID, memberID string, role, status *string) (*businesses.MemberDetail, error)
	removeMemFn     func(ctx context.Context, businessID, callerUserID, memberID string) error
}

func (s *stubStore) CheckUserEmailVerified(ctx context.Context, userID string) error {
	if s.checkVerifiedFn != nil {
		return s.checkVerifiedFn(ctx, userID)
	}
	return nil
}

func (s *stubStore) CreateBusinessWithMember(ctx context.Context, biz *businesses.Business, userID string) error {
	if s.createFn != nil {
		return s.createFn(ctx, biz, userID)
	}
	biz.ID = uuid.NewString()
	return nil
}

func (s *stubStore) GetBusinessByID(ctx context.Context, businessID, callerUserID string) (*businesses.Business, string, error) {
	if s.getFn != nil {
		return s.getFn(ctx, businessID, callerUserID)
	}
	return &businesses.Business{ID: businessID, Name: "Test Biz"}, "owner", nil
}

func (s *stubStore) UpdateBusiness(ctx context.Context, businessID, callerUserID string, input businesses.UpdateBusinessInput) (*businesses.Business, error) {
	if s.updateFn != nil {
		return s.updateFn(ctx, businessID, callerUserID, input)
	}
	name := "Updated"
	if input.Name != nil {
		name = *input.Name
	}
	return &businesses.Business{ID: businessID, Name: name}, nil
}

func (s *stubStore) ListBusinessesForUser(ctx context.Context, userID string) ([]businesses.UserBusinessSummary, error) {
	if s.listBizFn != nil {
		return s.listBizFn(ctx, userID)
	}
	return nil, nil
}

func (s *stubStore) ListPendingInvitationsForUser(ctx context.Context, userID string) ([]businesses.PendingInvitation, error) {
	if s.listInvFn != nil {
		return s.listInvFn(ctx, userID)
	}
	return nil, nil
}

func (s *stubStore) AcceptInvitation(ctx context.Context, userID, invitationID string, idempotencyKey *string, meta businesses.RequestMeta) (*businesses.MemberDetail, error) {
	if s.acceptInvFn != nil {
		return s.acceptInvFn(ctx, userID, invitationID, idempotencyKey, meta)
	}
	return &businesses.MemberDetail{
		ID:         invitationID,
		BusinessID: uuid.NewString(),
		UserID:     userID,
		Role:       "staff",
		Status:     "active",
	}, nil
}

func (s *stubStore) ListMembers(ctx context.Context, businessID, callerUserID string) ([]businesses.MemberDetail, error) {
	if s.listMembersFn != nil {
		return s.listMembersFn(ctx, businessID, callerUserID)
	}
	return nil, nil
}

func (s *stubStore) InviteMember(ctx context.Context, businessID, callerUserID, email, role string) (*businesses.MemberDetail, error) {
	if s.inviteFn != nil {
		return s.inviteFn(ctx, businessID, callerUserID, email, role)
	}
	return &businesses.MemberDetail{
		ID:         "mem-1",
		BusinessID: businessID,
		Role:       role,
		Status:     "invited",
		User:       businesses.UserSummary{ID: "u-2", Email: email, FullName: "Invited"},
	}, nil
}

func (s *stubStore) UpdateMember(ctx context.Context, businessID, callerUserID, memberID string, role, status *string) (*businesses.MemberDetail, error) {
	if s.updateMemFn != nil {
		return s.updateMemFn(ctx, businessID, callerUserID, memberID, role, status)
	}
	r := "staff"
	if role != nil {
		r = *role
	}
	st := "active"
	if status != nil {
		st = *status
	}
	return &businesses.MemberDetail{ID: memberID, BusinessID: businessID, Role: r, Status: st}, nil
}

func (s *stubStore) RemoveMember(ctx context.Context, businessID, callerUserID, memberID string) error {
	if s.removeMemFn != nil {
		return s.removeMemFn(ctx, businessID, callerUserID, memberID)
	}
	return nil
}

type stubAuditLogger struct {
	entries []audit.Entry
}

func (l *stubAuditLogger) Log(_ context.Context, entry audit.Entry) error {
	l.entries = append(l.entries, entry)
	return nil
}

type stubEntitlements struct {
	err error
}

func (e stubEntitlements) CheckTeamInviteAllowed(_ context.Context, _ string) error {
	return e.err
}

type codedErr struct {
	status int
	code   string
	msg    string
}

func (e codedErr) Error() string       { return e.msg }
func (e codedErr) HTTPStatusCode() int { return e.status }
func (e codedErr) ErrorCode() string   { return e.code }
func (e codedErr) ErrorDetails() any   { return nil }

type stubInvalidator struct {
	calls []string
}

func (i *stubInvalidator) InvalidateBusiness(_ context.Context, businessID string) {
	i.calls = append(i.calls, businessID)
}

func TestBusinessService(t *testing.T) {
	t.Parallel()

	t.Run("CreateBusiness validates name and audits creation", func(t *testing.T) {
		t.Parallel()
		aud := &stubAuditLogger{}
		svc := businesses.NewService(&stubStore{}, aud)

		if _, err := svc.CreateBusiness(context.Background(), "u-1", businesses.CreateBusinessInput{Name: "   "}, businesses.RequestMeta{}); err == nil {
			t.Fatal("expected error for blank business name")
		}

		biz, err := svc.CreateBusiness(context.Background(), "u-1", businesses.CreateBusinessInput{Name: "  Acme Retail  "}, businesses.RequestMeta{RequestID: "req-1"})
		if err != nil {
			t.Fatalf("CreateBusiness error: %v", err)
		}
		if biz.Name != "Acme Retail" || len(aud.entries) != 1 || aud.entries[0].Action != "business.created" {
			t.Fatalf("unexpected biz=%+v audit=%+v", biz, aud.entries)
		}
	})

	t.Run("InviteMember enforces role, entitlements, and audit logging", func(t *testing.T) {
		t.Parallel()
		called := false
		store := &stubStore{
			inviteFn: func(_ context.Context, businessID, _, email, role string) (*businesses.MemberDetail, error) {
				called = true
				return &businesses.MemberDetail{ID: "mem-99", BusinessID: businessID, Role: role, Status: "invited", User: businesses.UserSummary{Email: email}}, nil
			},
		}
		aud := &stubAuditLogger{}

		svc := businesses.NewService(store, aud, stubEntitlements{err: codedErr{status: 403, code: "plan_limit_exceeded", msg: "seat limit reached"}})
		if _, err := svc.InviteMember(context.Background(), "b-1", "u-1", "", "staff", businesses.RequestMeta{}); err == nil {
			t.Fatal("expected error for empty email")
		}
		if _, err := svc.InviteMember(context.Background(), "b-1", "u-1", "a@example.com", "superadmin", businesses.RequestMeta{}); err == nil {
			t.Fatal("expected error for invalid role")
		}
		if _, err := svc.InviteMember(context.Background(), "b-1", "u-1", "a@example.com", "staff", businesses.RequestMeta{}); err == nil || called {
			t.Fatalf("expected entitlement failure without calling store; called=%v err=%v", called, err)
		}

		svcAllowed := businesses.NewService(store, aud, stubEntitlements{})
		mem, err := svcAllowed.InviteMember(context.Background(), "b-1", "u-1", "  Staff@Example.com ", "staff", businesses.RequestMeta{RequestID: "req-2"})
		if err != nil {
			t.Fatalf("InviteMember error: %v", err)
		}
		if mem.User.Email != "staff@example.com" || len(aud.entries) != 1 || aud.entries[0].Action != "member.invited" {
			t.Fatalf("unexpected member=%+v audit=%+v", mem, aud.entries)
		}
	})

	t.Run("UpdateMember and RemoveMember emit audit logs", func(t *testing.T) {
		t.Parallel()
		aud := &stubAuditLogger{}
		svc := businesses.NewService(&stubStore{}, aud)
		role := "admin"
		status := "active"
		if _, err := svc.UpdateMember(context.Background(), "b-1", "u-1", "mem-1", &role, &status, businesses.RequestMeta{}); err != nil {
			t.Fatalf("UpdateMember error: %v", err)
		}
		if err := svc.RemoveMember(context.Background(), "b-1", "u-1", "mem-1", businesses.RequestMeta{}); err != nil {
			t.Fatalf("RemoveMember error: %v", err)
		}
		if len(aud.entries) != 2 || aud.entries[0].Action != "member.updated" || aud.entries[1].Action != "member.removed" {
			t.Fatalf("unexpected audit entries: %+v", aud.entries)
		}
	})

	t.Run("ListUserInvitations and AcceptInvitation validate UUID and idempotency key", func(t *testing.T) {
		t.Parallel()
		invID := uuid.NewString()
		var gotKey *string
		store := &stubStore{
			listInvFn: func(_ context.Context, userID string) ([]businesses.PendingInvitation, error) {
				return []businesses.PendingInvitation{{
					ID:           invID,
					BusinessID:   "b-1",
					BusinessName: "Acme",
					Role:         "staff",
					Status:       "invited",
				}}, nil
			},
			acceptInvFn: func(_ context.Context, userID, invitationID string, idempotencyKey *string, _ businesses.RequestMeta) (*businesses.MemberDetail, error) {
				gotKey = idempotencyKey
				return &businesses.MemberDetail{ID: invitationID, BusinessID: "b-1", UserID: userID, Role: "staff", Status: "active"}, nil
			},
		}
		svc := businesses.NewService(store, &stubAuditLogger{})

		invs, err := svc.ListUserInvitations(context.Background(), "u-2")
		if err != nil || len(invs) != 1 || invs[0].ID != invID {
			t.Fatalf("ListUserInvitations = %+v, err=%v", invs, err)
		}

		if _, err := svc.AcceptInvitation(context.Background(), "u-2", "not-a-uuid", nil, businesses.RequestMeta{}); !errors.Is(err, businesses.ErrInvitationNotFound) {
			t.Fatalf("expected ErrInvitationNotFound for bad UUID, got %v", err)
		}

		tooLong := strings.Repeat("k", 129)
		if _, err := svc.AcceptInvitation(context.Background(), "u-2", invID, &tooLong, businesses.RequestMeta{}); !errors.Is(err, businesses.ErrInvalidIdempotencyKey) {
			t.Fatalf("expected ErrInvalidIdempotencyKey, got %v", err)
		}

		paddedKey := "  accept-key-1  "
		accepted, err := svc.AcceptInvitation(context.Background(), "u-2", " "+invID+" ", &paddedKey, businesses.RequestMeta{RequestID: "req-acc"})
		if err != nil || accepted.Status != "active" || gotKey == nil || *gotKey != "accept-key-1" {
			t.Fatalf("AcceptInvitation = %+v, gotKey=%v, err=%v", accepted, gotKey, err)
		}
	})
}

func TestBusinessHandlerAndTenantIsolation(t *testing.T) {
	t.Parallel()

	jwtSecret := []byte("businesses-test-secret-key-at-least-32b")
	ownerToken, err := security.GenerateAccessToken("user-owner", "owner@example.com", jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("generate owner token: %v", err)
	}
	staffToken, err := security.GenerateAccessToken("user-staff", "staff@example.com", jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("generate staff token: %v", err)
	}
	outsiderToken, err := security.GenerateAccessToken("user-outsider", "outsider@example.com", jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("generate outsider token: %v", err)
	}

	bizID := uuid.NewString()
	store := &stubStore{
		getFn: func(_ context.Context, businessID, callerUserID string) (*businesses.Business, string, error) {
			if businessID != bizID {
				return nil, "", businesses.ErrBusinessNotFound
			}
			switch callerUserID {
			case "user-owner":
				return &businesses.Business{ID: bizID, Name: "Owner Biz"}, "owner", nil
			case "user-staff":
				return &businesses.Business{ID: bizID, Name: "Owner Biz"}, "staff", nil
			default:
				return nil, "", businesses.ErrBusinessNotFound
			}
		},
	}
	inv := &stubInvalidator{}
	subRouter := chi.NewRouter()
	subRouter.Post("/mutate", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	subRouter.Get("/read", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	svc := businesses.NewService(store, &stubAuditLogger{}, stubEntitlements{err: codedErr{status: 403, code: "plan_limit_exceeded", msg: "seat limit reached"}})
	h := businesses.NewHandler(svc, businesses.SubRouters{
		Customers:            subRouter,
		AnalyticsInvalidator: inv,
	})
	router := chi.NewRouter()
	router.Mount("/businesses", h.Routes(jwtSecret))

	t.Run("Rejects unauthenticated and non-member requests", func(t *testing.T) {
		reqUnauth := httptest.NewRequest(http.MethodGet, "/businesses/"+bizID, nil)
		recUnauth := httptest.NewRecorder()
		router.ServeHTTP(recUnauth, reqUnauth)
		if recUnauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauth status = %d, want 401", recUnauth.Code)
		}

		reqOutsider := httptest.NewRequest(http.MethodGet, "/businesses/"+bizID, nil)
		reqOutsider.Header.Set("Authorization", "Bearer "+outsiderToken)
		recOutsider := httptest.NewRecorder()
		router.ServeHTTP(recOutsider, reqOutsider)
		if recOutsider.Code != http.StatusForbidden {
			t.Fatalf("outsider status = %d, want 403", recOutsider.Code)
		}
	})

	t.Run("Enforces owner role on settings and member administration", func(t *testing.T) {
		reqStaffPatch := httptest.NewRequest(http.MethodPatch, "/businesses/"+bizID, strings.NewReader(`{"name":"Hijack"}`))
		reqStaffPatch.Header.Set("Authorization", "Bearer "+staffToken)
		recStaffPatch := httptest.NewRecorder()
		router.ServeHTTP(recStaffPatch, reqStaffPatch)
		if recStaffPatch.Code != http.StatusForbidden {
			t.Fatalf("staff patch status = %d, want 403", recStaffPatch.Code)
		}

		reqOwnerInvite := httptest.NewRequest(http.MethodPost, "/businesses/"+bizID+"/invitations", strings.NewReader(`{"email":"new@example.com","role":"staff"}`))
		reqOwnerInvite.Header.Set("Authorization", "Bearer "+ownerToken)
		recOwnerInvite := httptest.NewRecorder()
		router.ServeHTTP(recOwnerInvite, reqOwnerInvite)
		if recOwnerInvite.Code != http.StatusForbidden {
			t.Fatalf("entitlement coded err status = %d, want 403", recOwnerInvite.Code)
		}
	})

	t.Run("Enforces CSRF for cookie-authenticated mutations", func(t *testing.T) {
		csrf := "csrf-double-submit-token-123456"

		reqNoCSRF := httptest.NewRequest(http.MethodPost, "/businesses", bytes.NewReader([]byte(`{"name":"Cookie Biz"}`)))
		reqNoCSRF.AddCookie(&http.Cookie{Name: httpserver.AccessCookieName, Value: ownerToken})
		recNoCSRF := httptest.NewRecorder()
		router.ServeHTTP(recNoCSRF, reqNoCSRF)
		if recNoCSRF.Code != http.StatusForbidden {
			t.Fatalf("cookie mutation without CSRF status = %d, want 403; body=%s", recNoCSRF.Code, recNoCSRF.Body.String())
		}
		var errPayload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(recNoCSRF.Body.Bytes(), &errPayload)
		if errPayload.Error.Code != "csrf_invalid" {
			t.Fatalf("error.code = %q, want csrf_invalid", errPayload.Error.Code)
		}

		reqWithCSRF := httptest.NewRequest(http.MethodPost, "/businesses", bytes.NewReader([]byte(`{"name":"Cookie Biz"}`)))
		reqWithCSRF.AddCookie(&http.Cookie{Name: httpserver.AccessCookieName, Value: ownerToken})
		reqWithCSRF.AddCookie(&http.Cookie{Name: httpserver.CSRFCookieName, Value: csrf})
		reqWithCSRF.Header.Set(httpserver.CSRFHeaderName, csrf)
		recWithCSRF := httptest.NewRecorder()
		router.ServeHTTP(recWithCSRF, reqWithCSRF)
		if recWithCSRF.Code != http.StatusCreated {
			t.Fatalf("cookie mutation with valid CSRF status = %d, want 201; body=%s", recWithCSRF.Code, recWithCSRF.Body.String())
		}
	})

	t.Run("Invalidates analytics only on successful sub-router mutations", func(t *testing.T) {
		inv.calls = nil

		reqRead := httptest.NewRequest(http.MethodGet, "/businesses/"+bizID+"/customers/read", nil)
		reqRead.Header.Set("Authorization", "Bearer "+ownerToken)
		recRead := httptest.NewRecorder()
		router.ServeHTTP(recRead, reqRead)
		if recRead.Code != http.StatusOK || len(inv.calls) != 0 {
			t.Fatalf("read code=%d invCalls=%v", recRead.Code, inv.calls)
		}

		reqMut := httptest.NewRequest(http.MethodPost, "/businesses/"+bizID+"/customers/mutate", nil)
		reqMut.Header.Set("Authorization", "Bearer "+ownerToken)
		recMut := httptest.NewRecorder()
		router.ServeHTTP(recMut, reqMut)
		if recMut.Code != http.StatusCreated || len(inv.calls) != 1 || inv.calls[0] != bizID {
			t.Fatalf("mutate code=%d invCalls=%v", recMut.Code, inv.calls)
		}
	})

	t.Run("RemoveMember maps ErrCannotRemoveOwner to 400", func(t *testing.T) {
		ownerProtectedStore := &stubStore{
			getFn: store.getFn,
			removeMemFn: func(_ context.Context, _, _, _ string) error {
				return businesses.ErrCannotRemoveOwner
			},
		}
		hProtected := businesses.NewHandler(businesses.NewService(ownerProtectedStore, nil))
		rProtected := chi.NewRouter()
		rProtected.Mount("/businesses", hProtected.Routes(jwtSecret))

		req := httptest.NewRequest(http.MethodDelete, "/businesses/"+bizID+"/members/owner-mem", nil)
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		rec := httptest.NewRecorder()
		rProtected.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("remove owner status = %d, want 400", rec.Code)
		}
	})

	t.Run("Rejects unverified user on list, create, and tenant routes with 403 email_not_verified", func(t *testing.T) {
		unverifiedToken, err := security.GenerateAccessToken("user-unverified", "unverified@example.com", jwtSecret, 15*time.Minute)
		if err != nil {
			t.Fatalf("generate unverified token: %v", err)
		}
		unverifiedStore := &stubStore{
			checkVerifiedFn: func(_ context.Context, uid string) error {
				if uid == "user-unverified" {
					return businesses.ErrEmailNotVerified
				}
				return nil
			},
			getFn: func(_ context.Context, _ string, callerUserID string) (*businesses.Business, string, error) {
				if callerUserID == "user-unverified" {
					return nil, "", businesses.ErrEmailNotVerified
				}
				return &businesses.Business{ID: bizID, Name: "Owner Biz"}, "owner", nil
			},
		}
		hUnv := businesses.NewHandler(businesses.NewService(unverifiedStore, nil))
		rUnv := chi.NewRouter()
		rUnv.Mount("/businesses", hUnv.Routes(jwtSecret))

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/businesses", ""},
			{http.MethodPost, "/businesses", `{"name":"Blocked Biz"}`},
			{http.MethodGet, "/businesses/" + bizID, ""},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+unverifiedToken)
			rec := httptest.NewRecorder()
			rUnv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s status = %d, want 403; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			var errEnv struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &errEnv)
			if errEnv.Error.Code != "email_not_verified" {
				t.Fatalf("%s %s error.code = %q, want email_not_verified", tc.method, tc.path, errEnv.Error.Code)
			}
		}
	})

	_ = errors.New
}
