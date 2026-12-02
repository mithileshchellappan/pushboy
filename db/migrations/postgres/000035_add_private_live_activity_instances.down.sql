BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM live_activity_jobs WHERE tenant_id IS NOT NULL) THEN
        RAISE EXCEPTION 'Cannot remove private live activity storage while private job history exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER close_private_la_topic_jobs ON topics;
DROP FUNCTION close_private_la_topic_jobs();
DROP TRIGGER close_private_la_instances ON live_activity_jobs;
DROP FUNCTION close_private_la_instances();
DROP TRIGGER detach_private_la_on_installation_change ON tenant_devices;
DROP FUNCTION detach_private_la_on_installation_change();

ALTER TABLE delivery_receipts
    DROP COLUMN la_dispatch_id,
    DROP COLUMN la_instance_id,
    DROP COLUMN la_binding_version,
    DROP COLUMN la_claimed_at,
    DROP COLUMN la_admitted_at,
    ALTER COLUMN job_id SET NOT NULL;

ALTER TABLE live_activity_token_activities
    DROP CONSTRAINT live_activity_token_activities_activity_id_token_id_key,
    DROP COLUMN update_role,
    DROP COLUMN update_token_id,
    DROP COLUMN instance_id,
    DROP COLUMN tenant_id,
    DROP COLUMN job_id,
    DROP COLUMN device_id,
    DROP COLUMN original_user_uid,
    DROP COLUMN ownership_version,
    DROP COLUMN provider_config_id,
    DROP COLUMN platform,
    DROP COLUMN local_activity_id,
    DROP COLUMN membership_id,
    DROP COLUMN state,
    DROP COLUMN binding_version,
    ALTER COLUMN token_id SET NOT NULL,
    ADD PRIMARY KEY (activity_id, token_id);

ALTER TABLE user_topic_subscriptions DROP COLUMN la_membership_id;
ALTER TABLE live_activity_tokens DROP CONSTRAINT live_activity_tokens_private_binding_key;

ALTER TABLE live_activity_dispatches
    DROP COLUMN tenant_id,
    DROP COLUMN operation_id,
    DROP COLUMN request_digest,
    DROP COLUMN private_version,
    DROP COLUMN skipped_count,
    DROP COLUMN unknown_count;

ALTER TABLE live_activity_jobs
    DROP COLUMN tenant_id,
    DROP COLUMN user_uid,
    DROP COLUMN tenant_topic_id,
    DROP COLUMN delivery_class,
    DROP COLUMN ending_at,
    DROP COLUMN private_dispatch_version,
    ADD UNIQUE (activity_id),
    ADD CHECK (num_nonnulls(user_id, topic_id) = 1);

COMMIT;
