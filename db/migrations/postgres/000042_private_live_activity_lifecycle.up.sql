BEGIN;

ALTER TABLE live_activity_tokens ADD COLUMN supports_update_token boolean
    CHECK (supports_update_token IS NULL OR (tenant_id IS NOT NULL AND platform = 'apns' AND token_type = 'start'));

UPDATE live_activity_jobs j SET status = 'FAILED', closed_at = now(), updated_at = now()
FROM live_activity_dispatches d
WHERE j.tenant_id = d.tenant_id AND j.id = d.live_activity_job_id AND j.delivery_class = 'private'
    AND j.status = 'ACTIVE' AND j.ending_at IS NULL AND d.action = 'start' AND d.status IN ('COMPLETED', 'FAILED')
    AND d.success_count = 0 AND d.unknown_count = 0
    AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.state = 'active');

UPDATE live_activity_jobs j SET expires_at = created_at + INTERVAL '8 hours', updated_at = now()
WHERE j.delivery_class = 'private' AND j.status = 'ACTIVE' AND j.expires_at > j.created_at + INTERVAL '8 hours'
    AND EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.platform = 'apns')
    AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.platform = 'fcm');

CREATE OR REPLACE FUNCTION close_private_la_topic_jobs() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    blocker record;
BEGIN
    SELECT j.activity_id, (SELECT d.id FROM live_activity_dispatches d
        WHERE d.tenant_id = j.tenant_id AND d.live_activity_job_id = j.id AND d.action = 'end') AS end_dispatch
    INTO blocker FROM live_activity_jobs j
    WHERE j.tenant_id = OLD.tenant_id AND j.tenant_topic_id = OLD.id AND j.status = 'ACTIVE'
        AND j.expires_at > statement_timestamp()
    ORDER BY j.activity_id LIMIT 1 FOR UPDATE OF j;
    IF FOUND THEN
        RAISE EXCEPTION 'topic has an active private Live Activity' USING ERRCODE = 'PB001',
            DETAIL = json_build_object('activityId', blocker.activity_id, 'endDispatchId', blocker.end_dispatch)::text;
    END IF;
    UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = expires_at, updated_at = now()
    WHERE tenant_id = OLD.tenant_id AND tenant_topic_id = OLD.id AND status = 'ACTIVE';
    RETURN OLD;
END;
$$;

COMMIT;
