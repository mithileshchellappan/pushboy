BEGIN;

ALTER TABLE live_activity_tokens ADD COLUMN supports_update_token boolean
    CHECK (supports_update_token IS NULL OR (tenant_id IS NOT NULL AND platform = 'apns' AND token_type = 'start'));

UPDATE live_activity_jobs j SET expires_at = created_at + INTERVAL '8 hours', updated_at = now()
WHERE j.delivery_class = 'private' AND j.status = 'ACTIVE' AND j.expires_at > j.created_at + INTERVAL '8 hours'
    AND EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.platform = 'apns')
    AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.platform = 'fcm');

UPDATE live_activity_jobs j SET status = CASE WHEN j.expires_at <= d.completed_at THEN 'CLOSED' ELSE 'FAILED' END,
    closed_at = LEAST(j.expires_at, d.completed_at), updated_at = now()
FROM live_activity_dispatches d
WHERE j.tenant_id = d.tenant_id AND j.id = d.live_activity_job_id AND j.delivery_class = 'private'
    AND j.status = 'ACTIVE' AND j.ending_at IS NULL AND d.action = 'start' AND d.status IN ('COMPLETED', 'FAILED')
    AND d.completed_at IS NOT NULL AND d.success_count = 0 AND d.unknown_count = 0
    AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities i
        WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.state = 'active');

CREATE OR REPLACE FUNCTION close_private_la_topic_jobs() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    blocker record;
    end_dispatch_id text;
BEGIN
    SELECT j.id, j.activity_id INTO blocker FROM live_activity_jobs j
    WHERE j.tenant_id = OLD.tenant_id AND j.tenant_topic_id = OLD.id AND j.status = 'ACTIVE'
        AND j.expires_at > statement_timestamp()
    ORDER BY j.activity_id LIMIT 1 FOR UPDATE OF j;
    IF FOUND THEN
        -- A concurrent end may have committed while the activity lock was pending.
        SELECT d.id INTO end_dispatch_id FROM live_activity_dispatches d
        WHERE d.tenant_id = OLD.tenant_id AND d.live_activity_job_id = blocker.id AND d.action = 'end';
        RAISE EXCEPTION 'topic has an active private Live Activity' USING ERRCODE = 'PB001',
            DETAIL = json_build_object('activityId', blocker.activity_id, 'endDispatchId', end_dispatch_id)::text;
    END IF;
    UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = expires_at, updated_at = now()
    WHERE tenant_id = OLD.tenant_id AND tenant_topic_id = OLD.id AND status = 'ACTIVE';
    RETURN OLD;
END;
$$;

COMMIT;
