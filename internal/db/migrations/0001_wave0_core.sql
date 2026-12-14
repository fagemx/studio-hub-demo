-- Wave 0 Core Schema: Identity, Workspaces, Dual-Scope Auth Tokens, Two-Phase Credit Ledger, Redeem Codes, Audit Log

CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY,
    email TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS workspaces (
    id UUID PRIMARY KEY,
    owner_user_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    name TEXT NOT NULL,
    plan_tier TEXT NOT NULL DEFAULT 'free' CHECK (plan_tier IN ('free', 'pro', 'studio')),
    daily_free_quota INT NOT NULL DEFAULT 5 CHECK (daily_free_quota >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS workspace_members (
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL DEFAULT 'owner' CHECK (role IN ('owner', 'admin', 'member')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (workspace_id, user_id)
);

CREATE TABLE IF NOT EXISTS auth_tokens (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    token_kind TEXT NOT NULL CHECK (token_kind IN ('web_session', 'bridge_mcp', 'api_key')),
    label TEXT NOT NULL DEFAULT '',
    csrf_token TEXT NOT NULL DEFAULT '',
    spend_allowed BOOLEAN NOT NULL DEFAULT FALSE,
    daily_spend_cap BIGINT NOT NULL DEFAULT 0 CHECK (daily_spend_cap >= 0),
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_bridge_mcp_never_spends CHECK (token_kind <> 'bridge_mcp' OR spend_allowed = FALSE),
    CONSTRAINT chk_web_session_has_csrf CHECK (token_kind <> 'web_session' OR csrf_token <> '')
);

CREATE INDEX IF NOT EXISTS idx_auth_tokens_user_kind ON auth_tokens(user_id, token_kind);
CREATE INDEX IF NOT EXISTS idx_auth_tokens_workspace ON auth_tokens(workspace_id);

CREATE TABLE IF NOT EXISTS wallets (
    workspace_id UUID PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    available_credits BIGINT NOT NULL DEFAULT 0 CHECK (available_credits >= 0),
    frozen_credits BIGINT NOT NULL DEFAULT 0 CHECK (frozen_credits >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS credit_reservations (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    order_id UUID NOT NULL,
    revision_id UUID NOT NULL,
    reserved_credits BIGINT NOT NULL CHECK (reserved_credits > 0),
    settled_credits BIGINT NOT NULL DEFAULT 0 CHECK (settled_credits >= 0),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'SETTLED', 'REFUNDED')),
    reserve_idempotency_key TEXT NOT NULL UNIQUE,
    finalize_idempotency_key TEXT UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finalized_at TIMESTAMPTZ,
    CONSTRAINT uq_credit_reservations_order_rev UNIQUE (order_id, revision_id)
);

CREATE INDEX IF NOT EXISTS idx_credit_reservations_workspace_status ON credit_reservations(workspace_id, status);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    order_id UUID,
    revision_id UUID,
    reservation_id UUID REFERENCES credit_reservations(id) ON DELETE RESTRICT,
    entry_type TEXT NOT NULL CHECK (entry_type IN ('TOPUP', 'REDEEM', 'RESERVE', 'SETTLE', 'REFUND')),
    credits_delta BIGINT NOT NULL,
    frozen_delta BIGINT NOT NULL DEFAULT 0,
    available_after BIGINT NOT NULL CHECK (available_after >= 0),
    frozen_after BIGINT NOT NULL CHECK (frozen_after >= 0),
    provider_cost_usd_micros BIGINT NOT NULL DEFAULT 0 CHECK (provider_cost_usd_micros >= 0),
    idempotency_key TEXT NOT NULL UNIQUE,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_workspace_created ON ledger_entries(workspace_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_order ON ledger_entries(order_id) WHERE order_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS redeem_codes (
    code TEXT PRIMARY KEY,
    credits BIGINT NOT NULL CHECK (credits > 0),
    max_uses INT NOT NULL DEFAULT 1 CHECK (max_uses > 0),
    used_count INT NOT NULL DEFAULT 0 CHECK (used_count >= 0 AND used_count <= max_uses),
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS redeem_code_claims (
    code TEXT NOT NULL REFERENCES redeem_codes(code) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (code, workspace_id)
);

CREATE TABLE IF NOT EXISTS audit_events (
    id UUID PRIMARY KEY,
    workspace_id UUID,
    user_id UUID,
    token_id UUID,
    token_kind TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    outcome TEXT NOT NULL,
    http_status INT NOT NULL DEFAULT 200,
    remote_ip TEXT NOT NULL DEFAULT '',
    detail_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_audit_events_created ON audit_events(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_events_workspace ON audit_events(workspace_id, created_at DESC) WHERE workspace_id IS NOT NULL;
