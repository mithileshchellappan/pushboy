BEGIN;

ALTER TABLE device_ownership_operations RENAME TO tenant_device_ownership_operations;
ALTER TABLE user_identities RENAME TO tenant_user_identities;

COMMIT;
