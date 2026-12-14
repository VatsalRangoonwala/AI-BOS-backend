-- +goose Up
CREATE TABLE IF NOT EXISTS plans (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plan_key VARCHAR(30) NOT NULL UNIQUE,
    name VARCHAR(80) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    billing_interval VARCHAR(20) NOT NULL DEFAULT 'month' CHECK (billing_interval IN ('none', 'month', 'year')),
    price_minor BIGINT NOT NULL DEFAULT 0 CHECK (price_minor >= 0),
    currency VARCHAR(3) NOT NULL DEFAULT 'INR',
    provider VARCHAR(30) NOT NULL DEFAULT 'razorpay' CHECK (provider IN ('internal', 'razorpay')),
    provider_plan_id VARCHAR(120),
    entitlements JSONB NOT NULL DEFAULT '{}',
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    sort_order INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO plans (
    plan_key, name, description, billing_interval, price_minor, currency, provider, provider_plan_id, entitlements, is_active, sort_order
) VALUES
(
    'free',
    'Free',
    'Starter plan with limited monthly invoices, team seats, and AI assistant actions.',
    'none',
    0,
    'INR',
    'internal',
    NULL,
    '{"monthlyInvoicesLimit":25,"monthlyAiActionsLimit":25,"maxTeamMembers":2,"monthlyWhatsappLimit":5,"whatsappEnabled":true,"aiReportsEnabled":false,"advancedAnalyticsEnabled":true,"teamManagementEnabled":false}'::jsonb,
    TRUE,
    1
),
(
    'pro',
    'Pro',
    'Growing businesses with unlimited invoices, AI reporting, and expanded team & messaging limits.',
    'month',
    49900,
    'INR',
    'razorpay',
    NULL,
    '{"monthlyInvoicesLimit":-1,"monthlyAiActionsLimit":200,"maxTeamMembers":5,"monthlyWhatsappLimit":100,"whatsappEnabled":true,"aiReportsEnabled":true,"advancedAnalyticsEnabled":true,"teamManagementEnabled":true}'::jsonb,
    TRUE,
    2
),
(
    'premium',
    'Premium',
    'Full-scale workspace with unlimited invoices, WhatsApp messaging, team management, and highest AI capacity.',
    'month',
    149900,
    'INR',
    'razorpay',
    NULL,
    '{"monthlyInvoicesLimit":-1,"monthlyAiActionsLimit":1000,"maxTeamMembers":-1,"monthlyWhatsappLimit":-1,"whatsappEnabled":true,"aiReportsEnabled":true,"advancedAnalyticsEnabled":true,"teamManagementEnabled":true}'::jsonb,
    TRUE,
    3
)
ON CONFLICT (plan_key) DO NOTHING;

CREATE TABLE IF NOT EXISTS subscriptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    plan_id UUID NOT NULL REFERENCES plans(id) ON DELETE RESTRICT,
    plan_key VARCHAR(30) NOT NULL,
    provider VARCHAR(30) NOT NULL DEFAULT 'razorpay' CHECK (provider IN ('internal', 'razorpay')),
    provider_customer_id VARCHAR(120),
    provider_subscription_id VARCHAR(120),
    provider_payment_id VARCHAR(120),
    checkout_url TEXT,
    status VARCHAR(30) NOT NULL CHECK (status IN (
        'created',
        'authenticated',
        'active',
        'pending',
        'halted',
        'cancelled',
        'completed',
        'expired'
    )),
    total_count INT NOT NULL DEFAULT 12 CHECK (total_count >= 0),
    paid_count INT NOT NULL DEFAULT 0 CHECK (paid_count >= 0),
    current_period_start TIMESTAMPTZ,
    current_period_end TIMESTAMPTZ,
    cancel_at_period_end BOOLEAN NOT NULL DEFAULT FALSE,
    cancelled_at TIMESTAMPTZ,
    last_webhook_event_at TIMESTAMPTZ,
    last_reconciled_at TIMESTAMPTZ,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    metadata JSONB NOT NULL DEFAULT '{}',
    version INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_subscriptions_business_live
    ON subscriptions (business_id)
    WHERE status IN ('authenticated', 'active', 'pending', 'halted');

CREATE UNIQUE INDEX IF NOT EXISTS uq_subscriptions_provider_id
    ON subscriptions (provider, provider_subscription_id)
    WHERE provider_subscription_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_subscriptions_business_created
    ON subscriptions (business_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_subscriptions_reconcile
    ON subscriptions (provider, status, updated_at)
    WHERE provider = 'razorpay' AND status IN ('created', 'authenticated', 'active', 'pending', 'halted');

INSERT INTO subscriptions (
    business_id, plan_id, plan_key, provider, status, total_count, paid_count, current_period_start
)
SELECT
    b.id,
    p.id,
    p.plan_key,
    'internal',
    'active',
    0,
    0,
    NOW()
FROM businesses b
CROSS JOIN plans p
WHERE p.plan_key = 'free'
  AND NOT EXISTS (
      SELECT 1
      FROM subscriptions s
      WHERE s.business_id = b.id
        AND s.status IN ('authenticated', 'active', 'pending', 'halted')
  );

CREATE TABLE IF NOT EXISTS usage_counters (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    metric VARCHAR(60) NOT NULL,
    period_key VARCHAR(16) NOT NULL,
    consumed INT NOT NULL DEFAULT 0 CHECK (consumed >= 0),
    limit_snapshot INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_usage_counters_business_metric_period UNIQUE (business_id, metric, period_key)
);

CREATE INDEX IF NOT EXISTS idx_usage_counters_business_period
    ON usage_counters (business_id, period_key, metric);

CREATE TABLE IF NOT EXISTS webhook_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider VARCHAR(30) NOT NULL,
    external_event_id VARCHAR(160) NOT NULL,
    event_type VARCHAR(100) NOT NULL,
    business_id UUID REFERENCES businesses(id) ON DELETE SET NULL,
    subscription_id UUID REFERENCES subscriptions(id) ON DELETE SET NULL,
    raw_payload_hash VARCHAR(64) NOT NULL,
    payload JSONB NOT NULL DEFAULT '{}',
    event_created_at TIMESTAMPTZ,
    status VARCHAR(30) NOT NULL DEFAULT 'received' CHECK (status IN ('received', 'processed', 'ignored', 'failed')),
    error_message TEXT,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at TIMESTAMPTZ,
    CONSTRAINT uq_webhook_events_provider_event UNIQUE (provider, external_event_id)
);

CREATE INDEX IF NOT EXISTS idx_webhook_events_business_received
    ON webhook_events (business_id, received_at DESC);

-- +goose Down
DROP TABLE IF EXISTS webhook_events;
DROP TABLE IF EXISTS usage_counters;
DROP TABLE IF EXISTS subscriptions;
DROP TABLE IF EXISTS plans;
