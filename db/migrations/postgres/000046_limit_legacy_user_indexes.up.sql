BEGIN;

DROP INDEX idx_tokens_user_id_id_active, idx_tokens_user_id,
    idx_live_activity_tokens_user_type_active, idx_live_activity_tokens_user_id,
    idx_publish_jobs_user_id;

CREATE INDEX idx_tokens_user_id ON tokens (user_id) WHERE user_id IS NOT NULL;
CREATE INDEX idx_live_activity_tokens_user_id ON live_activity_tokens (user_id) WHERE user_id IS NOT NULL;

COMMIT;
