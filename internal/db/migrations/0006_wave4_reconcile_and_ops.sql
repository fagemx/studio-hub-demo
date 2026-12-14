-- Track bounded reconciliation attempts and timestamps on ambiguous provider_invocations
ALTER TABLE provider_invocations
    ADD COLUMN IF NOT EXISTS reconcile_attempts INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_reconcile_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS reconciled_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_provider_invocations_reconcile
    ON provider_invocations (status, next_reconcile_at, created_at)
    WHERE status = 'RESERVING';
