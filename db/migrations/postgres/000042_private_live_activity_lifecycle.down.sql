BEGIN;

LOCK TABLE live_activity_tokens IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM live_activity_tokens WHERE supports_update_token <> supports_broadcast_channels) THEN
        RAISE EXCEPTION 'cannot discard independent Live Activity update-token capabilities' USING ERRCODE = '55000';
    END IF;
END;
$$;
ALTER TABLE live_activity_tokens DROP COLUMN supports_update_token;

CREATE OR REPLACE FUNCTION close_private_la_topic_jobs() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = now(), updated_at = now()
    WHERE tenant_id = OLD.tenant_id AND tenant_topic_id = OLD.id AND status = 'ACTIVE';
    RETURN OLD;
END;
$$;

COMMIT;
