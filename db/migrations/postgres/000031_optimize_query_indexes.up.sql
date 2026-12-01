BEGIN;

DROP INDEX users_tenant_list_idx;
CREATE INDEX users_tenant_list_idx ON users (tenant_id, created_at DESC, uid DESC)
    WHERE tenant_id IS NOT NULL AND deleted_at IS NULL;

CREATE INDEX delivery_receipts_tenant_pending_idx ON delivery_receipts (tenant_id, job_id, id)
    WHERE tenant_id IS NOT NULL AND status = 'PENDING';

CREATE INDEX publish_jobs_tenant_failed_history_idx
    ON publish_jobs (tenant_id, user_uid, COALESCE(scheduled_at, created_at) DESC, id DESC)
    WHERE tenant_id IS NOT NULL AND status = 'FAILED';

CREATE INDEX idx_live_activity_tokens_user_id ON live_activity_tokens (user_id);
CREATE INDEX idx_live_activity_dispatches_newer_update ON live_activity_dispatches (live_activity_job_id, created_at)
    WHERE action = 'update' AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'COMPLETED');

COMMIT;
