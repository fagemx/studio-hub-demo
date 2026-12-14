-- Wave 1.5 Hardening Migration:
-- 1. River-style scheduled retry backoff (available_at) on job_steps
-- 2. Pruning index for completed/failed jobs to prevent long-term table bloat
-- 3. Pending asset cleanup index to cap orphaned uploads per workspace

ALTER TABLE job_steps
    ADD COLUMN IF NOT EXISTS available_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

DROP INDEX IF EXISTS idx_job_steps_claim;

CREATE INDEX IF NOT EXISTS idx_job_steps_claim_v2
    ON job_steps (worker_type, priority DESC, available_at ASC, created_at ASC)
    WHERE status = 'QUEUED';

CREATE INDEX IF NOT EXISTS idx_job_steps_completed_at
    ON job_steps (completed_at)
    WHERE status IN ('SUCCEEDED', 'FAILED');

CREATE INDEX IF NOT EXISTS idx_subject_assets_pending_created
    ON subject_assets (workspace_id, created_at)
    WHERE status = 'PENDING';
