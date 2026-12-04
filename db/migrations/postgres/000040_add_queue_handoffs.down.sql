BEGIN;

DROP INDEX IF EXISTS queue_handoffs_retention_idx;
DROP INDEX IF EXISTS queue_handoffs_tenant_status_idx;
DROP INDEX IF EXISTS queue_handoffs_pending_due_idx;
DROP TABLE IF EXISTS queue_handoffs;

COMMIT;
