-- Wave 3 / v2 Studio OS Schema:
-- Workspace Reusable Libraries (Character, Voice, Hook/Style Cards, Brand Kits),
-- Creative Projects, Versioned Project Docs, Composable Shots, Multi-Take Provenance,
-- and Dedicated Transactional Queue (project_jobs) with FOR UPDATE SKIP LOCKED.

CREATE TABLE IF NOT EXISTS library_items (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('character', 'voice', 'hook_card', 'style_card', 'brand_kit')),
    name TEXT NOT NULL,
    summary TEXT NOT NULL DEFAULT '',
    tags_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    spec_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    primary_asset_id UUID REFERENCES subject_assets(id) ON DELETE SET NULL,
    asset_ids_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_library_items_workspace_kind
    ON library_items (workspace_id, kind, updated_at DESC);

CREATE TABLE IF NOT EXISTS projects (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    created_by_user_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    pack_slug TEXT NOT NULL,
    title TEXT NOT NULL,
    aspect TEXT NOT NULL CHECK (aspect IN ('9:16', '16:9', '1:1')),
    status TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'ARCHIVED')),
    settings_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    active_master_storage_key TEXT NOT NULL DEFAULT '',
    active_master_manifest_key TEXT NOT NULL DEFAULT '',
    active_master_rev INT NOT NULL DEFAULT 0 CHECK (active_master_rev >= 0),
    last_compose_status TEXT NOT NULL DEFAULT 'IDLE' CHECK (last_compose_status IN ('IDLE', 'QUEUED', 'COMPOSING', 'READY', 'FAILED')),
    last_compose_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_projects_workspace_updated
    ON projects (workspace_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS project_docs (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    doc_kind TEXT NOT NULL CHECK (doc_kind IN ('research', 'brief', 'outline', 'script', 'storyboard', 'timeline', 'notes')),
    rev_no INT NOT NULL CHECK (rev_no > 0),
    title TEXT NOT NULL DEFAULT '',
    content_md TEXT NOT NULL DEFAULT '',
    structured_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_by_source TEXT NOT NULL DEFAULT 'web' CHECK (updated_by_source IN ('web', 'bridge_mcp', 'api', 'system')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_project_docs_project_kind_rev UNIQUE (project_id, doc_kind, rev_no)
);

CREATE INDEX IF NOT EXISTS idx_project_docs_project_kind_rev
    ON project_docs (project_id, doc_kind, rev_no DESC);

CREATE TABLE IF NOT EXISTS project_shots (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    shot_key TEXT NOT NULL,
    sort_order INT NOT NULL DEFAULT 0,
    title TEXT NOT NULL DEFAULT '',
    track TEXT NOT NULL DEFAULT 'video' CHECK (track IN ('video', 'voice', 'overlay', 'sfx')),
    duration_ms INT NOT NULL DEFAULT 3000 CHECK (duration_ms >= 500 AND duration_ms <= 60000),
    capability TEXT NOT NULL DEFAULT 'studio.card',
    provider TEXT NOT NULL DEFAULT 'builtin_studio',
    prompt TEXT NOT NULL DEFAULT '',
    narration TEXT NOT NULL DEFAULT '',
    character_item_id UUID REFERENCES library_items(id) ON DELETE SET NULL,
    voice_item_id UUID REFERENCES library_items(id) ON DELETE SET NULL,
    params_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    active_take_id UUID,
    source_doc_rev INT NOT NULL DEFAULT 1,
    stale BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_project_shots_project_key UNIQUE (project_id, shot_key)
);

CREATE INDEX IF NOT EXISTS idx_project_shots_project_sort
    ON project_shots (project_id, sort_order ASC, created_at ASC);

CREATE TABLE IF NOT EXISTS shot_takes (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    shot_id UUID NOT NULL REFERENCES project_shots(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    take_no INT NOT NULL CHECK (take_no > 0),
    intake_mode TEXT NOT NULL DEFAULT 'worker' CHECK (intake_mode IN ('worker', 'pack_import', 'local_upload')),
    capability TEXT NOT NULL DEFAULT 'studio.card',
    provider TEXT NOT NULL DEFAULT 'builtin_studio',
    status TEXT NOT NULL CHECK (status IN ('QUEUED', 'RENDERING', 'READY', 'FAILED')),
    asset_id UUID REFERENCES subject_assets(id) ON DELETE SET NULL,
    storage_key TEXT NOT NULL DEFAULT '',
    manifest_storage_key TEXT NOT NULL DEFAULT '',
    duration_ms INT NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    cost_credits BIGINT NOT NULL DEFAULT 0 CHECK (cost_credits >= 0),
    source_recipe_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    job_id UUID,
    error_message TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_shot_takes_shot_no UNIQUE (shot_id, take_no)
);

CREATE INDEX IF NOT EXISTS idx_shot_takes_shot_no
    ON shot_takes (shot_id, take_no DESC);

CREATE TABLE IF NOT EXISTS project_jobs (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    shot_id UUID REFERENCES project_shots(id) ON DELETE CASCADE,
    take_id UUID REFERENCES shot_takes(id) ON DELETE CASCADE,
    job_kind TEXT NOT NULL CHECK (job_kind IN ('shot_render', 'project_compose')),
    capability TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT 'builtin_studio',
    priority INT NOT NULL DEFAULT 20,
    no_spend BOOLEAN NOT NULL DEFAULT TRUE,
    status TEXT NOT NULL CHECK (status IN ('QUEUED', 'RUNNING', 'SUCCEEDED', 'FAILED')),
    leased_by TEXT NOT NULL DEFAULT '',
    lease_expires_at TIMESTAMPTZ,
    available_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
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

CREATE INDEX IF NOT EXISTS idx_project_jobs_claim
    ON project_jobs (capability, priority DESC, available_at ASC, created_at ASC)
    WHERE status = 'QUEUED';

CREATE INDEX IF NOT EXISTS idx_project_jobs_lease
    ON project_jobs (lease_expires_at)
    WHERE status = 'RUNNING';

CREATE INDEX IF NOT EXISTS idx_project_jobs_project
    ON project_jobs (project_id, created_at DESC);
