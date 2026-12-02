BEGIN;

ALTER TABLE live_activity_tokens
    ADD COLUMN tenant_id UUID,
    ADD COLUMN device_id UUID,
    ADD COLUMN provider_config_id UUID,
    ADD COLUMN token_fingerprint BYTEA,
    ADD COLUMN registration_version BIGINT,
    ADD COLUMN registration_operation_id UUID,
    ADD COLUMN superseded_at TIMESTAMPTZ,
    ALTER COLUMN user_id DROP NOT NULL,
    ADD CONSTRAINT live_activity_tokens_scope_check CHECK (
        (tenant_id IS NULL AND user_id IS NOT NULL
            AND num_nonnulls(device_id, provider_config_id, token_fingerprint, registration_version,
                registration_operation_id, superseded_at) = 0)
        OR (user_id IS NULL AND num_nonnulls(tenant_id, device_id, provider_config_id, registration_version) = 4
            AND registration_version >= 1
            AND (platform <> 'fcm' OR token_type = 'update')
            AND (NOT supports_broadcast_channels OR (platform = 'apns' AND token_type = 'start'))
            AND (
                (num_nonnulls(token_fingerprint, registration_operation_id) = 2 AND octet_length(token_fingerprint) = 32
                    AND octet_length(token) BETWEEN 1 AND 4096
                    AND (platform <> 'apns' OR (token COLLATE "C" ~ '^[0-9a-f]+$' AND length(token) % 2 = 0)))
                OR (num_nonnulls(token_fingerprint, registration_operation_id) = 0 AND token = ''
                    AND superseded_at IS NOT NULL AND invalidated_at IS NOT NULL)
            ))
    ),
    ADD CONSTRAINT live_activity_tokens_tenant_device_id_key UNIQUE (tenant_id, device_id, id),
    ADD CONSTRAINT live_activity_tokens_tenant_device_fkey
        FOREIGN KEY (tenant_id, device_id) REFERENCES tenant_devices(tenant_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_tokens_tenant_provider_fkey
        FOREIGN KEY (tenant_id, provider_config_id, platform)
        REFERENCES provider_configs(tenant_id, id, provider) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_tokens_tenant_operation_fkey
        FOREIGN KEY (tenant_id, device_id, registration_operation_id)
        REFERENCES tenant_push_registration_operations(tenant_id, device_id, operation_id);

CREATE UNIQUE INDEX live_activity_tokens_legacy_endpoint_idx
    ON live_activity_tokens(platform, token_type, token) WHERE tenant_id IS NULL;
ALTER TABLE live_activity_tokens DROP CONSTRAINT live_activity_tokens_platform_token_type_token_key;

CREATE UNIQUE INDEX live_activity_tokens_current_endpoint_idx
    ON live_activity_tokens(tenant_id, provider_config_id, token_type, token_fingerprint)
    WHERE tenant_id IS NOT NULL AND superseded_at IS NULL;
CREATE UNIQUE INDEX live_activity_tokens_current_fcm_idx
    ON live_activity_tokens(tenant_id, device_id)
    WHERE tenant_id IS NOT NULL AND platform = 'fcm' AND superseded_at IS NULL;
CREATE INDEX live_activity_tokens_tenant_operation_idx
    ON live_activity_tokens(tenant_id, device_id, registration_operation_id)
    WHERE tenant_id IS NOT NULL AND superseded_at IS NULL;

CREATE TABLE device_live_activity_settings (
    tenant_id UUID NOT NULL,
    device_id UUID NOT NULL,
    activity_type TEXT NOT NULL CHECK (char_length(activity_type) BETWEEN 1 AND 128),
    auto_start_enabled BOOLEAN NOT NULL DEFAULT false,
    selected_start_registration_id TEXT,
    binding_version BIGINT NOT NULL CHECK (binding_version >= 1),
    last_operation_id UUID NOT NULL,
    PRIMARY KEY (tenant_id, device_id, activity_type),
    CHECK (auto_start_enabled = (selected_start_registration_id IS NOT NULL)),
    FOREIGN KEY (tenant_id, device_id) REFERENCES tenant_devices(tenant_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, device_id, selected_start_registration_id)
        REFERENCES live_activity_tokens(tenant_id, device_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, device_id, last_operation_id)
        REFERENCES tenant_push_registration_operations(tenant_id, device_id, operation_id)
);

COMMIT;
