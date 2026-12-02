BEGIN;

LOCK TABLE live_activity_tokens, device_live_activity_settings IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM live_activity_tokens WHERE tenant_id IS NOT NULL)
       OR EXISTS (SELECT 1 FROM device_live_activity_settings) THEN
        RAISE EXCEPTION 'cannot roll back tenant Live Activity registrations while registrations or settings exist'
            USING ERRCODE = '55000';
    END IF;
END
$$;

DROP TABLE device_live_activity_settings;
DROP INDEX live_activity_tokens_legacy_endpoint_idx, live_activity_tokens_current_endpoint_idx,
    live_activity_tokens_current_fcm_idx, live_activity_tokens_tenant_operation_idx;

ALTER TABLE live_activity_tokens
    DROP CONSTRAINT live_activity_tokens_scope_check,
    DROP CONSTRAINT live_activity_tokens_tenant_device_id_key,
    DROP CONSTRAINT live_activity_tokens_tenant_device_fkey,
    DROP CONSTRAINT live_activity_tokens_tenant_provider_fkey,
    DROP CONSTRAINT live_activity_tokens_tenant_operation_fkey,
    DROP COLUMN tenant_id,
    DROP COLUMN device_id,
    DROP COLUMN provider_config_id,
    DROP COLUMN token_fingerprint,
    DROP COLUMN registration_version,
    DROP COLUMN registration_operation_id,
    DROP COLUMN superseded_at,
    ALTER COLUMN user_id SET NOT NULL,
    ADD UNIQUE (platform, token_type, token);

COMMIT;
