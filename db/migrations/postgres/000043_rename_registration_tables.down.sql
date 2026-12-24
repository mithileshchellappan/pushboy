BEGIN;

ALTER TABLE api_keys RENAME TO tenant_api_keys;
ALTER TABLE tenant_api_keys
    RENAME CONSTRAINT api_keys_check TO tenant_api_keys_check;
ALTER TABLE tenant_api_keys
    RENAME CONSTRAINT api_keys_pkey TO tenant_api_keys_pkey;
ALTER TABLE tenant_api_keys
    RENAME CONSTRAINT api_keys_scopes_check TO tenant_api_keys_scopes_check;
ALTER TABLE tenant_api_keys
    RENAME CONSTRAINT api_keys_secret_hash_check TO tenant_api_keys_secret_hash_check;
ALTER TABLE tenant_api_keys
    RENAME CONSTRAINT api_keys_tenant_id_fkey TO tenant_api_keys_tenant_id_fkey;
ALTER INDEX api_keys_tenant_id_idx RENAME TO tenant_api_keys_tenant_id_idx;

ALTER TABLE devices RENAME TO tenant_devices;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_app_version_check TO tenant_devices_app_version_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_check TO tenant_devices_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_locale_check TO tenant_devices_locale_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_location_latitude_check TO tenant_devices_location_latitude_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_location_longitude_check TO tenant_devices_location_longitude_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_location_source_check TO tenant_devices_location_source_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_notification_permission_check TO tenant_devices_notification_permission_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_origin_check TO tenant_devices_origin_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_os_check TO tenant_devices_os_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_os_version_check TO tenant_devices_os_version_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_ownership_version_check TO tenant_devices_ownership_version_check;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_pkey TO tenant_devices_pkey;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_tenant_id_id_last_ownership_operation_id_fkey TO tenant_devices_tenant_id_id_last_ownership_operation_id_fkey;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_tenant_id_user_uid_fkey TO tenant_devices_tenant_id_user_uid_fkey;
ALTER TABLE tenant_devices
    RENAME CONSTRAINT devices_timezone_check TO tenant_devices_timezone_check;
ALTER INDEX devices_user_idx RENAME TO tenant_devices_user_idx;

ALTER TABLE push_registration_operations RENAME TO tenant_push_registration_operations;
ALTER TABLE tenant_push_registration_operations
    RENAME CONSTRAINT push_registration_operations_pkey TO tenant_push_registration_operations_pkey;
ALTER TABLE tenant_push_registration_operations
    RENAME CONSTRAINT push_registration_operations_request_digest_check TO tenant_push_registration_operations_request_digest_check;
ALTER TABLE tenant_push_registration_operations
    RENAME CONSTRAINT push_registration_operations_tenant_id_device_id_fkey TO tenant_push_registration_operations_tenant_id_device_id_fkey;

COMMIT;
