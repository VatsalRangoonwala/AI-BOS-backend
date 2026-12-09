-- +goose Up
CREATE TABLE IF NOT EXISTS conversations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title VARCHAR(160) NOT NULL DEFAULT 'New conversation',
    model VARCHAR(80) NOT NULL,
    archived_at TIMESTAMPTZ,
    last_message_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_conversations_business_user_updated
    ON conversations (business_id, user_id, updated_at DESC, id DESC)
    WHERE archived_at IS NULL;

CREATE TABLE IF NOT EXISTS messages (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    role VARCHAR(20) NOT NULL CHECK (role IN ('user', 'assistant', 'system', 'tool')),
    content TEXT NOT NULL DEFAULT '',
    status VARCHAR(40) NOT NULL DEFAULT 'success' CHECK (status IN (
        'sending',
        'thinking',
        'tool_running',
        'confirmation_required',
        'success',
        'failed',
        'usage_limit_reached'
    )),
    model VARCHAR(80),
    provider_request_id VARCHAR(160),
    input_tokens INT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    estimated_cost_micros BIGINT NOT NULL DEFAULT 0 CHECK (estimated_cost_micros >= 0),
    latency_ms INT NOT NULL DEFAULT 0 CHECK (latency_ms >= 0),
    tool_count INT NOT NULL DEFAULT 0 CHECK (tool_count >= 0),
    result_card JSONB,
    actions JSONB,
    feedback VARCHAR(10) CHECK (feedback IN ('up', 'down')),
    error_code VARCHAR(64),
    error_message TEXT,
    idempotency_key VARCHAR(128),
    request_id VARCHAR(128),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_messages_conversation_created
    ON messages (business_id, conversation_id, created_at ASC, id ASC);

CREATE UNIQUE INDEX IF NOT EXISTS uq_messages_conversation_idempotency
    ON messages (business_id, conversation_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE TABLE IF NOT EXISTS assistant_tool_calls (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    message_id UUID NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    provider_call_id VARCHAR(128) NOT NULL,
    tool_name VARCHAR(80) NOT NULL,
    mode VARCHAR(16) NOT NULL CHECK (mode IN ('read', 'write')),
    validated_args JSONB NOT NULL DEFAULT '{}',
    sanitized_result JSONB,
    authorization_status VARCHAR(30) NOT NULL CHECK (authorization_status IN ('allowed', 'denied', 'validation_failed')),
    confirmation_status VARCHAR(30) NOT NULL CHECK (confirmation_status IN ('not_required', 'pending', 'confirmed', 'cancelled', 'expired', 'failed')),
    execution_status VARCHAR(30) NOT NULL CHECK (execution_status IN ('pending', 'completed', 'previewed', 'denied', 'failed')),
    duration_ms INT NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    error_code VARCHAR(64),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_assistant_tool_calls_message
    ON assistant_tool_calls (business_id, message_id, created_at ASC);

CREATE TABLE IF NOT EXISTS assistant_confirmations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    message_id UUID NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    tool_call_id UUID NOT NULL REFERENCES assistant_tool_calls(id) ON DELETE CASCADE,
    tool_name VARCHAR(80) NOT NULL,
    arguments_json JSONB NOT NULL,
    arguments_hash VARCHAR(64) NOT NULL,
    entity_type VARCHAR(50),
    entity_id UUID,
    expected_version INT,
    version_snapshot JSONB NOT NULL DEFAULT '{}',
    summary TEXT NOT NULL,
    preview_card JSONB NOT NULL,
    status VARCHAR(24) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'executing', 'confirmed', 'cancelled', 'expired', 'failed')),
    expires_at TIMESTAMPTZ NOT NULL,
    confirmed_at TIMESTAMPTZ,
    cancelled_at TIMESTAMPTZ,
    result_entity_type VARCHAR(50),
    result_entity_id UUID,
    result_card JSONB,
    result_payload JSONB,
    failure_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_assistant_confirmations_lookup
    ON assistant_confirmations (business_id, user_id, status, expires_at);

CREATE INDEX IF NOT EXISTS idx_assistant_confirmations_message
    ON assistant_confirmations (business_id, message_id);

CREATE TABLE IF NOT EXISTS assistant_usage_periods (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    period_key VARCHAR(16) NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    plan_key VARCHAR(30) NOT NULL DEFAULT 'free',
    action_limit INT NOT NULL DEFAULT 25 CHECK (action_limit >= 0),
    actions_used INT NOT NULL DEFAULT 0 CHECK (actions_used >= 0),
    calls_count INT NOT NULL DEFAULT 0 CHECK (calls_count >= 0),
    input_tokens BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens BIGINT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    estimated_cost_micros BIGINT NOT NULL DEFAULT 0 CHECK (estimated_cost_micros >= 0),
    tool_calls_count INT NOT NULL DEFAULT 0 CHECK (tool_calls_count >= 0),
    errors_count INT NOT NULL DEFAULT 0 CHECK (errors_count >= 0),
    total_latency_ms BIGINT NOT NULL DEFAULT 0 CHECK (total_latency_ms >= 0),
    last_error_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_assistant_usage_business_period UNIQUE (business_id, period_key)
);

-- +goose Down
DROP TABLE IF EXISTS assistant_usage_periods;
DROP TABLE IF EXISTS assistant_confirmations;
DROP TABLE IF EXISTS assistant_tool_calls;
DROP TABLE IF EXISTS messages;
DROP TABLE IF EXISTS conversations;
