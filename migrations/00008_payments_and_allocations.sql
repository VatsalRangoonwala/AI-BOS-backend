-- +goose Up
ALTER TABLE businesses ADD COLUMN IF NOT EXISTS payment_prefix VARCHAR(10) NOT NULL DEFAULT 'PAY-';
ALTER TABLE businesses ADD COLUMN IF NOT EXISTS payment_sequence INT NOT NULL DEFAULT 1001;

CREATE TABLE IF NOT EXISTS payments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    customer_id UUID NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
    payment_number VARCHAR(32) NOT NULL,
    method VARCHAR(30) NOT NULL CHECK (method IN ('cash', 'upi', 'card', 'bank_transfer', 'other')),
    status VARCHAR(30) NOT NULL DEFAULT 'completed' CHECK (status IN ('pending', 'completed', 'failed', 'refunded')),
    amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
    allocated_minor BIGINT NOT NULL DEFAULT 0 CHECK (allocated_minor >= 0 AND allocated_minor <= amount_minor),
    currency VARCHAR(3) NOT NULL DEFAULT 'INR',
    reference VARCHAR(80),
    notes TEXT,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    idempotency_key VARCHAR(128),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    version INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_payments_business_number UNIQUE (business_id, payment_number)
);

CREATE INDEX IF NOT EXISTS idx_payments_business_received ON payments (business_id, received_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_payments_business_customer ON payments (business_id, customer_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_payments_business_unallocated ON payments (business_id, customer_id) WHERE status = 'completed' AND allocated_minor < amount_minor;

CREATE TABLE IF NOT EXISTS payment_allocations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    payment_id UUID NOT NULL REFERENCES payments(id) ON DELETE CASCADE,
    invoice_id UUID NOT NULL REFERENCES invoices(id) ON DELETE RESTRICT,
    amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_payment_allocations_pair UNIQUE (payment_id, invoice_id)
);

CREATE INDEX IF NOT EXISTS idx_payment_allocations_payment ON payment_allocations (business_id, payment_id);
CREATE INDEX IF NOT EXISTS idx_payment_allocations_invoice ON payment_allocations (business_id, invoice_id);

CREATE TABLE IF NOT EXISTS payment_reminders (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    customer_id UUID NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
    invoice_id UUID NOT NULL REFERENCES invoices(id) ON DELETE CASCADE,
    channel VARCHAR(20) NOT NULL CHECK (channel IN ('email', 'sms', 'whatsapp')),
    status VARCHAR(20) NOT NULL CHECK (status IN ('draft', 'scheduled', 'sent', 'delivered', 'failed', 'cancelled')),
    outstanding_minor BIGINT NOT NULL CHECK (outstanding_minor > 0),
    due_date TIMESTAMPTZ NOT NULL,
    message TEXT NOT NULL,
    scheduled_for TIMESTAMPTZ,
    last_sent_at TIMESTAMPTZ,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_payment_reminders_business_created ON payment_reminders (business_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_payment_reminders_business_invoice ON payment_reminders (business_id, invoice_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_payment_reminders_scheduled ON payment_reminders (status, scheduled_for) WHERE status = 'scheduled';

-- +goose Down
DROP TABLE IF EXISTS payment_reminders;
DROP TABLE IF EXISTS payment_allocations;
DROP TABLE IF EXISTS payments;
ALTER TABLE businesses DROP COLUMN IF EXISTS payment_sequence;
ALTER TABLE businesses DROP COLUMN IF EXISTS payment_prefix;
