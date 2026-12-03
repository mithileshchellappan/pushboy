BEGIN;

DROP INDEX IF EXISTS delivery_receipts_push_pending_idx;
DROP INDEX IF EXISTS delivery_receipts_push_sending_idx;
ALTER TABLE delivery_receipts
    DROP COLUMN IF EXISTS claimed_at;

DROP INDEX IF EXISTS publish_jobs_tenant_active_idx;

COMMIT;
