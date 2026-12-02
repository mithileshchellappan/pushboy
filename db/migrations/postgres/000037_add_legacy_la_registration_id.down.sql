BEGIN;

LOCK TABLE live_activity_tokens IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM live_activity_tokens WHERE public_registration_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot remove mapped Live Activity registration IDs'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;

ALTER TABLE live_activity_tokens DROP COLUMN public_registration_id;

ALTER TABLE live_activity_token_activities
    DROP CONSTRAINT live_activity_token_activities_token_id_fkey,
    ADD CONSTRAINT live_activity_token_activities_token_id_fkey
        FOREIGN KEY (token_id) REFERENCES live_activity_tokens(id) ON DELETE CASCADE;

COMMIT;
