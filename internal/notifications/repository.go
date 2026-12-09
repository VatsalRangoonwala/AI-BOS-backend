package notifications

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

type CreateNotificationInput struct {
	Type        NotificationType
	Category    NotificationCategory
	Title       string
	Description string
	Href        *string
	EntityType  *string
	EntityID    *string
	DedupKey    *string
}

func (r *Repository) CreateNotification(ctx context.Context, businessID string, input CreateNotificationInput) (*Notification, bool, error) {
	now := time.Now().UTC()
	id := uuid.NewString()

	var n Notification
	var typeStr, catStr string
	err := r.pool.QueryRow(ctx, `
		INSERT INTO notifications (
			id, business_id, type, category, title, description,
			href, entity_type, entity_id, dedup_key, is_read, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, FALSE, $11)
		ON CONFLICT (business_id, dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING
		RETURNING id, business_id, type, category, title, description, href, entity_type, entity_id, is_read, read_at, created_at
	`,
		id, businessID, string(input.Type), string(input.Category), input.Title, input.Description,
		input.Href, input.EntityType, input.EntityID, input.DedupKey, now,
	).Scan(
		&n.ID, &n.BusinessID, &typeStr, &catStr, &n.Title, &n.Description,
		&n.Href, &n.EntityType, &n.EntityID, &n.IsRead, &n.ReadAt, &n.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("insert notification: %w", err)
	}
	n.Type = NotificationType(typeStr)
	n.Category = NotificationCategory(catStr)
	return &n, true, nil
}

func (r *Repository) ListNotifications(ctx context.Context, businessID string, q ListNotificationsQuery) ([]Notification, int, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	var unreadCount int
	if err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM notifications
		WHERE business_id = $1 AND deleted_at IS NULL AND is_read = FALSE
	`, businessID).Scan(&unreadCount); err != nil {
		return nil, 0, "", fmt.Errorf("count unread notifications: %w", err)
	}

	cursorTime, cursorID := decodeCursor(q.Cursor)
	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT id, business_id, type, category, title, description, href, entity_type, entity_id, is_read, read_at, created_at
		FROM notifications
		WHERE business_id = $1 AND deleted_at IS NULL
	`)

	if q.Category != "" {
		args = append(args, q.Category)
		fmt.Fprintf(&qb, " AND category = $%d", len(args))
	}
	if q.UnreadOnly {
		qb.WriteString(" AND is_read = FALSE")
	}
	if !cursorTime.IsZero() && cursorID != "" {
		args = append(args, cursorTime, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (created_at, id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, 0, "", fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()

	list := make([]Notification, 0, limit)
	for rows.Next() {
		var n Notification
		var typeStr, catStr string
		if err := rows.Scan(
			&n.ID, &n.BusinessID, &typeStr, &catStr, &n.Title, &n.Description,
			&n.Href, &n.EntityType, &n.EntityID, &n.IsRead, &n.ReadAt, &n.CreatedAt,
		); err != nil {
			return nil, 0, "", fmt.Errorf("scan notification: %w", err)
		}
		n.Type = NotificationType(typeStr)
		n.Category = NotificationCategory(catStr)
		list = append(list, n)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, "", fmt.Errorf("iterate notifications: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return list, unreadCount, nextCursor, nil
}

func (r *Repository) UpdateNotificationReadState(ctx context.Context, businessID, notificationID, actorID string, isRead bool, meta RequestMeta) (*Notification, error) {
	now := time.Now().UTC()
	var readAt *time.Time
	if isRead {
		readAt = &now
	}

	var n Notification
	var typeStr, catStr string
	err := r.pool.QueryRow(ctx, `
		UPDATE notifications
		SET is_read = $1, read_at = $2
		WHERE id = $3 AND business_id = $4 AND deleted_at IS NULL
		RETURNING id, business_id, type, category, title, description, href, entity_type, entity_id, is_read, read_at, created_at
	`, isRead, readAt, notificationID, businessID).Scan(
		&n.ID, &n.BusinessID, &typeStr, &catStr, &n.Title, &n.Description,
		&n.Href, &n.EntityType, &n.EntityID, &n.IsRead, &n.ReadAt, &n.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotificationNotFound
		}
		return nil, fmt.Errorf("update notification read state: %w", err)
	}
	n.Type = NotificationType(typeStr)
	n.Category = NotificationCategory(catStr)

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	_ = audit.LogWith(ctx, r.pool, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "notification.updated",
		AggregateType: "notification",
		AggregateID:   &n.ID,
		Metadata:      map[string]any{"isRead": isRead},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	})
	return &n, nil
}

func (r *Repository) MarkAllNotificationsRead(ctx context.Context, businessID, actorID string, category *NotificationCategory, meta RequestMeta) (int, error) {
	now := time.Now().UTC()
	var (
		tagAffected int64
		err         error
	)
	if category != nil && *category != "" {
		tag, qErr := r.pool.Exec(ctx, `
			UPDATE notifications
			SET is_read = TRUE, read_at = $1
			WHERE business_id = $2 AND category = $3 AND deleted_at IS NULL AND is_read = FALSE
		`, now, businessID, string(*category))
		err = qErr
		tagAffected = tag.RowsAffected()
	} else {
		tag, qErr := r.pool.Exec(ctx, `
			UPDATE notifications
			SET is_read = TRUE, read_at = $1
			WHERE business_id = $2 AND deleted_at IS NULL AND is_read = FALSE
		`, now, businessID)
		err = qErr
		tagAffected = tag.RowsAffected()
	}
	if err != nil {
		return 0, fmt.Errorf("mark all notifications read: %w", err)
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	_ = audit.LogWith(ctx, r.pool, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "notification.read_all",
		AggregateType: "notification",
		Metadata:      map[string]any{"updatedCount": tagAffected, "category": category},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	})
	return int(tagAffected), nil
}

func (r *Repository) DeleteNotification(ctx context.Context, businessID, notificationID, actorID string, meta RequestMeta) error {
	now := time.Now().UTC()
	tag, err := r.pool.Exec(ctx, `
		UPDATE notifications
		SET deleted_at = $1
		WHERE id = $2 AND business_id = $3 AND deleted_at IS NULL
	`, now, notificationID, businessID)
	if err != nil {
		return fmt.Errorf("delete notification: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotificationNotFound
	}

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	_ = audit.LogWith(ctx, r.pool, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "notification.deleted",
		AggregateType: "notification",
		AggregateID:   &notificationID,
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	})
	return nil
}

func (r *Repository) GetPreferences(ctx context.Context, businessID string) (*NotificationPreferences, error) {
	var p NotificationPreferences
	err := r.pool.QueryRow(ctx, `
		SELECT
			business_id, email_enabled, sms_enabled, whatsapp_enabled,
			payment_reminders_enabled, stock_alerts_enabled, order_updates_enabled, weekly_summary_enabled,
			notification_email, whatsapp_phone, sms_phone, whatsapp_opted_in, whatsapp_opted_in_at, updated_at
		FROM notification_preferences
		WHERE business_id = $1
	`, businessID).Scan(
		&p.BusinessID, &p.EmailEnabled, &p.SMSEnabled, &p.WhatsAppEnabled,
		&p.PaymentRemindersEnabled, &p.StockAlertsEnabled, &p.OrderUpdatesEnabled, &p.WeeklySummaryEnabled,
		&p.NotificationEmail, &p.WhatsAppPhone, &p.SMSPhone, &p.WhatsAppOptedIn, &p.WhatsAppOptedInAt, &p.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DefaultPreferences(businessID, time.Now().UTC()), nil
		}
		return nil, fmt.Errorf("fetch notification preferences: %w", err)
	}
	return &p, nil
}

func (r *Repository) UpdatePreferences(ctx context.Context, businessID, actorID string, input UpdatePreferencesInput, meta RequestMeta) (*NotificationPreferences, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin update notification preferences tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	now := time.Now().UTC()
	cur := DefaultPreferences(businessID, now)

	var existing NotificationPreferences
	err = tx.QueryRow(ctx, `
		SELECT
			business_id, email_enabled, sms_enabled, whatsapp_enabled,
			payment_reminders_enabled, stock_alerts_enabled, order_updates_enabled, weekly_summary_enabled,
			notification_email, whatsapp_phone, sms_phone, whatsapp_opted_in, whatsapp_opted_in_at, updated_at
		FROM notification_preferences
		WHERE business_id = $1
		FOR UPDATE
	`, businessID).Scan(
		&existing.BusinessID, &existing.EmailEnabled, &existing.SMSEnabled, &existing.WhatsAppEnabled,
		&existing.PaymentRemindersEnabled, &existing.StockAlertsEnabled, &existing.OrderUpdatesEnabled, &existing.WeeklySummaryEnabled,
		&existing.NotificationEmail, &existing.WhatsAppPhone, &existing.SMSPhone, &existing.WhatsAppOptedIn, &existing.WhatsAppOptedInAt, &existing.UpdatedAt,
	)
	if err == nil {
		cur = &existing
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("lock notification preferences: %w", err)
	}

	if input.EmailEnabled != nil {
		cur.EmailEnabled = *input.EmailEnabled
	}
	if input.SMSEnabled != nil {
		cur.SMSEnabled = *input.SMSEnabled
	}
	if input.WhatsAppEnabled != nil {
		cur.WhatsAppEnabled = *input.WhatsAppEnabled
	}
	if input.PaymentRemindersEnabled != nil {
		cur.PaymentRemindersEnabled = *input.PaymentRemindersEnabled
	}
	if input.StockAlertsEnabled != nil {
		cur.StockAlertsEnabled = *input.StockAlertsEnabled
	}
	if input.OrderUpdatesEnabled != nil {
		cur.OrderUpdatesEnabled = *input.OrderUpdatesEnabled
	}
	if input.WeeklySummaryEnabled != nil {
		cur.WeeklySummaryEnabled = *input.WeeklySummaryEnabled
	}
	if input.NotificationEmailProvided {
		cur.NotificationEmail = input.NotificationEmail
	}
	if input.WhatsAppPhoneProvided {
		cur.WhatsAppPhone = input.WhatsAppPhone
	}
	if input.SMSPhoneProvided {
		cur.SMSPhone = input.SMSPhone
	}
	if input.WhatsAppOptedIn != nil {
		if *input.WhatsAppOptedIn && !cur.WhatsAppOptedIn {
			cur.WhatsAppOptedInAt = &now
		} else if !*input.WhatsAppOptedIn {
			cur.WhatsAppOptedInAt = nil
		}
		cur.WhatsAppOptedIn = *input.WhatsAppOptedIn
	}
	cur.UpdatedAt = now

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO notification_preferences (
			business_id, email_enabled, sms_enabled, whatsapp_enabled,
			payment_reminders_enabled, stock_alerts_enabled, order_updates_enabled, weekly_summary_enabled,
			notification_email, whatsapp_phone, sms_phone, whatsapp_opted_in, whatsapp_opted_in_at,
			updated_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $15)
		ON CONFLICT (business_id) DO UPDATE SET
			email_enabled = EXCLUDED.email_enabled,
			sms_enabled = EXCLUDED.sms_enabled,
			whatsapp_enabled = EXCLUDED.whatsapp_enabled,
			payment_reminders_enabled = EXCLUDED.payment_reminders_enabled,
			stock_alerts_enabled = EXCLUDED.stock_alerts_enabled,
			order_updates_enabled = EXCLUDED.order_updates_enabled,
			weekly_summary_enabled = EXCLUDED.weekly_summary_enabled,
			notification_email = EXCLUDED.notification_email,
			whatsapp_phone = EXCLUDED.whatsapp_phone,
			sms_phone = EXCLUDED.sms_phone,
			whatsapp_opted_in = EXCLUDED.whatsapp_opted_in,
			whatsapp_opted_in_at = EXCLUDED.whatsapp_opted_in_at,
			updated_by = EXCLUDED.updated_by,
			updated_at = EXCLUDED.updated_at
	`,
		businessID, cur.EmailEnabled, cur.SMSEnabled, cur.WhatsAppEnabled,
		cur.PaymentRemindersEnabled, cur.StockAlertsEnabled, cur.OrderUpdatesEnabled, cur.WeeklySummaryEnabled,
		cur.NotificationEmail, cur.WhatsAppPhone, cur.SMSPhone, cur.WhatsAppOptedIn, cur.WhatsAppOptedInAt,
		actorPtr, now,
	)
	if err != nil {
		return nil, fmt.Errorf("upsert notification preferences: %w", err)
	}

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "notification_preferences.updated",
		AggregateType: "notification_preferences",
		AggregateID:   &businessID,
		Metadata: map[string]any{
			"emailEnabled":            cur.EmailEnabled,
			"smsEnabled":              cur.SMSEnabled,
			"whatsappEnabled":         cur.WhatsAppEnabled,
			"whatsappOptedIn":         cur.WhatsAppOptedIn,
			"paymentRemindersEnabled": cur.PaymentRemindersEnabled,
			"stockAlertsEnabled":      cur.StockAlertsEnabled,
			"orderUpdatesEnabled":     cur.OrderUpdatesEnabled,
			"weeklySummaryEnabled":    cur.WeeklySummaryEnabled,
		},
		RequestID: meta.RequestID,
		IPAddress: meta.IPAddress,
		UserAgent: meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit notification preferences: %w", err)
	}
	return cur, nil
}

func (r *Repository) ListDeliveries(ctx context.Context, businessID string, q ListDeliveriesQuery) ([]NotificationDelivery, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorTime, cursorID := decodeCursor(q.Cursor)
	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT
			id, business_id, outbox_event_id, source_type, source_id,
			channel, template, destination_masked, consent_source, status,
			provider, provider_message_id, attempts, last_error, sent_at,
			created_at, updated_at
		FROM notification_deliveries
		WHERE business_id = $1
	`)

	if q.Channel != "" {
		args = append(args, q.Channel)
		fmt.Fprintf(&qb, " AND channel = $%d", len(args))
	}
	if q.Status != "" {
		args = append(args, q.Status)
		fmt.Fprintf(&qb, " AND status = $%d", len(args))
	}
	if !cursorTime.IsZero() && cursorID != "" {
		args = append(args, cursorTime, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (created_at, id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list notification deliveries: %w", err)
	}
	defer rows.Close()

	list := make([]NotificationDelivery, 0, limit)
	for rows.Next() {
		var d NotificationDelivery
		var channelStr, statusStr string
		if err := rows.Scan(
			&d.ID, &d.BusinessID, &d.OutboxEventID, &d.SourceType, &d.SourceID,
			&channelStr, &d.Template, &d.DestinationMasked, &d.ConsentSource, &statusStr,
			&d.Provider, &d.ProviderMessageID, &d.Attempts, &d.LastError, &d.SentAt,
			&d.CreatedAt, &d.UpdatedAt,
		); err != nil {
			return nil, "", fmt.Errorf("scan notification delivery: %w", err)
		}
		d.Channel = DeliveryChannel(channelStr)
		d.Status = DeliveryStatus(statusStr)
		list = append(list, d)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate notification deliveries: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return list, nextCursor, nil
}

func (r *Repository) ListOutboxEvents(ctx context.Context, businessID string, q ListOutboxQuery) ([]OutboxEventSummary, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	cursorTime, cursorID := decodeCursor(q.Cursor)
	args := []any{businessID}
	qb := strings.Builder{}
	qb.WriteString(`
		SELECT id, business_id, aggregate_type, aggregate_id, event_type, status, attempts, last_error, available_at, locked_at, processed_at, created_at
		FROM outbox_events
		WHERE business_id = $1
	`)

	if q.Status != "" {
		args = append(args, q.Status)
		fmt.Fprintf(&qb, " AND status = $%d", len(args))
	}
	if q.EventType != "" {
		args = append(args, q.EventType)
		fmt.Fprintf(&qb, " AND event_type = $%d", len(args))
	}
	if !cursorTime.IsZero() && cursorID != "" {
		args = append(args, cursorTime, cursorID)
		idx := len(args)
		fmt.Fprintf(&qb, " AND (created_at, id) < ($%d, $%d)", idx-1, idx)
	}

	args = append(args, limit+1)
	fmt.Fprintf(&qb, " ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := r.pool.Query(ctx, qb.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list outbox events: %w", err)
	}
	defer rows.Close()

	list := make([]OutboxEventSummary, 0, limit)
	for rows.Next() {
		var ev OutboxEventSummary
		var statusStr string
		if err := rows.Scan(
			&ev.ID, &ev.BusinessID, &ev.AggregateType, &ev.AggregateID, &ev.EventType,
			&statusStr, &ev.Attempts, &ev.LastError, &ev.AvailableAt, &ev.LockedAt, &ev.ProcessedAt, &ev.CreatedAt,
		); err != nil {
			return nil, "", fmt.Errorf("scan outbox event: %w", err)
		}
		ev.Status = OutboxStatus(statusStr)
		list = append(list, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate outbox events: %w", err)
	}

	nextCursor := ""
	if len(list) > limit {
		last := list[limit-1]
		list = list[:limit]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return list, nextCursor, nil
}

func (r *Repository) ReplayOutboxEvent(ctx context.Context, businessID, eventID, actorID string, meta RequestMeta) (*OutboxEventSummary, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin replay outbox tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var ev OutboxEventSummary
	var statusStr string
	err = tx.QueryRow(ctx, `
		SELECT id, business_id, aggregate_type, aggregate_id, event_type, status, attempts, last_error, available_at, locked_at, processed_at, created_at
		FROM outbox_events
		WHERE id = $1 AND business_id = $2
		FOR UPDATE
	`, eventID, businessID).Scan(
		&ev.ID, &ev.BusinessID, &ev.AggregateType, &ev.AggregateID, &ev.EventType,
		&statusStr, &ev.Attempts, &ev.LastError, &ev.AvailableAt, &ev.LockedAt, &ev.ProcessedAt, &ev.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOutboxEventNotFound
		}
		return nil, fmt.Errorf("lock outbox event: %w", err)
	}
	ev.Status = OutboxStatus(statusStr)
	if ev.Status == OutboxProcessed || ev.Status == OutboxProcessing {
		return nil, ErrInvalidOutboxState
	}

	now := time.Now().UTC()
	err = tx.QueryRow(ctx, `
		UPDATE outbox_events
		SET status = 'pending',
		    attempts = 0,
		    last_error = NULL,
		    available_at = $1,
		    locked_at = NULL,
		    processed_at = NULL
		WHERE id = $2 AND business_id = $3
		RETURNING id, business_id, aggregate_type, aggregate_id, event_type, status, attempts, last_error, available_at, locked_at, processed_at, created_at
	`, now, eventID, businessID).Scan(
		&ev.ID, &ev.BusinessID, &ev.AggregateType, &ev.AggregateID, &ev.EventType,
		&statusStr, &ev.Attempts, &ev.LastError, &ev.AvailableAt, &ev.LockedAt, &ev.ProcessedAt, &ev.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("reset outbox event for replay: %w", err)
	}
	ev.Status = OutboxStatus(statusStr)

	var actorPtr *string
	if actorID != "" {
		actorPtr = &actorID
	}
	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &businessID,
		UserID:        actorPtr,
		Action:        "outbox_event.replayed",
		AggregateType: "outbox_event",
		AggregateID:   &ev.ID,
		Metadata:      map[string]any{"eventType": ev.EventType, "aggregateId": ev.AggregateID},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit replay outbox event: %w", err)
	}
	return &ev, nil
}

type DeliveryCheck struct {
	AlreadySent bool
}

func (r *Repository) CheckDeliverySent(ctx context.Context, businessID, idempotencyKey string) (bool, error) {
	var status string
	err := r.pool.QueryRow(ctx, `
		SELECT status
		FROM notification_deliveries
		WHERE business_id = $1 AND idempotency_key = $2
	`, businessID, idempotencyKey).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("check delivery idempotency: %w", err)
	}
	return status == string(DeliverySent) || status == string(DeliveryDelivered) || status == string(DeliverySuppressed), nil
}

type RecordDeliveryInput struct {
	BusinessID        string
	OutboxEventID     *string
	SourceType        string
	SourceID          *string
	Channel           DeliveryChannel
	Template          string
	Destination       string
	ConsentSource     string
	Status            DeliveryStatus
	Provider          string
	ProviderMessageID *string
	LastError         *string
	IdempotencyKey    string
	SentAt            *time.Time
}

func (r *Repository) UpsertDeliveryLog(ctx context.Context, in RecordDeliveryInput) error {
	now := time.Now().UTC()
	var errMsg *string
	if in.LastError != nil {
		trimmed := *in.LastError
		if len(trimmed) > 500 {
			trimmed = trimmed[:500]
		}
		errMsg = &trimmed
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO notification_deliveries (
			id, business_id, outbox_event_id, source_type, source_id,
			channel, template, destination_masked, destination_hash, consent_source,
			status, provider, provider_message_id, attempts, last_error, idempotency_key,
			sent_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13, 1, $14, $15,
			$16, $17, $17
		)
		ON CONFLICT (business_id, idempotency_key) DO UPDATE SET
			outbox_event_id = EXCLUDED.outbox_event_id,
			status = EXCLUDED.status,
			provider = EXCLUDED.provider,
			provider_message_id = COALESCE(EXCLUDED.provider_message_id, notification_deliveries.provider_message_id),
			attempts = notification_deliveries.attempts + 1,
			last_error = EXCLUDED.last_error,
			sent_at = COALESCE(EXCLUDED.sent_at, notification_deliveries.sent_at),
			updated_at = EXCLUDED.updated_at
	`,
		uuid.NewString(), in.BusinessID, in.OutboxEventID, in.SourceType, in.SourceID,
		string(in.Channel), in.Template, MaskDestination(in.Channel, in.Destination), HashDestination(in.Destination), in.ConsentSource,
		string(in.Status), in.Provider, in.ProviderMessageID, errMsg, in.IdempotencyKey,
		in.SentAt, now,
	)
	if err != nil {
		return fmt.Errorf("upsert notification delivery: %w", err)
	}
	return nil
}

type BusinessOwnerInfo struct {
	BusinessName string
	OwnerEmail   *string
}

func (r *Repository) GetBusinessOwnerInfo(ctx context.Context, businessID string) (BusinessOwnerInfo, error) {
	var info BusinessOwnerInfo
	err := r.pool.QueryRow(ctx, `
		SELECT b.name, u.email
		FROM businesses b
		LEFT JOIN memberships m ON m.business_id = b.id AND m.role = 'owner' AND m.status = 'active'
		LEFT JOIN users u ON u.id = m.user_id
		WHERE b.id = $1
		ORDER BY m.created_at ASC
		LIMIT 1
	`, businessID).Scan(&info.BusinessName, &info.OwnerEmail)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BusinessOwnerInfo{BusinessName: "AI-BOS Business"}, nil
		}
		return BusinessOwnerInfo{}, fmt.Errorf("fetch business owner info: %w", err)
	}
	return info, nil
}

type CustomerContact struct {
	Name  string
	Email *string
	Phone *string
}

func (r *Repository) GetCustomerContact(ctx context.Context, businessID, customerID string) (CustomerContact, error) {
	var c CustomerContact
	err := r.pool.QueryRow(ctx, `
		SELECT name, email, phone
		FROM customers
		WHERE id = $1 AND business_id = $2
	`, customerID, businessID).Scan(&c.Name, &c.Email, &c.Phone)
	if err != nil {
		return CustomerContact{}, err
	}
	return c, nil
}

type ShareInvoiceContext struct {
	InvoiceNumber  string
	CustomerID     string
	CustomerName   string
	CustomerEmail  *string
	CustomerPhone  *string
	BusinessName   string
	TotalMinor     int64
	BalanceDue     int64
	Currency       string
	DueDate        time.Time
	ShareToken     *string
	DeliveryStatus string
}

func (r *Repository) GetInvoiceShareContext(ctx context.Context, businessID, invoiceID string) (*ShareInvoiceContext, error) {
	var out ShareInvoiceContext
	err := r.pool.QueryRow(ctx, `
		SELECT
			i.invoice_number, i.customer_id, COALESCE(c.name, 'Customer'), c.email, c.phone,
			b.name, i.total_minor, i.balance_due_minor, i.currency, i.due_date, i.share_token, i.delivery_status
		FROM invoices i
		INNER JOIN businesses b ON b.id = i.business_id
		LEFT JOIN customers c ON c.id = i.customer_id AND c.business_id = i.business_id
		WHERE i.id = $1 AND i.business_id = $2
	`, invoiceID, businessID).Scan(
		&out.InvoiceNumber, &out.CustomerID, &out.CustomerName, &out.CustomerEmail, &out.CustomerPhone,
		&out.BusinessName, &out.TotalMinor, &out.BalanceDue, &out.Currency, &out.DueDate, &out.ShareToken, &out.DeliveryStatus,
	)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (r *Repository) UpdateInvoiceDeliveryStatus(ctx context.Context, businessID, invoiceID, status string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE invoices
		SET delivery_status = $1, updated_at = NOW()
		WHERE id = $2 AND business_id = $3
	`, status, invoiceID, businessID)
	return err
}

type ReminderDispatchContext struct {
	ReminderID      string
	BusinessName    string
	CustomerID      string
	CustomerName    string
	CustomerEmail   *string
	CustomerPhone   *string
	InvoiceID       string
	InvoiceNumber   string
	InvoiceStatus   string
	BalanceDueMinor int64
	Currency        string
	DueDate         time.Time
	Channel         DeliveryChannel
	CurrentStatus   string
	Message         string
}

func (r *Repository) LoadReminderDispatchContext(ctx context.Context, businessID, reminderID string) (*ReminderDispatchContext, error) {
	var out ReminderDispatchContext
	var chStr string
	err := r.pool.QueryRow(ctx, `
		SELECT
			r.id, b.name, r.customer_id, COALESCE(c.name, 'Customer'), c.email, c.phone,
			r.invoice_id, i.invoice_number, i.status, i.balance_due_minor, i.currency, i.due_date,
			r.channel, r.status, r.message
		FROM payment_reminders r
		INNER JOIN businesses b ON b.id = r.business_id
		INNER JOIN invoices i ON i.id = r.invoice_id AND i.business_id = r.business_id
		LEFT JOIN customers c ON c.id = r.customer_id AND c.business_id = r.business_id
		WHERE r.id = $1 AND r.business_id = $2
	`, reminderID, businessID).Scan(
		&out.ReminderID, &out.BusinessName, &out.CustomerID, &out.CustomerName, &out.CustomerEmail, &out.CustomerPhone,
		&out.InvoiceID, &out.InvoiceNumber, &out.InvoiceStatus, &out.BalanceDueMinor, &out.Currency, &out.DueDate,
		&chStr, &out.CurrentStatus, &out.Message,
	)
	if err != nil {
		return nil, err
	}
	out.Channel = DeliveryChannel(chStr)
	return &out, nil
}

func (r *Repository) UpdateReminderStatus(ctx context.Context, businessID, reminderID, status string, outstandingMinor *int64, sentAt *time.Time) error {
	if outstandingMinor != nil && sentAt != nil {
		_, err := r.pool.Exec(ctx, `
			UPDATE payment_reminders
			SET status = $1, outstanding_minor = $2, last_sent_at = $3, updated_at = NOW()
			WHERE id = $4 AND business_id = $5
		`, status, *outstandingMinor, *sentAt, reminderID, businessID)
		return err
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE payment_reminders
		SET status = $1, updated_at = NOW()
		WHERE id = $2 AND business_id = $3
	`, status, reminderID, businessID)
	return err
}

func encodeCursor(ts time.Time, id string) string {
	raw := fmt.Sprintf("%s#%s", ts.UTC().Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cursor string) (time.Time, string) {
	if cursor == "" {
		return time.Time{}, ""
	}
	decoded, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, ""
	}
	parts := strings.Split(string(decoded), "#")
	if len(parts) != 2 {
		return time.Time{}, ""
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, ""
	}
	return ts, parts[1]
}
