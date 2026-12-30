BEGIN;

ALTER TABLE tenants DROP COLUMN mobile_enabled;
ALTER TABLE devices
    DROP COLUMN mobile_enrollment_id,
    DROP COLUMN mobile_credential_hash;

COMMIT;
