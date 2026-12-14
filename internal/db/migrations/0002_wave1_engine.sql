-- Wave 1 Schema: Studio Lines, Templates, Tenant-Isolated Assets, Orders & Revisions,
-- Transactional Priority Queue (job_steps), and External Provider Anti-Duplicate-Spend Ledger.

CREATE TABLE IF NOT EXISTS studio_lines (
    slug TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    category TEXT NOT NULL CHECK (category IN ('meme', 'youtube', 'ecom', 'drama')),
    description TEXT NOT NULL DEFAULT '',
    worker_type TEXT NOT NULL,
    supported_aspects JSONB NOT NULL DEFAULT '["9:16"]'::jsonb,
    input_schema_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    pricing_rule_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    pricing_version INT NOT NULL DEFAULT 1 CHECK (pricing_version > 0),
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS templates (
    id UUID PRIMARY KEY,
    slug TEXT NOT NULL UNIQUE,
    line_slug TEXT NOT NULL REFERENCES studio_lines(slug) ON DELETE RESTRICT,
    title TEXT NOT NULL,
    tagline TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL CHECK (category IN ('meme', 'youtube', 'ecom', 'drama')),
    aspect TEXT NOT NULL CHECK (aspect IN ('9:16', '16:9', '1:1')),
    preview_video_url TEXT NOT NULL DEFAULT '',
    thumbnail_url TEXT NOT NULL DEFAULT '',
    default_inputs_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    locked_params_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    estimated_credits BIGINT NOT NULL DEFAULT 10 CHECK (estimated_credits >= 0),
    featured BOOLEAN NOT NULL DEFAULT FALSE,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_templates_category_active ON templates(category, active, featured DESC);

CREATE TABLE IF NOT EXISTS subject_assets (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('product', 'character', 'voice', 'audio', 'video', 'brand_theme', 'reference')),
    name TEXT NOT NULL DEFAULT '',
    sha256 TEXT NOT NULL CHECK (char_length(sha256) = 64),
    storage_key TEXT NOT NULL,
    mime_type TEXT NOT NULL DEFAULT '',
    size_bytes BIGINT NOT NULL CHECK (size_bytes > 0),
    status TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'READY')),
    metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_subject_assets_workspace_sha256 UNIQUE (workspace_id, sha256)
);

CREATE INDEX IF NOT EXISTS idx_subject_assets_workspace_status ON subject_assets(workspace_id, status, created_at DESC);

CREATE TABLE IF NOT EXISTS orders (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    created_by_user_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    line_slug TEXT NOT NULL REFERENCES studio_lines(slug) ON DELETE RESTRICT,
    template_id UUID REFERENCES templates(id) ON DELETE SET NULL,
    title TEXT NOT NULL DEFAULT '',
    aspect TEXT NOT NULL CHECK (aspect IN ('9:16', '16:9', '1:1')),
    current_revision_id UUID,
    status TEXT NOT NULL CHECK (status IN (
        'DRAFT',
        'PREVIEW_QUEUED',
        'PREVIEW_READY',
        'PAID_QUEUED',
        'RENDERING',
        'COMPLETED',
        'FAILED_REFUNDED'
    )),
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_orders_workspace_created ON orders(workspace_id, created_at DESC);

CREATE TABLE IF NOT EXISTS order_revisions (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    rev_no INT NOT NULL CHECK (rev_no > 0),
    parent_revision_id UUID REFERENCES order_revisions(id) ON DELETE SET NULL,
    kind TEXT NOT NULL CHECK (kind IN ('INITIAL', 'EDIT', 'RESHOOT')),
    inputs_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    pricing_version INT NOT NULL DEFAULT 1,
    quote_credits BIGINT NOT NULL DEFAULT 0 CHECK (quote_credits >= 0),
    quote_hash TEXT NOT NULL DEFAULT '',
    quote_expires_at TIMESTAMPTZ,
    reservation_id UUID REFERENCES credit_reservations(id) ON DELETE RESTRICT,
    preview_storage_key TEXT NOT NULL DEFAULT '',
    output_storage_key TEXT NOT NULL DEFAULT '',
    manifest_storage_key TEXT NOT NULL DEFAULT '',
    qc_report_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_order_revisions_order_rev UNIQUE (order_id, rev_no)
);

CREATE INDEX IF NOT EXISTS idx_order_revisions_order ON order_revisions(order_id, rev_no DESC);

CREATE TABLE IF NOT EXISTS job_steps (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    revision_id UUID NOT NULL REFERENCES order_revisions(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    step_key TEXT NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('preview_animatic', 'render_final')),
    worker_type TEXT NOT NULL,
    priority INT NOT NULL DEFAULT 10,
    no_spend BOOLEAN NOT NULL DEFAULT TRUE,
    status TEXT NOT NULL CHECK (status IN ('QUEUED', 'RUNNING', 'SUCCEEDED', 'FAILED')),
    leased_by TEXT NOT NULL DEFAULT '',
    lease_expires_at TIMESTAMPTZ,
    progress_pct INT NOT NULL DEFAULT 0 CHECK (progress_pct >= 0 AND progress_pct <= 100),
    progress_message TEXT NOT NULL DEFAULT '',
    attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts INT NOT NULL DEFAULT 3 CHECK (max_attempts > 0),
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    result_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_job_steps_claim
    ON job_steps (worker_type, priority DESC, created_at ASC)
    WHERE status = 'QUEUED';

CREATE INDEX IF NOT EXISTS idx_job_steps_lease
    ON job_steps (lease_expires_at)
    WHERE status = 'RUNNING';

CREATE INDEX IF NOT EXISTS idx_job_steps_order
    ON job_steps (order_id, created_at DESC);

CREATE TABLE IF NOT EXISTS provider_invocations (
    id UUID PRIMARY KEY,
    job_step_id UUID NOT NULL REFERENCES job_steps(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    provider TEXT NOT NULL,
    external_task_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('RESERVING', 'IN_FLIGHT', 'SUCCEEDED', 'FAILED')),
    cost_usd_micros BIGINT NOT NULL DEFAULT 0 CHECK (cost_usd_micros >= 0),
    idempotency_key TEXT NOT NULL UNIQUE,
    request_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    response_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_provider_invocations_step_status
    ON provider_invocations (job_step_id, status);
