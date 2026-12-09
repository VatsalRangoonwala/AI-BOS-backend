-- +goose Up
CREATE INDEX IF NOT EXISTS idx_invoices_business_analytics_issued
    ON invoices (business_id, issued_at DESC, invoice_date DESC)
    WHERE status NOT IN ('draft', 'cancelled');

CREATE INDEX IF NOT EXISTS idx_payments_business_analytics_completed
    ON payments (business_id, received_at DESC)
    WHERE status = 'completed';

CREATE INDEX IF NOT EXISTS idx_stock_movements_business_type_occurred
    ON stock_movements (business_id, movement_type, occurred_at DESC);

CREATE INDEX IF NOT EXISTS idx_customers_business_active_created
    ON customers (business_id, created_at DESC)
    WHERE archived_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_business_status_created
    ON outbox_events (business_id, status, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    type VARCHAR(50) NOT NULL CHECK (type IN (
        'low_stock_alert',
        'payment_received',
        'payment_overdue',
        'invoice_viewed',
        'order_updated',
        'subscription_alert',
        'team_activity',
        'ai_recommendation'
    )),
    category VARCHAR(30) NOT NULL CHECK (category IN ('inventory', 'payments', 'orders', 'system')),
    title VARCHAR(200) NOT NULL,
    description TEXT NOT NULL,
    href VARCHAR(255),
    entity_type VARCHAR(50),
    entity_id UUID,
    dedup_key VARCHAR(160),
    is_read BOOLEAN NOT NULL DEFAULT FALSE,
    read_at TIMESTAMPTZ,
    deleted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_notifications_business_dedup
    ON notifications (business_id, dedup_key)
    WHERE dedup_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_notifications_business_feed
    ON notifications (business_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_notifications_business_unread
    ON notifications (business_id, category, created_at DESC)
    WHERE deleted_at IS NULL AND is_read = FALSE;

CREATE TABLE IF NOT EXISTS notification_preferences (
    business_id UUID PRIMARY KEY REFERENCES businesses(id) ON DELETE CASCADE,
    email_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    sms_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    whatsapp_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    payment_reminders_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    stock_alerts_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    order_updates_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    weekly_summary_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    notification_email VARCHAR(255),
    whatsapp_phone VARCHAR(30),
    sms_phone VARCHAR(30),
    whatsapp_opted_in BOOLEAN NOT NULL DEFAULT FALSE,
    whatsapp_opted_in_at TIMESTAMPTZ,
    updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS notification_deliveries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    outbox_event_id UUID REFERENCES outbox_events(id) ON DELETE SET NULL,
    source_type VARCHAR(50) NOT NULL,
    source_id UUID,
    channel VARCHAR(20) NOT NULL CHECK (channel IN ('email', 'sms', 'whatsapp')),
    template VARCHAR(80) NOT NULL,
    destination_masked VARCHAR(255) NOT NULL,
    destination_hash VARCHAR(64) NOT NULL,
    consent_source VARCHAR(80) NOT NULL,
    status VARCHAR(30) NOT NULL CHECK (status IN ('pending', 'sent', 'delivered', 'failed', 'suppressed')),
    provider VARCHAR(40) NOT NULL,
    provider_message_id VARCHAR(150),
    attempts INT NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    last_error TEXT,
    idempotency_key VARCHAR(160) NOT NULL,
    sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_notification_deliveries_idem UNIQUE (business_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_business_created
    ON notification_deliveries (business_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_status
    ON notification_deliveries (business_id, channel, status, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS notification_deliveries;
DROP TABLE IF EXISTS notification_preferences;
DROP TABLE IF EXISTS notifications;
DROP INDEX IF EXISTS idx_outbox_business_status_created;
DROP INDEX IF EXISTS idx_customers_business_active_created;
DROP INDEX IF EXISTS idx_stock_movements_business_type_occurred;
DROP INDEX IF EXISTS idx_payments_business_analytics_completed;
DROP INDEX IF EXISTS idx_invoices_business_analytics_issued;
