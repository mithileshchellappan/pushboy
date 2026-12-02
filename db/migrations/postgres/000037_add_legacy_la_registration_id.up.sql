BEGIN;

ALTER TABLE live_activity_tokens
    ADD COLUMN public_registration_id UUID,
    ADD CONSTRAINT live_activity_tokens_public_registration_check
        CHECK (public_registration_id IS NULL OR (tenant_id IS NOT NULL AND public_registration_id <> '00000000-0000-0000-0000-000000000000'));

CREATE UNIQUE INDEX live_activity_tokens_public_registration_idx
    ON live_activity_tokens(tenant_id, public_registration_id)
    WHERE public_registration_id IS NOT NULL;

ALTER TABLE live_activity_token_activities
    DROP CONSTRAINT live_activity_token_activities_token_id_fkey,
    ADD CONSTRAINT live_activity_token_activities_token_id_fkey
        FOREIGN KEY (token_id) REFERENCES live_activity_tokens(id) ON UPDATE CASCADE ON DELETE CASCADE;

UPDATE live_activity_tokens t
SET id = gen_random_uuid()::text
FROM tenant_devices d
JOIN users u ON u.tenant_id = d.tenant_id AND u.uid = d.user_uid
WHERE t.tenant_id = d.tenant_id AND t.device_id = d.id
    AND d.origin = 'legacy' AND u.deleted_at IS NOT NULL AND t.token = '';

COMMIT;
