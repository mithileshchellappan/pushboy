BEGIN;

ALTER TABLE tenants ADD COLUMN mobile_enabled boolean NOT NULL DEFAULT false;
ALTER TABLE devices
    ADD COLUMN mobile_enrollment_id uuid,
    ADD COLUMN mobile_credential_hash bytea;

COMMIT;
