BEGIN;

ALTER TABLE tenant_api_keys RENAME TO api_keys;
ALTER TABLE api_keys
    RENAME CONSTRAINT tenant_api_keys_check TO api_keys_check;
ALTER TABLE api_keys
    RENAME CONSTRAINT tenant_api_keys_pkey TO api_keys_pkey;
ALTER TABLE api_keys
    RENAME CONSTRAINT tenant_api_keys_scopes_check TO api_keys_scopes_check;
ALTER TABLE api_keys
    RENAME CONSTRAINT tenant_api_keys_secret_hash_check TO api_keys_secret_hash_check;
ALTER TABLE api_keys
    RENAME CONSTRAINT tenant_api_keys_tenant_id_fkey TO api_keys_tenant_id_fkey;
ALTER INDEX tenant_api_keys_tenant_id_idx RENAME TO api_keys_tenant_id_idx;

ALTER TABLE tenant_devices RENAME TO devices;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_app_version_check TO devices_app_version_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_check TO devices_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_locale_check TO devices_locale_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_location_latitude_check TO devices_location_latitude_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_location_longitude_check TO devices_location_longitude_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_location_source_check TO devices_location_source_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_notification_permission_check TO devices_notification_permission_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_origin_check TO devices_origin_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_os_check TO devices_os_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_os_version_check TO devices_os_version_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_ownership_version_check TO devices_ownership_version_check;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_pkey TO devices_pkey;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_tenant_id_id_last_ownership_operation_id_fkey TO devices_tenant_id_id_last_ownership_operation_id_fkey;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_tenant_id_user_uid_fkey TO devices_tenant_id_user_uid_fkey;
ALTER TABLE devices
    RENAME CONSTRAINT tenant_devices_timezone_check TO devices_timezone_check;
ALTER INDEX tenant_devices_user_idx RENAME TO devices_user_idx;

ALTER TABLE tenant_push_registration_operations RENAME TO push_registration_operations;
ALTER TABLE push_registration_operations
    RENAME CONSTRAINT tenant_push_registration_operations_pkey TO push_registration_operations_pkey;
ALTER TABLE push_registration_operations
    RENAME CONSTRAINT tenant_push_registration_operations_request_digest_check TO push_registration_operations_request_digest_check;
ALTER TABLE push_registration_operations
    RENAME CONSTRAINT tenant_push_registration_operations_tenant_id_device_id_fkey TO push_registration_operations_tenant_id_device_id_fkey;

COMMIT;
