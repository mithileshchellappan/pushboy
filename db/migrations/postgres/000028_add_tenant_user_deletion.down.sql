DO $$
BEGIN
    LOCK TABLE users IN ACCESS EXCLUSIVE MODE;

    IF EXISTS (SELECT 1 FROM users WHERE deleted_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back tenant user deletion while tombstones exist' USING ERRCODE = '55000';
    END IF;

    ALTER TABLE users DROP COLUMN deleted_at;
    DROP INDEX tokens_tenant_device_idx;
    DROP INDEX tenant_devices_user_idx;
    CREATE INDEX tenant_devices_active_user_idx ON tenant_devices(tenant_id, user_uid, id) WHERE retired_at IS NULL;
END
$$;
