BEGIN;

LOCK TABLE publish_jobs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM push_batches) THEN
        RAISE EXCEPTION 'Finish checkpointed push jobs before rollback' USING ERRCODE = '55000';
    END IF;
END $$;

INSERT INTO delivery_receipts (id, job_id, tenant_id, token_id, device_id, ownership_version, registration_id,
    registration_version, provider_config_id, credential_version, user_uid, normal_membership_id,
    claim_id, claimed_at, dispatched_at, status, status_reason)
SELECT id::text, job_id, tenant_id, coalesce((SELECT t.id FROM tokens t WHERE t.tenant_id=e.tenant_id AND t.registration_id=(e.target->>'registration_id')::uuid), target->>'registration_id'), (target->>'device_id')::uuid,
    (target->>'ownership_version')::bigint, (target->>'registration_id')::uuid,
    (target->>'registration_version')::bigint, (target->>'provider_config_id')::uuid,
    (target->>'credential_version')::bigint,
    CASE WHEN target->>'membership' IS NOT NULL THEN (target->>'uid')::uuid END,
    (target->>'membership')::uuid, id, dispatched_at, dispatched_at, status, reason
FROM push_exceptions e;

DROP TABLE push_exceptions, push_windows;
DROP FUNCTION push_window_keys(text, bytea[]);
DROP INDEX push_batches_due_idx, publish_jobs_repair_idx;
CREATE INDEX publish_jobs_tenant_active_idx
    ON publish_jobs (COALESCE(scheduled_at, created_at), id)
    WHERE tenant_id IS NOT NULL AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED');
CREATE INDEX delivery_receipts_push_sending_idx
    ON delivery_receipts (claimed_at, tenant_id, job_id)
    WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL AND status = 'SENDING';
ALTER TABLE push_batches DROP CONSTRAINT push_batch_progress,
    DROP COLUMN window_id, DROP COLUMN window_signature, DROP COLUMN next_uid, DROP COLUMN next_device, DROP COLUMN last_window,
    DROP COLUMN scanned, DROP COLUMN reservation_id, DROP COLUMN reservation_generation,
    DROP COLUMN reserved, DROP COLUMN settled, DROP COLUMN total_count, DROP COLUMN success_count,
    DROP COLUMN failure_count, DROP COLUMN skipped_count, DROP COLUMN unknown_count, DROP COLUMN stopped;
ALTER TABLE publish_jobs DROP COLUMN coverage;

COMMIT;
