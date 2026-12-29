BEGIN;

DROP INDEX idx_tokens_user_id, idx_live_activity_tokens_user_id;

CREATE INDEX idx_tokens_user_id ON tokens (user_id);
CREATE INDEX idx_tokens_user_id_id_active ON tokens (user_id, id) WHERE is_deleted = FALSE;
CREATE INDEX idx_live_activity_tokens_user_id ON live_activity_tokens (user_id);
CREATE INDEX idx_live_activity_tokens_user_type_active
    ON live_activity_tokens (user_id, token_type) WHERE invalidated_at IS NULL;
CREATE INDEX idx_publish_jobs_user_id ON publish_jobs (user_id);

COMMIT;
