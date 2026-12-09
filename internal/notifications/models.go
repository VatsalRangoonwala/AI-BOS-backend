package notifications

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

var (
	ErrNotificationNotFound  = errors.New("notification not found")
	ErrOutboxEventNotFound   = errors.New("outbox event not found")
	ErrInvalidOutboxState    = errors.New("outbox event cannot be replayed in its current status")
	ErrInvalidQueryParameter = errors.New("invalid query parameter")
)

type ValidationError struct {
	Message     string
	FieldErrors map[string]string
}

func (e *ValidationError) Error() string {
	return e.Message
}

type NotificationType string

const (
	TypeLowStockAlert    NotificationType = "low_stock_alert"
	TypePaymentReceived  NotificationType = "payment_received"
	TypePaymentOverdue   NotificationType = "payment_overdue"
	TypeInvoiceViewed    NotificationType = "invoice_viewed"
	TypeOrderUpdated     NotificationType = "order_updated"
	TypeSubscription     NotificationType = "subscription_alert"
	TypeTeamActivity     NotificationType = "team_activity"
	TypeAIRecommendation NotificationType = "ai_recommendation"
)

type NotificationCategory string

const (
	CategoryInventory NotificationCategory = "inventory"
	CategoryPayments  NotificationCategory = "payments"
	CategoryOrders    NotificationCategory = "orders"
	CategorySystem    NotificationCategory = "system"
)

type DeliveryChannel string

const (
	ChannelEmail    DeliveryChannel = "email"
	ChannelWhatsApp DeliveryChannel = "whatsapp"
	ChannelSMS      DeliveryChannel = "sms"
)

type DeliveryStatus string

const (
	DeliveryPending    DeliveryStatus = "pending"
	DeliverySent       DeliveryStatus = "sent"
	DeliveryDelivered  DeliveryStatus = "delivered"
	DeliveryFailed     DeliveryStatus = "failed"
	DeliverySuppressed DeliveryStatus = "suppressed"
)

type OutboxStatus string

const (
	OutboxPending    OutboxStatus = "pending"
	OutboxProcessing OutboxStatus = "processing"
	OutboxProcessed  OutboxStatus = "processed"
	OutboxDeadLetter OutboxStatus = "dead_letter"
)

type Notification struct {
	ID          string               `json:"id"`
	BusinessID  string               `json:"businessId"`
	Type        NotificationType     `json:"type"`
	Category    NotificationCategory `json:"category"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Href        *string              `json:"href"`
	EntityType  *string              `json:"entityType"`
	EntityID    *string              `json:"entityId"`
	IsRead      bool                 `json:"isRead"`
	ReadAt      *time.Time           `json:"readAt"`
	CreatedAt   time.Time            `json:"createdAt"`
}

type NotificationPreferences struct {
	BusinessID              string     `json:"businessId"`
	EmailEnabled            bool       `json:"emailEnabled"`
	SMSEnabled              bool       `json:"smsEnabled"`
	WhatsAppEnabled         bool       `json:"whatsappEnabled"`
	PaymentRemindersEnabled bool       `json:"paymentRemindersEnabled"`
	StockAlertsEnabled      bool       `json:"stockAlertsEnabled"`
	OrderUpdatesEnabled     bool       `json:"orderUpdatesEnabled"`
	WeeklySummaryEnabled    bool       `json:"weeklySummaryEnabled"`
	NotificationEmail       *string    `json:"notificationEmail"`
	WhatsAppPhone           *string    `json:"whatsappPhone"`
	SMSPhone                *string    `json:"smsPhone"`
	WhatsAppOptedIn         bool       `json:"whatsappOptedIn"`
	WhatsAppOptedInAt       *time.Time `json:"whatsappOptedInAt"`
	UpdatedAt               time.Time  `json:"updatedAt"`
}

type UpdatePreferencesInput struct {
	EmailEnabled              *bool   `json:"emailEnabled"`
	SMSEnabled                *bool   `json:"smsEnabled"`
	WhatsAppEnabled           *bool   `json:"whatsappEnabled"`
	PaymentRemindersEnabled   *bool   `json:"paymentRemindersEnabled"`
	StockAlertsEnabled        *bool   `json:"stockAlertsEnabled"`
	OrderUpdatesEnabled       *bool   `json:"orderUpdatesEnabled"`
	WeeklySummaryEnabled      *bool   `json:"weeklySummaryEnabled"`
	NotificationEmail         *string `json:"notificationEmail"`
	NotificationEmailProvided bool    `json:"-"`
	WhatsAppPhone             *string `json:"whatsappPhone"`
	WhatsAppPhoneProvided     bool    `json:"-"`
	SMSPhone                  *string `json:"smsPhone"`
	SMSPhoneProvided          bool    `json:"-"`
	WhatsAppOptedIn           *bool   `json:"whatsappOptedIn"`
}

type NotificationDelivery struct {
	ID                string          `json:"id"`
	BusinessID        string          `json:"businessId"`
	OutboxEventID     *string         `json:"outboxEventId"`
	SourceType        string          `json:"sourceType"`
	SourceID          *string         `json:"sourceId"`
	Channel           DeliveryChannel `json:"channel"`
	Template          string          `json:"template"`
	DestinationMasked string          `json:"destinationMasked"`
	ConsentSource     string          `json:"consentSource"`
	Status            DeliveryStatus  `json:"status"`
	Provider          string          `json:"provider"`
	ProviderMessageID *string         `json:"providerMessageId"`
	Attempts          int             `json:"attempts"`
	LastError         *string         `json:"lastError"`
	SentAt            *time.Time      `json:"sentAt"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

type OutboxEventSummary struct {
	ID            string       `json:"id"`
	BusinessID    string       `json:"businessId"`
	AggregateType string       `json:"aggregateType"`
	AggregateID   string       `json:"aggregateId"`
	EventType     string       `json:"eventType"`
	Status        OutboxStatus `json:"status"`
	Attempts      int          `json:"attempts"`
	LastError     *string      `json:"lastError"`
	AvailableAt   time.Time    `json:"availableAt"`
	LockedAt      *time.Time   `json:"lockedAt"`
	ProcessedAt   *time.Time   `json:"processedAt"`
	CreatedAt     time.Time    `json:"createdAt"`
}

type ListNotificationsQuery struct {
	Category   string
	UnreadOnly bool
	Limit      int
	Cursor     string
}

type ListDeliveriesQuery struct {
	Channel string
	Status  string
	Limit   int
	Cursor  string
}

type ListOutboxQuery struct {
	Status    string
	EventType string
	Limit     int
	Cursor    string
}

type RequestMeta struct {
	IPAddress string
	UserAgent string
	RequestID string
}

func IsValidCategory(c NotificationCategory) bool {
	return c == CategoryInventory || c == CategoryPayments || c == CategoryOrders || c == CategorySystem
}

func IsValidChannel(c DeliveryChannel) bool {
	return c == ChannelEmail || c == ChannelWhatsApp || c == ChannelSMS
}

func IsValidDeliveryStatus(s DeliveryStatus) bool {
	return s == DeliveryPending || s == DeliverySent || s == DeliveryDelivered || s == DeliveryFailed || s == DeliverySuppressed
}

func IsValidOutboxStatus(s OutboxStatus) bool {
	return s == OutboxPending || s == OutboxProcessing || s == OutboxProcessed || s == OutboxDeadLetter
}

func DefaultPreferences(businessID string, now time.Time) *NotificationPreferences {
	return &NotificationPreferences{
		BusinessID:              businessID,
		EmailEnabled:            true,
		SMSEnabled:              false,
		WhatsAppEnabled:         false,
		PaymentRemindersEnabled: true,
		StockAlertsEnabled:      true,
		OrderUpdatesEnabled:     true,
		WeeklySummaryEnabled:    true,
		WhatsAppOptedIn:         false,
		UpdatedAt:               now.UTC(),
	}
}

func HashDestination(dest string) string {
	normalized := strings.ToLower(strings.TrimSpace(dest))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func MaskDestination(channel DeliveryChannel, dest string) string {
	trimmed := strings.TrimSpace(dest)
	if trimmed == "" {
		return "none"
	}
	if channel == ChannelEmail {
		parts := strings.SplitN(trimmed, "@", 2)
		if len(parts) != 2 {
			return "***"
		}
		local := parts[0]
		if len(local) <= 1 {
			return "*@" + parts[1]
		}
		return local[:1] + strings.Repeat("*", min(len(local)-1, 4)) + "@" + parts[1]
	}
	if len(trimmed) <= 4 {
		return strings.Repeat("*", len(trimmed))
	}
	return strings.Repeat("*", len(trimmed)-4) + trimmed[len(trimmed)-4:]
}
