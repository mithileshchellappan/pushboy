BEGIN;

ALTER TABLE tenant_user_identities RENAME TO user_identities;
ALTER TABLE tenant_device_ownership_operations RENAME TO device_ownership_operations;

COMMIT;
