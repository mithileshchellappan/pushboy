BEGIN;

ALTER TABLE users
    ADD COLUMN deleted_at TIMESTAMPTZ,
    ADD CONSTRAINT users_deleted_tenant_check CHECK (
        deleted_at IS NULL OR (
            tenant_id IS NOT NULL AND creation_request_id IS NULL AND creation_request_digest IS NULL
            AND traits = '{}'::jsonb AND preferences = '{}'::jsonb
        )
    );

DROP INDEX tenant_devices_active_user_idx;
CREATE INDEX tenant_devices_user_idx ON tenant_devices(tenant_id, user_uid, id);
CREATE INDEX tokens_tenant_device_idx ON tokens(tenant_id, device_id) WHERE tenant_id IS NOT NULL;

COMMIT;
