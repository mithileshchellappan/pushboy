BEGIN;

DROP INDEX idx_live_activity_dispatches_newer_update, idx_live_activity_tokens_user_id,
    publish_jobs_tenant_failed_history_idx, delivery_receipts_tenant_pending_idx, users_tenant_list_idx;

CREATE INDEX users_tenant_list_idx ON users (tenant_id, created_at DESC, uid DESC)
    WHERE tenant_id IS NOT NULL;

COMMIT;
