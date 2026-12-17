package notifications

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/go-chi/chi/v5"
)

type stubStore struct {
	prefs         *NotificationPreferences
	notifications []Notification
	dedupSeen     map[string]bool
	deliveries    []RecordDeliveryInput
	sentKeys      map[string]bool
	shareCtx      *ShareInvoiceContext
	remCtx        *ReminderDispatchContext
	remStatuses   map[string]string
	invDelivery   string
}

func newStubStore(bizID string) *stubStore {
	return &stubStore{
		prefs:       DefaultPreferences(bizID, time.Now().UTC()),
		dedupSeen:   map[string]bool{},
		sentKeys:    map[string]bool{},
		remStatuses: map[string]string{},
	}
}

func (s *stubStore) CreateNotification(_ context.Context, businessID string, in CreateNotificationInput) (*Notification, bool, error) {
	if in.DedupKey != nil {
		if s.dedupSeen[*in.DedupKey] {
			return nil, false, nil
		}
		s.dedupSeen[*in.DedupKey] = true
	}
	n := Notification{
		ID:          "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		BusinessID:  businessID,
		Type:        in.Type,
		Category:    in.Category,
		Title:       in.Title,
		Description: in.Description,
		Href:        in.Href,
		EntityType:  in.EntityType,
		EntityID:    in.EntityID,
		CreatedAt:   time.Now().UTC(),
	}
	s.notifications = append(s.notifications, n)
	return &n, true, nil
}

func (s *stubStore) ListNotifications(context.Context, string, ListNotificationsQuery) ([]Notification, int, string, error) {
	return s.notifications, len(s.notifications), "", nil
}

func (s *stubStore) UpdateNotificationReadState(context.Context, string, string, string, bool, RequestMeta) (*Notification, error) {
	return nil, ErrNotificationNotFound
}

func (s *stubStore) MarkAllNotificationsRead(context.Context, string, string, *NotificationCategory, RequestMeta) (int, error) {
	return 0, nil
}

func (s *stubStore) DeleteNotification(context.Context, string, string, string, RequestMeta) error {
	return ErrNotificationNotFound
}

func (s *stubStore) GetPreferences(context.Context, string) (*NotificationPreferences, error) {
	return s.prefs, nil
}

func (s *stubStore) UpdatePreferences(_ context.Context, _ string, _ string, in UpdatePreferencesInput, _ RequestMeta) (*NotificationPreferences, error) {
	if in.EmailEnabled != nil {
		s.prefs.EmailEnabled = *in.EmailEnabled
	}
	if in.SMSEnabled != nil {
		s.prefs.SMSEnabled = *in.SMSEnabled
	}
	if in.WhatsAppEnabled != nil {
		s.prefs.WhatsAppEnabled = *in.WhatsAppEnabled
	}
	if in.SMSPhoneProvided {
		s.prefs.SMSPhone = in.SMSPhone
	}
	if in.WhatsAppOptedIn != nil {
		s.prefs.WhatsAppOptedIn = *in.WhatsAppOptedIn
	}
	return s.prefs, nil
}

func (s *stubStore) ListDeliveries(context.Context, string, ListDeliveriesQuery) ([]NotificationDelivery, string, error) {
	return []NotificationDelivery{}, "", nil
}

func (s *stubStore) ListOutboxEvents(context.Context, string, ListOutboxQuery) ([]OutboxEventSummary, string, error) {
	return []OutboxEventSummary{}, "", nil
}

func (s *stubStore) ReplayOutboxEvent(context.Context, string, string, string, RequestMeta) (*OutboxEventSummary, error) {
	return nil, ErrOutboxEventNotFound
}

func (s *stubStore) CheckDeliverySent(_ context.Context, _ string, key string) (bool, error) {
	return s.sentKeys[key], nil
}

func (s *stubStore) UpsertDeliveryLog(_ context.Context, in RecordDeliveryInput) error {
	s.deliveries = append(s.deliveries, in)
	if in.Status == DeliverySent || in.Status == DeliverySuppressed {
		s.sentKeys[in.IdempotencyKey] = true
	}
	return nil
}

func (s *stubStore) GetBusinessOwnerInfo(context.Context, string) (BusinessOwnerInfo, error) {
	email := "owner@example.com"
	return BusinessOwnerInfo{BusinessName: "Demo Shop", OwnerEmail: &email}, nil
}

func (s *stubStore) GetCustomerContact(context.Context, string, string) (CustomerContact, error) {
	email := "cust@example.com"
	return CustomerContact{Name: "Rahul", Email: &email}, nil
}

func (s *stubStore) GetInvoiceShareContext(context.Context, string, string) (*ShareInvoiceContext, error) {
	return s.shareCtx, nil
}

func (s *stubStore) UpdateInvoiceDeliveryStatus(_ context.Context, _, _, status string) error {
	s.invDelivery = status
	return nil
}

func (s *stubStore) LoadReminderDispatchContext(context.Context, string, string) (*ReminderDispatchContext, error) {
	return s.remCtx, nil
}

func (s *stubStore) UpdateReminderStatus(_ context.Context, _, reminderID, status string, _ *int64, _ *time.Time) error {
	s.remStatuses[reminderID] = status
	return nil
}

type fakeEmailSender struct {
	calls int
	err   error
}

func (f *fakeEmailSender) SendEmail(context.Context, EmailMessage) (SendResult, error) {
	f.calls++
	if f.err != nil {
		return SendResult{}, f.err
	}
	return SendResult{Provider: "fake_resend", ProviderMessageID: "msg_123"}, nil
}

type fakeWhatsAppSender struct {
	calls int
	err   error
}

func (f *fakeWhatsAppSender) SendWhatsApp(context.Context, WhatsAppMessage) (SendResult, error) {
	f.calls++
	if f.err != nil {
		return SendResult{}, f.err
	}
	return SendResult{Provider: "fake_wa", ProviderMessageID: "wamid_123"}, nil
}

type fakeSMSSender struct {
	calls int
	err   error
	last  SMSMessage
}

func (f *fakeSMSSender) SendSMS(_ context.Context, msg SMSMessage) (SendResult, error) {
	f.calls++
	f.last = msg
	if f.err != nil {
		return SendResult{}, f.err
	}
	return SendResult{Provider: "fake_sms", ProviderMessageID: "sms_123"}, nil
}

func TestMaskingAndProviderSenders(t *testing.T) {
	t.Parallel()

	if got := MaskDestination(ChannelEmail, "rahul@example.com"); got != "r****@example.com" {
		t.Fatalf("MaskDestination email = %q", got)
	}
	if got := MaskDestination(ChannelWhatsApp, "+919876543210"); got != "*********3210" {
		t.Fatalf("MaskDestination phone = %q", got)
	}
	if HashDestination("Rahul@Example.com") != HashDestination("  rahul@example.com ") {
		t.Fatal("HashDestination should normalize email case/whitespace")
	}

	var seenAuth, seenIdem string
	resendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenIdem = r.Header.Get("Idempotency-Key")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"re_123"}`))
	}))
	defer resendSrv.Close()

	resend := NewResendEmailSender(resendSrv.URL, "re_key", "AI-BOS <no-reply@example.com>", resendSrv.Client())
	res, err := resend.SendEmail(context.Background(), EmailMessage{
		To:             "cust@example.com",
		Subject:        "Invoice",
		TextBody:       "Attached",
		IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("Resend SendEmail error: %v", err)
	}
	if res.ProviderMessageID != "re_123" || seenAuth != "Bearer re_key" || seenIdem != "idem-1" {
		t.Fatalf("unexpected resend result/headers: res=%+v auth=%q idem=%q", res, seenAuth, seenIdem)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"statusCode":403,"name":"validation_error","message":"You can only send testing emails to your own email address (owner@gmail.com). Verify a domain at resend.com/domains."}`))
	}))
	defer errSrv.Close()
	badResend := NewResendEmailSender(errSrv.URL, "re_key", "from@example.com", errSrv.Client())
	_, err = badResend.SendEmail(context.Background(), EmailMessage{To: "bad", Subject: "x", TextBody: "y"})
	if !IsPermanentProviderError(err) {
		t.Fatalf("expected 403 from Resend to be permanent provider error, got %v", err)
	}
	if strings.Contains(err.Error(), "owner@gmail.com") || !strings.Contains(err.Error(), "o****@gmail.com") || !strings.Contains(err.Error(), "validation_error") {
		t.Fatalf("expected masked email and provider error details, got %q", err.Error())
	}

	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"name":"invalid_api_key","message":"API key is invalid"}`))
	}))
	defer unauthSrv.Close()
	_, err = NewResendEmailSender(unauthSrv.URL, "re_bad", "from@example.com", unauthSrv.Client()).SendEmail(context.Background(), EmailMessage{To: "user@example.com", Subject: "x", TextBody: "y"})
	if !IsPermanentProviderError(err) {
		t.Fatalf("expected 401 from Resend to be permanent provider error, got %v", err)
	}

	waSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/phone123/messages") {
			t.Fatalf("unexpected WA path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer waSrv.Close()
	wa := NewWhatsAppCloudSender(waSrv.URL, "phone123", "wa_tok", waSrv.Client())
	_, err = wa.SendWhatsApp(context.Background(), WhatsAppMessage{To: "+91 9876543210", BodyParams: []string{"Rahul"}})
	if err == nil || IsPermanentProviderError(err) {
		t.Fatalf("expected 429 from WhatsApp to be transient retryable error, got %v", err)
	}

	prodBundle := NewProviderBundle(config.NotificationConfig{HTTPTimeout: time.Second}, false)
	if _, err := prodBundle.Email.SendEmail(context.Background(), EmailMessage{To: "a@b.com"}); !IsPermanentProviderError(err) {
		t.Fatalf("expected unconfigured prod sender to fail permanently without faking delivery, got %v", err)
	}
	if _, err := prodBundle.SMS.SendSMS(context.Background(), SMSMessage{To: "+919876543210", Body: "hi"}); !IsPermanentProviderError(err) {
		t.Fatalf("expected unconfigured prod SMS sender to fail permanently without faking delivery, got %v", err)
	}

	var smsAuth, smsIdem string
	var smsBody map[string]any
	smsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		smsAuth = r.Header.Get("Authorization")
		smsIdem = r.Header.Get("Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&smsBody)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"messageId":"sms_gw_42"}`))
	}))
	defer smsSrv.Close()

	configuredBundle := NewProviderBundle(config.NotificationConfig{
		SMSEndpoint: smsSrv.URL,
		SMSAPIKey:   "sms_secret",
		SMSFrom:     "AI-BOS",
		HTTPTimeout: time.Second,
	}, false)
	smsRes, err := configuredBundle.SMS.SendSMS(context.Background(), SMSMessage{
		To:             " +919876543210 ",
		Body:           "Invoice INV-1001 due",
		IdempotencyKey: "rem-sms-1",
	})
	if err != nil {
		t.Fatalf("HTTPSMSSender SendSMS error: %v", err)
	}
	if smsRes.Provider != "http_sms" || smsRes.ProviderMessageID != "sms_gw_42" ||
		smsAuth != "Bearer sms_secret" || smsIdem != "rem-sms-1" ||
		smsBody["to"] != "+919876543210" || smsBody["from"] != "AI-BOS" {
		t.Fatalf("unexpected SMS gateway call: res=%+v auth=%q idem=%q body=%+v", smsRes, smsAuth, smsIdem, smsBody)
	}

	smsTransientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer smsTransientSrv.Close()
	httpSMS := NewHTTPSMSSender(smsTransientSrv.URL, "", "", smsTransientSrv.Client())
	_, err = httpSMS.SendSMS(context.Background(), SMSMessage{To: "+919876543210", Body: "Retry me"})
	if err == nil || IsPermanentProviderError(err) {
		t.Fatalf("expected 429 from HTTP SMS gateway to be transient retryable error, got %v", err)
	}

	smsBadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer smsBadSrv.Close()
	badHTTPSMS := NewHTTPSMSSender(smsBadSrv.URL, "", "", smsBadSrv.Client())
	_, err = badHTTPSMS.SendSMS(context.Background(), SMSMessage{To: "+919876543210", Body: "Bad payload"})
	if !IsPermanentProviderError(err) {
		t.Fatalf("expected 422 from HTTP SMS gateway to be permanent provider error, got %v", err)
	}
}

func TestOutboxHandlersPreferencesAndIdempotency(t *testing.T) {
	t.Parallel()

	bizID := "11111111-1111-1111-1111-111111111111"
	store := newStubStore(bizID)
	emailFake := &fakeEmailSender{}
	waFake := &fakeWhatsAppSender{}
	smsFake := &fakeSMSSender{}
	svc := NewService(store, ProviderBundle{
		Email:    emailFake,
		WhatsApp: waFake,
		SMS:      smsFake,
	})

	// Inventory low deduplication + single email dispatch
	lowEv := outbox.Event{
		ID:          "ev-low-1",
		BusinessID:  bizID,
		AggregateID: "22222222-2222-2222-2222-222222222222",
		EventType:   "inventory.low",
		Payload:     []byte(`{"productId":"22222222-2222-2222-2222-222222222222","productName":"Router","sku":"R1","available":2,"reorderLevel":5}`),
	}
	if err := svc.HandleInventoryLow(context.Background(), lowEv); err != nil {
		t.Fatalf("HandleInventoryLow first error: %v", err)
	}
	if err := svc.HandleInventoryLow(context.Background(), lowEv); err != nil {
		t.Fatalf("HandleInventoryLow duplicate error: %v", err)
	}
	if len(store.notifications) != 1 || emailFake.calls != 1 {
		t.Fatalf("expected deduplicated low stock alert and 1 email; notifs=%d emailCalls=%d", len(store.notifications), emailFake.calls)
	}

	// Invoice share via WhatsApp suppressed until opted in
	custPhone := "+919876543210"
	store.shareCtx = &ShareInvoiceContext{
		InvoiceNumber: "INV-1001",
		CustomerID:    "33333333-3333-3333-3333-333333333333",
		CustomerName:  "Asha",
		CustomerPhone: &custPhone,
		BusinessName:  "Demo",
		TotalMinor:    100000,
		BalanceDue:    100000,
		Currency:      "INR",
	}
	shareEv := outbox.Event{
		ID:          "ev-share-1",
		BusinessID:  bizID,
		AggregateID: "44444444-4444-4444-4444-444444444444",
		EventType:   "invoice.shared",
		Payload:     []byte(`{"channel":"whatsapp"}`),
	}
	if err := svc.HandleInvoiceShared(context.Background(), shareEv); err != nil {
		t.Fatalf("HandleInvoiceShared error: %v", err)
	}
	if waFake.calls != 0 || store.invDelivery != "failed" {
		t.Fatalf("expected WhatsApp share suppressed before opt-in; waCalls=%d invDelivery=%s", waFake.calls, store.invDelivery)
	}

	// Now enable & opt in WhatsApp and send with a new event ID
	store.prefs.WhatsAppEnabled = true
	store.prefs.WhatsAppOptedIn = true
	shareEv2 := shareEv
	shareEv2.ID = "ev-share-2"
	if err := svc.HandleInvoiceShared(context.Background(), shareEv2); err != nil {
		t.Fatalf("HandleInvoiceShared opted-in error: %v", err)
	}
	if waFake.calls != 1 {
		t.Fatalf("expected 1 WhatsApp send after opt-in, got %d", waFake.calls)
	}
	// Replay same event ID -> idempotent skip
	if err := svc.HandleInvoiceShared(context.Background(), shareEv2); err != nil {
		t.Fatalf("HandleInvoiceShared replay error: %v", err)
	}
	if waFake.calls != 1 {
		t.Fatalf("expected idempotent skip on replay, got %d calls", waFake.calls)
	}

	// Transient email error on reminder propagates error for outbox retry
	custEmail := "rahul@example.com"
	store.remCtx = &ReminderDispatchContext{
		ReminderID:      "55555555-5555-5555-5555-555555555555",
		BusinessName:    "Demo",
		CustomerID:      "33333333-3333-3333-3333-333333333333",
		CustomerName:    "Rahul",
		CustomerEmail:   &custEmail,
		InvoiceID:       "44444444-4444-4444-4444-444444444444",
		InvoiceNumber:   "INV-1001",
		InvoiceStatus:   "sent",
		BalanceDueMinor: 50000,
		Currency:        "INR",
		Channel:         ChannelEmail,
		CurrentStatus:   "scheduled",
		Message:         "Please pay",
	}
	emailFake.err = &ProviderError{Provider: "resend", Status: 503, Message: "HTTP 503", Permanent: false}
	err := svc.HandlePaymentReminder(context.Background(), outbox.Event{
		ID:          "ev-rem-1",
		BusinessID:  bizID,
		AggregateID: store.remCtx.ReminderID,
		EventType:   "payment_reminder.scheduled",
		Attempts:    1,
	})
	if err == nil {
		t.Fatal("expected transient provider error to bubble up for outbox retry")
	}

	// Next attempt succeeds -> marks reminder sent
	emailFake.err = nil
	if err := svc.HandlePaymentReminder(context.Background(), outbox.Event{
		ID:          "ev-rem-1",
		BusinessID:  bizID,
		AggregateID: store.remCtx.ReminderID,
		EventType:   "payment_reminder.scheduled",
		Attempts:    2,
	}); err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if store.remStatuses[store.remCtx.ReminderID] != "sent" {
		t.Fatalf("expected reminder status sent, got %q", store.remStatuses[store.remCtx.ReminderID])
	}

	// SMS reminder suppressed when smsEnabled=false, then dispatched when enabled
	custPhoneSMS := "+919876543210"
	store.remCtx = &ReminderDispatchContext{
		ReminderID:      "66666666-6666-6666-6666-666666666666",
		BusinessName:    "Demo",
		CustomerID:      "33333333-3333-3333-3333-333333333333",
		CustomerName:    "Rahul",
		CustomerPhone:   &custPhoneSMS,
		InvoiceID:       "44444444-4444-4444-4444-444444444444",
		InvoiceNumber:   "INV-1001",
		InvoiceStatus:   "sent",
		BalanceDueMinor: 50000,
		Currency:        "INR",
		Channel:         ChannelSMS,
		CurrentStatus:   "scheduled",
		Message:         "Please pay INV-1001",
	}
	if err := svc.HandlePaymentReminder(context.Background(), outbox.Event{
		ID:          "ev-rem-sms-1",
		BusinessID:  bizID,
		AggregateID: store.remCtx.ReminderID,
		EventType:   "payment_reminder.scheduled",
		Attempts:    1,
	}); err != nil {
		t.Fatalf("expected disabled sms reminder to suppress cleanly, got %v", err)
	}
	if smsFake.calls != 0 || store.remStatuses[store.remCtx.ReminderID] != "failed" {
		t.Fatalf("expected sms suppressed before enabling; calls=%d status=%s", smsFake.calls, store.remStatuses[store.remCtx.ReminderID])
	}

	store.prefs.SMSEnabled = true
	store.remCtx.ReminderID = "77777777-7777-7777-7777-777777777777"
	if err := svc.HandlePaymentReminder(context.Background(), outbox.Event{
		ID:          "ev-rem-sms-2",
		BusinessID:  bizID,
		AggregateID: store.remCtx.ReminderID,
		EventType:   "payment_reminder.scheduled",
		Attempts:    1,
	}); err != nil {
		t.Fatalf("expected enabled sms reminder to send, got %v", err)
	}
	if smsFake.calls != 1 || store.remStatuses[store.remCtx.ReminderID] != "sent" || smsFake.last.To != "+919876543210" {
		t.Fatalf("expected 1 sms send and sent status; calls=%d status=%s last=%+v", smsFake.calls, store.remStatuses[store.remCtx.ReminderID], smsFake.last)
	}
	if err := svc.HandlePaymentReminder(context.Background(), outbox.Event{
		ID:          "ev-rem-sms-2",
		BusinessID:  bizID,
		AggregateID: store.remCtx.ReminderID,
		EventType:   "payment_reminder.scheduled",
		Attempts:    2,
	}); err != nil {
		t.Fatalf("expected duplicate sms reminder replay to skip cleanly, got %v", err)
	}
	if smsFake.calls != 1 {
		t.Fatalf("expected idempotent skip on sms replay, got %d calls", smsFake.calls)
	}
}

func TestNotificationsHandlerRBACAndValidation(t *testing.T) {
	t.Parallel()

	bizID := "11111111-1111-1111-1111-111111111111"
	store := newStubStore(bizID)
	svc := NewService(store, NewProviderBundle(config.NotificationConfig{}, true))
	h := NewHandler(svc)

	mountForRole := func(role string) http.Handler {
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				ctx := authctx.WithAuth(req.Context(), authctx.AuthUser{ID: "99999999-9999-9999-9999-999999999999", Email: "u@example.com"})
				ctx = authctx.WithTenant(ctx, authctx.TenantContext{BusinessID: bizID, Role: role})
				next.ServeHTTP(w, req.WithContext(ctx))
			})
		})
		r.Mount("/notifications", h.NotificationRoutes())
		r.Mount("/notification-preferences", h.PreferenceRoutes())
		r.Mount("/notification-deliveries", h.DeliveryRoutes())
		r.Mount("/outbox-events", h.OutboxRoutes())
		return r
	}

	staffHandler := mountForRole("staff")
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPatch, "/notification-preferences", `{"emailEnabled":false}`},
		{http.MethodGet, "/notification-deliveries", ""},
		{http.MethodGet, "/outbox-events", ""},
		{http.MethodPost, "/outbox-events/11111111-1111-1111-1111-111111111111/replay", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		rec := httptest.NewRecorder()
		staffHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("staff %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	ownerHandler := mountForRole("owner")
	badPref := httptest.NewRecorder()
	ownerHandler.ServeHTTP(badPref, httptest.NewRequest(http.MethodPatch, "/notification-preferences", bytes.NewBufferString(`{"notificationEmail":"not-an-email"}`)))
	if badPref.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid notificationEmail = %d, want 422", badPref.Code)
	}

	badSMSPhone := httptest.NewRecorder()
	ownerHandler.ServeHTTP(badSMSPhone, httptest.NewRequest(http.MethodPatch, "/notification-preferences", bytes.NewBufferString(`{"smsEnabled":true,"smsPhone":"123"}`)))
	if badSMSPhone.Code != http.StatusUnprocessableEntity {
		t.Fatalf("short smsPhone = %d, want 422", badSMSPhone.Code)
	}

	okSMSPref := httptest.NewRecorder()
	ownerHandler.ServeHTTP(okSMSPref, httptest.NewRequest(http.MethodPatch, "/notification-preferences", bytes.NewBufferString(`{"smsEnabled":true,"smsPhone":"+919876543210"}`)))
	if okSMSPref.Code != http.StatusOK {
		t.Fatalf("valid sms preferences = %d, want 200; body=%s", okSMSPref.Code, okSMSPref.Body.String())
	}

	badRead := httptest.NewRecorder()
	ownerHandler.ServeHTTP(badRead, httptest.NewRequest(http.MethodPatch, "/notifications/not-a-uuid", bytes.NewBufferString(`{"isRead":true}`)))
	if badRead.Code != http.StatusNotFound {
		t.Fatalf("invalid notification UUID = %d, want 404", badRead.Code)
	}

	var emptyErr error
	_ = errors.Is(emptyErr, ErrNotificationNotFound)
}

func TestSMTPEmailSenderAndProviderSelection(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock smtp: %v", err)
	}
	defer func() { _ = ln.Close() }()

	received := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)
		_, _ = conn.Write([]byte("220 localhost ESMTP mock\r\n"))

		var msgBuf strings.Builder
		inData := false
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				break
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					_, _ = conn.Write([]byte("250 OK\r\n"))
					continue
				}
				msgBuf.WriteString(line)
				continue
			}
			upper := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				_, _ = conn.Write([]byte("250 localhost\r\n"))
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				_, _ = conn.Write([]byte("250 OK\r\n"))
			case upper == "DATA":
				inData = true
				_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
			case upper == "QUIT":
				_, _ = conn.Write([]byte("221 Bye\r\n"))
				received <- msgBuf.String()
				return
			default:
				_, _ = conn.Write([]byte("250 OK\r\n"))
			}
		}
	}()

	bundle := NewProviderBundle(config.NotificationConfig{
		EmailProvider: "smtp",
		SMTPAddr:      ln.Addr().String(),
		EmailFrom:     "AI-BOS <noreply@aibos.local>",
		HTTPTimeout:   2 * time.Second,
	}, true)

	res, err := bundle.Email.SendEmail(context.Background(), EmailMessage{
		To:       "owner@example.com",
		Subject:  "Verify\r\nBcc: evil@attacker.com",
		TextBody: "Verify here",
		HTMLBody: "<p>Verify here</p>",
	})
	if err != nil {
		t.Fatalf("SMTP SendEmail error: %v", err)
	}
	if res.Provider != "smtp" || res.ProviderMessageID == "" {
		t.Fatalf("unexpected smtp result: %+v", res)
	}

	raw := <-received
	if strings.Contains(raw, "\r\nBcc: evil@attacker.com") {
		t.Fatalf("SMTP header injection not sanitized: %s", raw)
	}
	if !strings.Contains(raw, "Verify here") || !strings.Contains(raw, "<p>Verify here</p>") {
		t.Fatalf("expected text and HTML parts in SMTP payload: %s", raw)
	}
}
