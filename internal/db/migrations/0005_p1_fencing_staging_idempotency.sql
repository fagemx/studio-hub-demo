-- Per-lease output isolation and immutable upload staging.
ALTER TABLE job_steps
    ADD COLUMN lease_token TEXT NOT NULL DEFAULT '',
    ADD COLUMN expected_media_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN expected_manifest_key TEXT NOT NULL DEFAULT '';
ALTER TABLE project_jobs
    ADD COLUMN lease_token TEXT NOT NULL DEFAULT '',
    ADD COLUMN expected_media_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN expected_manifest_key TEXT NOT NULL DEFAULT '';
ALTER TABLE subject_assets ADD COLUMN staging_storage_key TEXT NOT NULL DEFAULT '';
ALTER TABLE provider_invocations
    ADD COLUMN claim_owner TEXT NOT NULL DEFAULT '',
    ADD COLUMN claim_expires_at TIMESTAMPTZ;

-- Existing running workers lack fencing tokens: recover them through the normal
-- expiry/retry path; never accept an unfenced callback after migration.
UPDATE job_steps SET lease_expires_at = NOW() - INTERVAL '1 second' WHERE status = 'RUNNING';
UPDATE project_jobs SET lease_expires_at = NOW() - INTERVAL '1 second' WHERE status = 'RUNNING';
