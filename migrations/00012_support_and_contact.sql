-- +goose Up
CREATE TABLE IF NOT EXISTS support_tickets (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    ticket_number VARCHAR(24) NOT NULL,
    subject VARCHAR(120) NOT NULL,
    category VARCHAR(30) NOT NULL CHECK (category IN ('billing', 'account', 'invoices', 'inventory', 'payments', 'ai', 'technical')),
    priority VARCHAR(20) NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'urgent')),
    reply_email VARCHAR(255) NOT NULL,
    reference VARCHAR(40),
    description TEXT NOT NULL,
    attachment_name VARCHAR(200),
    status VARCHAR(30) NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'waiting_on_user', 'resolved', 'closed')),
    latest_response TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_support_tickets_business_number UNIQUE (business_id, ticket_number)
);

CREATE INDEX IF NOT EXISTS idx_support_tickets_business_created
    ON support_tickets (business_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS contact_inquiries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference_code VARCHAR(24) NOT NULL UNIQUE,
    name VARCHAR(80) NOT NULL,
    email VARCHAR(255) NOT NULL,
    business_name VARCHAR(120) NOT NULL,
    subject VARCHAR(120) NOT NULL,
    message TEXT NOT NULL,
    ip_address VARCHAR(45),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_contact_inquiries_created
    ON contact_inquiries (created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS contact_inquiries;
DROP TABLE IF EXISTS support_tickets;
