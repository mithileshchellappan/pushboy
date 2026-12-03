BEGIN;

CREATE INDEX publish_jobs_tenant_active_idx
    ON publish_jobs (COALESCE(scheduled_at, created_at), id)
    WHERE tenant_id IS NOT NULL AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED');

ALTER TABLE delivery_receipts
    ADD COLUMN claimed_at TIMESTAMPTZ;

UPDATE delivery_receipts
SET claimed_at = clock_timestamp()
WHERE job_id IS NOT NULL
  AND tenant_id IS NOT NULL
  AND status = 'SENDING'
  AND claimed_at IS NULL;

CREATE INDEX delivery_receipts_push_sending_idx
    ON delivery_receipts (claimed_at, tenant_id, job_id)
    WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL AND status = 'SENDING';

CREATE INDEX delivery_receipts_push_pending_idx
    ON delivery_receipts (tenant_id, job_id, id)
    WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL AND status = 'PENDING';

COMMIT;
