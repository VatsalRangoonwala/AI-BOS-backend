package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Store interface {
	CreateNotification(ctx context.Context, businessID string, input CreateNotificationInput) (*Notification, bool, error)
	ListNotifications(ctx context.Context, businessID string, q ListNotificationsQuery) ([]Notification, int, string, error)
	UpdateNotificationReadState(ctx context.Context, businessID, notificationID, actorID string, isRead bool, meta RequestMeta) (*Notification, error)
	MarkAllNotificationsRead(ctx context.Context, businessID, actorID string, category *NotificationCategory, meta RequestMeta) (int, error)
	DeleteNotification(ctx context.Context, businessID, notificationID, actorID string, meta RequestMeta) error
	GetPreferences(ctx context.Context, businessID string) (*NotificationPreferences, error)
	UpdatePreferences(ctx context.Context, businessID, actorID string, input UpdatePreferencesInput, meta RequestMeta) (*NotificationPreferences, error)
	ListDeliveries(ctx context.Context, businessID string, q ListDeliveriesQuery) ([]NotificationDelivery, string, error)
	ListOutboxEvents(ctx context.Context, businessID string, q ListOutboxQuery) ([]OutboxEventSummary, string, error)
	ReplayOutboxEvent(ctx context.Context, businessID, eventID, actorID string, meta RequestMeta) (*OutboxEventSummary, error)
	CheckDeliverySent(ctx context.Context, businessID, idempotencyKey string) (bool, error)
	UpsertDeliveryLog(ctx context.Context, in RecordDeliveryInput) error
	GetBusinessOwnerInfo(ctx context.Context, businessID string) (BusinessOwnerInfo, error)
	GetCustomerContact(ctx context.Context, businessID, customerID string) (CustomerContact, error)
	GetInvoiceShareContext(ctx context.Context, businessID, invoiceID string) (*ShareInvoiceContext, error)
	UpdateInvoiceDeliveryStatus(ctx context.Context, businessID, invoiceID, status string) error
	LoadReminderDispatchContext(ctx context.Context, businessID, reminderID string) (*ReminderDispatchContext, error)
	UpdateReminderStatus(ctx context.Context, businessID, reminderID, status string, outstandingMinor *int64, sentAt *time.Time) error
}

type WhatsAppEntitlementChecker interface {
	CheckWhatsAppFeatureAllowed(ctx context.Context, businessID string) error
}

type Service struct {
	repo         Store
	providers    ProviderBundle
	entitlements WhatsAppEntitlementChecker
}

func NewService(repo Store, providers ProviderBundle, entitlements ...WhatsAppEntitlementChecker) *Service {
	var ent WhatsAppEntitlementChecker
	if len(entitlements) > 0 {
		ent = entitlements[0]
	}
	return &Service{
		repo:         repo,
		providers:    providers,
		entitlements: ent,
	}
}

func (s *Service) ListNotifications(ctx context.Context, businessID string, q ListNotificationsQuery) ([]Notification, int, string, error) {
	if q.Category != "" && !IsValidCategory(NotificationCategory(q.Category)) {
		return nil, 0, "", ErrInvalidQueryParameter
	}
	return s.repo.ListNotifications(ctx, businessID, q)
}

func (s *Service) UpdateNotificationReadState(ctx context.Context, businessID, notificationID, actorID string, isRead bool, meta RequestMeta) (*Notification, error) {
	if uuid.Validate(notificationID) != nil {
		return nil, ErrNotificationNotFound
	}
	return s.repo.UpdateNotificationReadState(ctx, businessID, notificationID, actorID, isRead, meta)
}

func (s *Service) MarkAllNotificationsRead(ctx context.Context, businessID, actorID string, category *NotificationCategory, meta RequestMeta) (int, error) {
	if category != nil && *category != "" && !IsValidCategory(*category) {
		return 0, &ValidationError{
			Message:     "Invalid notification category",
			FieldErrors: map[string]string{"category": "must be inventory, payments, orders, or system"},
		}
	}
	return s.repo.MarkAllNotificationsRead(ctx, businessID, actorID, category, meta)
}

func (s *Service) DeleteNotification(ctx context.Context, businessID, notificationID, actorID string, meta RequestMeta) error {
	if uuid.Validate(notificationID) != nil {
		return ErrNotificationNotFound
	}
	return s.repo.DeleteNotification(ctx, businessID, notificationID, actorID, meta)
}

func (s *Service) GetPreferences(ctx context.Context, businessID string) (*NotificationPreferences, error) {
	return s.repo.GetPreferences(ctx, businessID)
}

func (s *Service) UpdatePreferences(ctx context.Context, businessID, actorID string, input UpdatePreferencesInput, meta RequestMeta) (*NotificationPreferences, error) {
	fieldErrors := map[string]string{}

	if input.NotificationEmailProvided && input.NotificationEmail != nil {
		trimmed := strings.TrimSpace(*input.NotificationEmail)
		if trimmed == "" {
			input.NotificationEmail = nil
		} else {
			if len(trimmed) > 255 {
				fieldErrors["notificationEmail"] = "cannot exceed 255 characters"
			} else if addr, err := mail.ParseAddress(trimmed); err != nil || addr.Address != trimmed {
				fieldErrors["notificationEmail"] = "must be a valid email address"
			} else {
				normalized := strings.ToLower(trimmed)
				input.NotificationEmail = &normalized
			}
		}
	}
	if input.WhatsAppPhoneProvided && input.WhatsAppPhone != nil {
		trimmed := strings.TrimSpace(*input.WhatsAppPhone)
		if trimmed == "" {
			input.WhatsAppPhone = nil
		} else if len(trimmed) < 7 || len(trimmed) > 30 {
			fieldErrors["whatsappPhone"] = "must be between 7 and 30 characters"
		} else {
			input.WhatsAppPhone = &trimmed
		}
	}
	if input.SMSPhoneProvided && input.SMSPhone != nil {
		trimmed := strings.TrimSpace(*input.SMSPhone)
		if trimmed == "" {
			input.SMSPhone = nil
		} else if len(trimmed) < 7 || len(trimmed) > 30 {
			fieldErrors["smsPhone"] = "must be between 7 and 30 characters"
		} else {
			input.SMSPhone = &trimmed
		}
	}

	if len(fieldErrors) > 0 {
		return nil, &ValidationError{
			Message:     "One or more notification preference fields are invalid",
			FieldErrors: fieldErrors,
		}
	}

	if input.WhatsAppEnabled != nil && *input.WhatsAppEnabled && s.entitlements != nil {
		if err := s.entitlements.CheckWhatsAppFeatureAllowed(ctx, businessID); err != nil {
			return nil, err
		}
	}

	return s.repo.UpdatePreferences(ctx, businessID, actorID, input, meta)
}

func (s *Service) ListDeliveries(ctx context.Context, businessID string, q ListDeliveriesQuery) ([]NotificationDelivery, string, error) {
	if q.Channel != "" && !IsValidChannel(DeliveryChannel(q.Channel)) {
		return nil, "", ErrInvalidQueryParameter
	}
	if q.Status != "" && !IsValidDeliveryStatus(DeliveryStatus(q.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListDeliveries(ctx, businessID, q)
}

func (s *Service) ListOutboxEvents(ctx context.Context, businessID string, q ListOutboxQuery) ([]OutboxEventSummary, string, error) {
	if q.Status != "" && !IsValidOutboxStatus(OutboxStatus(q.Status)) {
		return nil, "", ErrInvalidQueryParameter
	}
	return s.repo.ListOutboxEvents(ctx, businessID, q)
}

func (s *Service) ReplayOutboxEvent(ctx context.Context, businessID, eventID, actorID string, meta RequestMeta) (*OutboxEventSummary, error) {
	if uuid.Validate(eventID) != nil {
		return nil, ErrOutboxEventNotFound
	}
	return s.repo.ReplayOutboxEvent(ctx, businessID, eventID, actorID, meta)
}

// HandleInventoryLow creates a daily-deduplicated low-stock notification and optional owner alert email.
func (s *Service) HandleInventoryLow(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		ProductID    string `json:"productId"`
		ProductName  string `json:"productName"`
		SKU          string `json:"sku"`
		Available    int    `json:"available"`
		ReorderLevel int    `json:"reorderLevel"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}
	if payload.ProductID == "" {
		payload.ProductID = ev.AggregateID
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}
	if !prefs.StockAlertsEnabled {
		return nil
	}

	title := fmt.Sprintf("%s is running low on stock", payload.ProductName)
	desc := fmt.Sprintf("Only %d units available (reorder threshold: %d).", payload.Available, payload.ReorderLevel)
	if payload.Available <= 0 {
		title = fmt.Sprintf("%s is out of stock", payload.ProductName)
		desc = fmt.Sprintf("Available stock has reached %d (reorder threshold: %d).", payload.Available, payload.ReorderLevel)
	}
	href := "/products/" + payload.ProductID
	entityType := "product"
	entityID := payload.ProductID
	dayStamp := time.Now().UTC().Format("2006-01-02")
	dedupKey := fmt.Sprintf("low_stock:%s:%s", payload.ProductID, dayStamp)

	_, created, err := s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypeLowStockAlert,
		Category:    CategoryInventory,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	if err != nil {
		return err
	}
	if !created || !prefs.EmailEnabled {
		return nil
	}

	var destEmail string
	consentSource := "business_notification_preferences"
	if prefs.NotificationEmail != nil && *prefs.NotificationEmail != "" {
		destEmail = *prefs.NotificationEmail
	} else {
		ownerInfo, ownerErr := s.repo.GetBusinessOwnerInfo(ctx, ev.BusinessID)
		if ownerErr == nil && ownerInfo.OwnerEmail != nil && *ownerInfo.OwnerEmail != "" {
			destEmail = *ownerInfo.OwnerEmail
			consentSource = "business_owner_account"
		}
	}
	if destEmail == "" {
		return nil
	}

	idemKey := fmt.Sprintf("low_stock_email:%s:%s", payload.ProductID, dayStamp)
	return s.dispatchEmail(ctx, dispatchEmailInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "low_stock_alert",
		SourceID:       &entityID,
		Template:       "low_stock_alert_v1",
		To:             destEmail,
		Subject:        title,
		TextBody:       desc,
		ConsentSource:  consentSource,
		IdempotencyKey: idemKey,
	})
}

// HandleOrderUpdated records an in-app order update notification for confirmed/processing/completed/cancelled orders.
func (s *Service) HandleOrderUpdated(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		OrderNumber string `json:"orderNumber"`
		Status      string `json:"status"`
		Version     int    `json:"version"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}
	if !prefs.OrderUpdatesEnabled {
		return nil
	}

	statusLabel := payload.Status
	if statusLabel == "" {
		statusLabel = strings.TrimPrefix(ev.EventType, "order.")
	}
	title := fmt.Sprintf("Order %s %s", payload.OrderNumber, statusLabel)
	desc := fmt.Sprintf("Order %s transitioned to %s.", payload.OrderNumber, statusLabel)
	href := "/orders/" + ev.AggregateID
	entityType := "order"
	entityID := ev.AggregateID
	dedupKey := fmt.Sprintf("order:%s:%s:v%d", ev.AggregateID, ev.EventType, payload.Version)

	_, _, err = s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypeOrderUpdated,
		Category:    CategoryOrders,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	return err
}

// HandlePaymentRecorded records an in-app payment notification.
func (s *Service) HandlePaymentRecorded(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		PaymentNumber string `json:"paymentNumber"`
		CustomerID    string `json:"customerId"`
		AmountMinor   int64  `json:"amountMinor"`
		Currency      string `json:"currency"`
		Method        string `json:"method"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}

	customerLabel := "customer"
	if payload.CustomerID != "" {
		if contact, err := s.repo.GetCustomerContact(ctx, ev.BusinessID, payload.CustomerID); err == nil && contact.Name != "" {
			customerLabel = contact.Name
		}
	}
	currency := payload.Currency
	if currency == "" {
		currency = "INR"
	}

	title := fmt.Sprintf("Payment %s recorded", payload.PaymentNumber)
	desc := fmt.Sprintf("Received %s %.2f via %s from %s.", currency, float64(payload.AmountMinor)/100.0, strings.ReplaceAll(payload.Method, "_", " "), customerLabel)
	href := "/payments"
	entityType := "payment"
	entityID := ev.AggregateID
	dedupKey := "payment_recorded:" + ev.AggregateID

	_, _, err := s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypePaymentReceived,
		Category:    CategoryPayments,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	return err
}

// HandleInvoiceOverdue records an overdue invoice alert notification.
func (s *Service) HandleInvoiceOverdue(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		InvoiceNumber   string `json:"invoiceNumber"`
		CustomerID      string `json:"customerId"`
		BalanceDueMinor int64  `json:"balanceDueMinor"`
		Currency        string `json:"currency"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}
	if !prefs.PaymentRemindersEnabled {
		return nil
	}

	customerLabel := "a customer"
	if payload.CustomerID != "" {
		if contact, err := s.repo.GetCustomerContact(ctx, ev.BusinessID, payload.CustomerID); err == nil && contact.Name != "" {
			customerLabel = contact.Name
		}
	}
	currency := payload.Currency
	if currency == "" {
		currency = "INR"
	}

	title := fmt.Sprintf("Invoice %s is overdue", payload.InvoiceNumber)
	desc := fmt.Sprintf("%s %.2f from %s is overdue for collection.", currency, float64(payload.BalanceDueMinor)/100.0, customerLabel)
	href := "/invoices/" + ev.AggregateID
	entityType := "invoice"
	entityID := ev.AggregateID
	dedupKey := fmt.Sprintf("invoice_overdue:%s:%s", ev.AggregateID, time.Now().UTC().Format("2006-01-02"))

	_, _, err = s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypePaymentOverdue,
		Category:    CategoryPayments,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	return err
}

// HandleMemberInvited records a team activity notification and optionally sends an invite email.
func (s *Service) HandleMemberInvited(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		MemberID string `json:"memberId"`
		FullName string `json:"fullName"`
		Email    string `json:"email"`
		Role     string `json:"role"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}

	display := payload.FullName
	if display == "" {
		display = MaskDestination(ChannelEmail, payload.Email)
	}
	title := fmt.Sprintf("Team invitation sent to %s", display)
	desc := fmt.Sprintf("%s was invited with the %s role.", display, payload.Role)
	href := "/settings/team"
	entityType := "membership"
	entityID := ev.AggregateID
	dedupKey := "member_invited:" + ev.AggregateID

	_, created, err := s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypeTeamActivity,
		Category:    CategorySystem,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	if err != nil {
		return err
	}
	if !created || payload.Email == "" {
		return nil
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}
	if !prefs.EmailEnabled {
		return nil
	}

	ownerInfo, _ := s.repo.GetBusinessOwnerInfo(ctx, ev.BusinessID)
	bizName := ownerInfo.BusinessName
	if bizName == "" {
		bizName = "AI-BOS"
	}
	return s.dispatchEmail(ctx, dispatchEmailInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "member_invitation",
		SourceID:       &entityID,
		Template:       "member_invited_v1",
		To:             payload.Email,
		Subject:        fmt.Sprintf("You have been invited to %s on AI-BOS", bizName),
		TextBody:       fmt.Sprintf("Hello %s, you were invited to join %s with the %s role.", display, bizName, payload.Role),
		ConsentSource:  "business_member_invitation",
		IdempotencyKey: "member_invited:" + ev.AggregateID,
	})
}

// HandleSubscriptionChanged records an in-app subscription alert and optional owner email.
func (s *Service) HandleSubscriptionChanged(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		PlanKey           string `json:"planKey"`
		PreviousStatus    string `json:"previousStatus"`
		Status            string `json:"status"`
		CancelAtPeriodEnd bool   `json:"cancelAtPeriodEnd"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}

	planLabel := strings.ToUpper(strings.TrimSpace(payload.PlanKey))
	if planLabel == "" {
		planLabel = "PLAN"
	}
	title := fmt.Sprintf("Subscription updated (%s: %s)", planLabel, payload.Status)
	desc := fmt.Sprintf("Your %s plan subscription status is now %s.", planLabel, payload.Status)
	if payload.CancelAtPeriodEnd {
		title = fmt.Sprintf("%s subscription scheduled for cancellation", planLabel)
		desc = fmt.Sprintf("Your %s plan will cancel at the end of the current billing period.", planLabel)
	}

	href := "/settings/billing"
	entityType := "subscription"
	entityID := ev.AggregateID
	dedupKey := "sub_changed:" + ev.ID
	_, created, err := s.repo.CreateNotification(ctx, ev.BusinessID, CreateNotificationInput{
		Type:        TypeSubscription,
		Category:    CategorySystem,
		Title:       title,
		Description: desc,
		Href:        &href,
		EntityType:  &entityType,
		EntityID:    &entityID,
		DedupKey:    &dedupKey,
	})
	if err != nil {
		return err
	}
	if !created {
		return nil
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil || !prefs.EmailEnabled {
		return err
	}
	ownerInfo, ownerErr := s.repo.GetBusinessOwnerInfo(ctx, ev.BusinessID)
	if ownerErr != nil || ownerInfo.OwnerEmail == nil || strings.TrimSpace(*ownerInfo.OwnerEmail) == "" {
		return nil
	}
	return s.dispatchEmail(ctx, dispatchEmailInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "subscription",
		SourceID:       &entityID,
		Template:       "subscription_changed_v1",
		To:             strings.TrimSpace(*ownerInfo.OwnerEmail),
		Subject:        title,
		TextBody:       desc,
		ConsentSource:  "business_owner_account",
		IdempotencyKey: "sub_changed_email:" + ev.ID,
	})
}

// HandleInvoiceShared sends an invoice share notification over email or WhatsApp respecting tenant preferences.
func (s *Service) HandleInvoiceShared(ctx context.Context, ev outbox.Event) error {
	var payload struct {
		Channel string `json:"channel"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return nil
	}
	if payload.Channel == "" || payload.Channel == "link" {
		return nil
	}

	channel := DeliveryChannel(payload.Channel)
	if channel != ChannelEmail && channel != ChannelWhatsApp {
		return nil
	}

	shareCtx, err := s.repo.GetInvoiceShareContext(ctx, ev.BusinessID, ev.AggregateID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}

	idemKey := fmt.Sprintf("invoice_share:%s:%s", ev.ID, channel)
	already, err := s.repo.CheckDeliverySent(ctx, ev.BusinessID, idemKey)
	if err != nil {
		return err
	}
	if already {
		return nil
	}

	sourceID := ev.AggregateID
	if channel == ChannelEmail {
		if !prefs.EmailEnabled {
			return s.suppressInvoiceShare(ctx, ev, sourceID, channel, "invoice_share_v1", "", "business_preferences_disabled", "email notifications disabled in business preferences")
		}
		if shareCtx.CustomerEmail == nil || strings.TrimSpace(*shareCtx.CustomerEmail) == "" {
			return s.suppressInvoiceShare(ctx, ev, sourceID, channel, "invoice_share_v1", "", "missing_customer_email", "customer email address is not available")
		}
		subject := fmt.Sprintf("Invoice %s from %s", shareCtx.InvoiceNumber, shareCtx.BusinessName)
		body := fmt.Sprintf("Hello %s, your invoice %s for %s %.2f (balance due %s %.2f) is ready.",
			shareCtx.CustomerName, shareCtx.InvoiceNumber,
			shareCtx.Currency, float64(shareCtx.TotalMinor)/100.0,
			shareCtx.Currency, float64(shareCtx.BalanceDue)/100.0,
		)
		err = s.dispatchEmail(ctx, dispatchEmailInput{
			BusinessID:     ev.BusinessID,
			OutboxEventID:  &ev.ID,
			SourceType:     "invoice_share",
			SourceID:       &sourceID,
			Template:       "invoice_share_v1",
			To:             strings.TrimSpace(*shareCtx.CustomerEmail),
			Subject:        subject,
			TextBody:       body,
			ConsentSource:  "invoice_share_request",
			IdempotencyKey: idemKey,
		})
		if err != nil {
			if IsPermanentProviderError(err) {
				_ = s.repo.UpdateInvoiceDeliveryStatus(ctx, ev.BusinessID, ev.AggregateID, "failed")
				return nil
			}
			return err
		}
		return nil
	}

	if !prefs.WhatsAppEnabled || !prefs.WhatsAppOptedIn {
		return s.suppressInvoiceShare(ctx, ev, sourceID, channel, "invoice_share_wa_v1", "", "whatsapp_opt_in_required", "whatsapp channel is disabled or not opted in")
	}
	if shareCtx.CustomerPhone == nil || strings.TrimSpace(*shareCtx.CustomerPhone) == "" {
		return s.suppressInvoiceShare(ctx, ev, sourceID, channel, "invoice_share_wa_v1", "", "missing_customer_phone", "customer phone number is not available")
	}

	err = s.dispatchWhatsApp(ctx, dispatchWhatsAppInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "invoice_share",
		SourceID:       &sourceID,
		Template:       "invoice_share_wa_v1",
		To:             strings.TrimSpace(*shareCtx.CustomerPhone),
		BodyParams:     []string{shareCtx.CustomerName, shareCtx.InvoiceNumber, fmt.Sprintf("%s %.2f", shareCtx.Currency, float64(shareCtx.BalanceDue)/100.0)},
		ConsentSource:  "business_whatsapp_opt_in",
		IdempotencyKey: idemKey,
	})
	if err != nil {
		if IsPermanentProviderError(err) {
			_ = s.repo.UpdateInvoiceDeliveryStatus(ctx, ev.BusinessID, ev.AggregateID, "failed")
			return nil
		}
		return err
	}
	return nil
}

// HandlePaymentReminder dispatches immediate or scheduled payment reminders through configured providers.
func (s *Service) HandlePaymentReminder(ctx context.Context, ev outbox.Event) error {
	remCtx, err := s.repo.LoadReminderDispatchContext(ctx, ev.BusinessID, ev.AggregateID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	if remCtx.CurrentStatus == "cancelled" {
		return nil
	}
	if ev.EventType == "payment_reminder.scheduled" && remCtx.CurrentStatus != "scheduled" {
		return nil
	}
	if remCtx.InvoiceStatus == "cancelled" || remCtx.InvoiceStatus == "paid" || remCtx.BalanceDueMinor <= 0 {
		return s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "cancelled", nil, nil)
	}

	prefs, err := s.repo.GetPreferences(ctx, ev.BusinessID)
	if err != nil {
		return err
	}

	idemKey := fmt.Sprintf("reminder:%s:%s", remCtx.ReminderID, remCtx.Channel)
	already, err := s.repo.CheckDeliverySent(ctx, ev.BusinessID, idemKey)
	if err != nil {
		return err
	}
	if already {
		now := time.Now().UTC()
		return s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "sent", &remCtx.BalanceDueMinor, &now)
	}

	if !prefs.PaymentRemindersEnabled {
		return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_v1", "", "payment_reminders_disabled", "payment reminders disabled in business preferences")
	}

	sourceID := remCtx.ReminderID
	switch remCtx.Channel {
	case ChannelEmail:
		if !prefs.EmailEnabled {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_v1", "", "email_disabled", "email notifications disabled in business preferences")
		}
		if remCtx.CustomerEmail == nil || strings.TrimSpace(*remCtx.CustomerEmail) == "" {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_v1", "", "missing_customer_email", "customer email address is not available")
		}
		err = s.dispatchEmail(ctx, dispatchEmailInput{
			BusinessID:     ev.BusinessID,
			OutboxEventID:  &ev.ID,
			SourceType:     "payment_reminder",
			SourceID:       &sourceID,
			Template:       "payment_reminder_v1",
			To:             strings.TrimSpace(*remCtx.CustomerEmail),
			Subject:        fmt.Sprintf("Payment reminder for Invoice %s from %s", remCtx.InvoiceNumber, remCtx.BusinessName),
			TextBody:       remCtx.Message,
			ConsentSource:  "payment_reminder_request",
			IdempotencyKey: idemKey,
		})
	case ChannelWhatsApp:
		if !prefs.WhatsAppEnabled || !prefs.WhatsAppOptedIn {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_wa_v1", "", "whatsapp_opt_in_required", "whatsapp channel is disabled or not opted in")
		}
		if remCtx.CustomerPhone == nil || strings.TrimSpace(*remCtx.CustomerPhone) == "" {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_wa_v1", "", "missing_customer_phone", "customer phone number is not available")
		}
		err = s.dispatchWhatsApp(ctx, dispatchWhatsAppInput{
			BusinessID:     ev.BusinessID,
			OutboxEventID:  &ev.ID,
			SourceType:     "payment_reminder",
			SourceID:       &sourceID,
			Template:       "payment_reminder_wa_v1",
			To:             strings.TrimSpace(*remCtx.CustomerPhone),
			BodyParams:     []string{remCtx.CustomerName, remCtx.InvoiceNumber, fmt.Sprintf("%s %.2f", remCtx.Currency, float64(remCtx.BalanceDueMinor)/100.0)},
			ConsentSource:  "business_whatsapp_opt_in",
			IdempotencyKey: idemKey,
		})
	case ChannelSMS:
		if !prefs.SMSEnabled {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_sms_v1", "", "sms_disabled", "sms notifications disabled in business preferences")
		}
		if remCtx.CustomerPhone == nil || strings.TrimSpace(*remCtx.CustomerPhone) == "" {
			return s.suppressReminder(ctx, ev, remCtx, "payment_reminder_sms_v1", "", "missing_customer_phone", "customer phone number is not available")
		}
		err = s.dispatchSMS(ctx, dispatchSMSInput{
			BusinessID:     ev.BusinessID,
			OutboxEventID:  &ev.ID,
			SourceType:     "payment_reminder",
			SourceID:       &sourceID,
			Template:       "payment_reminder_sms_v1",
			To:             strings.TrimSpace(*remCtx.CustomerPhone),
			Body:           remCtx.Message,
			ConsentSource:  "payment_reminder_request",
			IdempotencyKey: idemKey,
		})
	default:
		return nil
	}

	if err != nil {
		if IsPermanentProviderError(err) {
			_ = s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "failed", nil, nil)
			return nil
		}
		if ev.Attempts >= 5 {
			_ = s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "failed", nil, nil)
		}
		return err
	}

	now := time.Now().UTC()
	return s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "sent", &remCtx.BalanceDueMinor, &now)
}

type dispatchEmailInput struct {
	BusinessID     string
	OutboxEventID  *string
	SourceType     string
	SourceID       *string
	Template       string
	To             string
	Subject        string
	TextBody       string
	ConsentSource  string
	IdempotencyKey string
}

func (s *Service) dispatchEmail(ctx context.Context, in dispatchEmailInput) error {
	already, err := s.repo.CheckDeliverySent(ctx, in.BusinessID, in.IdempotencyKey)
	if err != nil || already {
		return err
	}
	res, sendErr := s.providers.Email.SendEmail(ctx, EmailMessage{
		To:             in.To,
		Subject:        in.Subject,
		TextBody:       in.TextBody,
		IdempotencyKey: in.IdempotencyKey,
	})
	return s.recordSendOutcome(ctx, in.BusinessID, in.OutboxEventID, in.SourceType, in.SourceID, ChannelEmail, in.Template, in.To, in.ConsentSource, in.IdempotencyKey, res, sendErr)
}

type dispatchWhatsAppInput struct {
	BusinessID     string
	OutboxEventID  *string
	SourceType     string
	SourceID       *string
	Template       string
	To             string
	BodyParams     []string
	ConsentSource  string
	IdempotencyKey string
}

func (s *Service) dispatchWhatsApp(ctx context.Context, in dispatchWhatsAppInput) error {
	already, err := s.repo.CheckDeliverySent(ctx, in.BusinessID, in.IdempotencyKey)
	if err != nil || already {
		return err
	}
	res, sendErr := s.providers.WhatsApp.SendWhatsApp(ctx, WhatsAppMessage{
		To:             in.To,
		TemplateName:   in.Template,
		LanguageCode:   "en",
		BodyParams:     in.BodyParams,
		IdempotencyKey: in.IdempotencyKey,
	})
	return s.recordSendOutcome(ctx, in.BusinessID, in.OutboxEventID, in.SourceType, in.SourceID, ChannelWhatsApp, in.Template, in.To, in.ConsentSource, in.IdempotencyKey, res, sendErr)
}

type dispatchSMSInput struct {
	BusinessID     string
	OutboxEventID  *string
	SourceType     string
	SourceID       *string
	Template       string
	To             string
	Body           string
	ConsentSource  string
	IdempotencyKey string
}

func (s *Service) dispatchSMS(ctx context.Context, in dispatchSMSInput) error {
	already, err := s.repo.CheckDeliverySent(ctx, in.BusinessID, in.IdempotencyKey)
	if err != nil || already {
		return err
	}
	res, sendErr := s.providers.SMS.SendSMS(ctx, SMSMessage{
		To:             in.To,
		Body:           in.Body,
		IdempotencyKey: in.IdempotencyKey,
	})
	return s.recordSendOutcome(ctx, in.BusinessID, in.OutboxEventID, in.SourceType, in.SourceID, ChannelSMS, in.Template, in.To, in.ConsentSource, in.IdempotencyKey, res, sendErr)
}

func (s *Service) recordSendOutcome(
	ctx context.Context,
	businessID string,
	outboxEventID *string,
	sourceType string,
	sourceID *string,
	channel DeliveryChannel,
	template string,
	destination string,
	consentSource string,
	idemKey string,
	res SendResult,
	sendErr error,
) error {
	if sendErr != nil {
		provider := res.Provider
		if provider == "" {
			var pErr *ProviderError
			if errors.As(sendErr, &pErr) && pErr.Provider != "" {
				provider = pErr.Provider
			} else {
				provider = string(channel)
			}
		}
		errMsg := sendErr.Error()
		_ = s.repo.UpsertDeliveryLog(ctx, RecordDeliveryInput{
			BusinessID:     businessID,
			OutboxEventID:  outboxEventID,
			SourceType:     sourceType,
			SourceID:       sourceID,
			Channel:        channel,
			Template:       template,
			Destination:    destination,
			ConsentSource:  consentSource,
			Status:         DeliveryFailed,
			Provider:       provider,
			LastError:      &errMsg,
			IdempotencyKey: idemKey,
		})
		return sendErr
	}

	now := time.Now().UTC()
	var msgID *string
	if res.ProviderMessageID != "" {
		msgID = &res.ProviderMessageID
	}
	return s.repo.UpsertDeliveryLog(ctx, RecordDeliveryInput{
		BusinessID:        businessID,
		OutboxEventID:     outboxEventID,
		SourceType:        sourceType,
		SourceID:          sourceID,
		Channel:           channel,
		Template:          template,
		Destination:       destination,
		ConsentSource:     consentSource,
		Status:            DeliverySent,
		Provider:          res.Provider,
		ProviderMessageID: msgID,
		IdempotencyKey:    idemKey,
		SentAt:            &now,
	})
}

func (s *Service) suppressInvoiceShare(ctx context.Context, ev outbox.Event, sourceID string, channel DeliveryChannel, template, dest, consentSource, reason string) error {
	_ = s.repo.UpsertDeliveryLog(ctx, RecordDeliveryInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "invoice_share",
		SourceID:       &sourceID,
		Channel:        channel,
		Template:       template,
		Destination:    dest,
		ConsentSource:  consentSource,
		Status:         DeliverySuppressed,
		Provider:       "policy",
		LastError:      &reason,
		IdempotencyKey: fmt.Sprintf("invoice_share:%s:%s", ev.ID, channel),
	})
	return s.repo.UpdateInvoiceDeliveryStatus(ctx, ev.BusinessID, sourceID, "failed")
}

func (s *Service) suppressReminder(ctx context.Context, ev outbox.Event, remCtx *ReminderDispatchContext, template, dest, consentSource, reason string) error {
	sourceID := remCtx.ReminderID
	_ = s.repo.UpsertDeliveryLog(ctx, RecordDeliveryInput{
		BusinessID:     ev.BusinessID,
		OutboxEventID:  &ev.ID,
		SourceType:     "payment_reminder",
		SourceID:       &sourceID,
		Channel:        remCtx.Channel,
		Template:       template,
		Destination:    dest,
		ConsentSource:  consentSource,
		Status:         DeliverySuppressed,
		Provider:       "policy",
		LastError:      &reason,
		IdempotencyKey: fmt.Sprintf("reminder:%s:%s", remCtx.ReminderID, remCtx.Channel),
	})
	return s.repo.UpdateReminderStatus(ctx, ev.BusinessID, remCtx.ReminderID, "failed", nil, nil)
}
