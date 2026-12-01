BEGIN;

DROP INDEX idx_users_created_id;
CREATE INDEX idx_users_created_id ON users (created_at DESC, id DESC)
    WHERE tenant_id IS NULL;

COMMIT;
