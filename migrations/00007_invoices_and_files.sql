-- +goose Up
CREATE TABLE IF NOT EXISTS files (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    object_key VARCHAR(255) NOT NULL,
    media_type VARCHAR(100) NOT NULL,
    size_bytes BIGINT NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    checksum_sha256 VARCHAR(64) NOT NULL,
    visibility VARCHAR(30) NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'signed')),
    lifecycle_status VARCHAR(30) NOT NULL DEFAULT 'ready' CHECK (lifecycle_status IN ('pending', 'ready', 'deleted')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_files_business_object UNIQUE (business_id, object_key)
);

CREATE INDEX IF NOT EXISTS idx_files_business_created ON files (business_id, created_at DESC);

CREATE TABLE IF NOT EXISTS invoices (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    customer_id UUID NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
    order_id UUID REFERENCES orders(id) ON DELETE SET NULL,
    invoice_number VARCHAR(32) NOT NULL,
    billing_address TEXT,
    status VARCHAR(30) NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'sent', 'partially_paid', 'paid', 'overdue', 'cancelled')),
    delivery_status VARCHAR(30) NOT NULL DEFAULT 'not_sent' CHECK (delivery_status IN ('not_sent', 'sent', 'delivered', 'viewed', 'failed')),
    invoice_date TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    due_date TIMESTAMPTZ NOT NULL,
    issued_at TIMESTAMPTZ,
    voided_at TIMESTAMPTZ,
    reference VARCHAR(80),
    notes TEXT,
    subtotal_minor BIGINT NOT NULL DEFAULT 0 CHECK (subtotal_minor >= 0),
    discount_minor BIGINT NOT NULL DEFAULT 0 CHECK (discount_minor >= 0),
    tax_rate_basis_points INT NOT NULL DEFAULT 0 CHECK (tax_rate_basis_points >= 0 AND tax_rate_basis_points <= 10000),
    tax_amount_minor BIGINT NOT NULL DEFAULT 0 CHECK (tax_amount_minor >= 0),
    total_minor BIGINT NOT NULL DEFAULT 0 CHECK (total_minor >= 0),
    amount_paid_minor BIGINT NOT NULL DEFAULT 0 CHECK (amount_paid_minor >= 0),
    balance_due_minor BIGINT NOT NULL DEFAULT 0 CHECK (balance_due_minor >= 0),
    currency VARCHAR(3) NOT NULL DEFAULT 'INR',
    pdf_file_id UUID REFERENCES files(id) ON DELETE SET NULL,
    share_token VARCHAR(64),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    version INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_invoices_business_number UNIQUE (business_id, invoice_number)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_invoices_business_active_order ON invoices (business_id, order_id) WHERE order_id IS NOT NULL AND status <> 'cancelled';
CREATE INDEX IF NOT EXISTS idx_invoices_business_created ON invoices (business_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_invoices_business_status_due ON invoices (business_id, status, due_date);
CREATE INDEX IF NOT EXISTS idx_invoices_business_customer ON invoices (business_id, customer_id, created_at DESC);

CREATE TABLE IF NOT EXISTS invoice_items (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    invoice_id UUID NOT NULL REFERENCES invoices(id) ON DELETE CASCADE,
    product_id UUID NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
    product_name VARCHAR(150) NOT NULL,
    sku VARCHAR(64) NOT NULL,
    unit VARCHAR(20) NOT NULL DEFAULT 'unit',
    quantity INT NOT NULL CHECK (quantity > 0),
    unit_price_minor BIGINT NOT NULL CHECK (unit_price_minor >= 0),
    discount_minor BIGINT NOT NULL DEFAULT 0 CHECK (discount_minor >= 0),
    tax_rate_basis_points INT NOT NULL DEFAULT 0 CHECK (tax_rate_basis_points >= 0),
    tax_amount_minor BIGINT NOT NULL DEFAULT 0 CHECK (tax_amount_minor >= 0),
    line_total_minor BIGINT NOT NULL CHECK (line_total_minor >= 0),
    sort_order INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_invoice_items_invoice ON invoice_items (invoice_id, sort_order ASC);
CREATE INDEX IF NOT EXISTS idx_invoice_items_business_product ON invoice_items (business_id, product_id);

ALTER TABLE orders
    DROP CONSTRAINT IF EXISTS fk_orders_invoice_id;
ALTER TABLE orders
    ADD CONSTRAINT fk_orders_invoice_id FOREIGN KEY (invoice_id) REFERENCES invoices(id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE orders DROP CONSTRAINT IF EXISTS fk_orders_invoice_id;
DROP TABLE IF EXISTS invoice_items;
DROP TABLE IF EXISTS invoices;
DROP TABLE IF EXISTS files;
