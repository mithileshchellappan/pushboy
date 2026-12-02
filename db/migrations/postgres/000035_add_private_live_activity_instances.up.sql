BEGIN;

ALTER TABLE live_activity_jobs
    DROP CONSTRAINT live_activity_jobs_activity_id_key,
    DROP CONSTRAINT live_activity_jobs_check,
    ADD COLUMN tenant_id UUID REFERENCES tenants(id) ON DELETE RESTRICT,
    ADD COLUMN user_uid UUID,
    ADD COLUMN tenant_topic_id TEXT,
    ADD COLUMN delivery_class TEXT,
    ADD COLUMN ending_at TIMESTAMPTZ,
    ADD COLUMN private_dispatch_version BIGINT,
    ADD CONSTRAINT live_activity_jobs_tenant_user_fk
        FOREIGN KEY (tenant_id, user_uid) REFERENCES users(tenant_id, uid) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_jobs_tenant_activity_key UNIQUE (tenant_id, activity_id),
    ADD CONSTRAINT live_activity_jobs_tenant_id_key UNIQUE (tenant_id, id),
    ADD CONSTRAINT live_activity_jobs_tenant_instance_key UNIQUE (tenant_id, id, activity_id),
    ADD CONSTRAINT live_activity_jobs_target_check CHECK (
        (num_nonnulls(tenant_id, user_uid, tenant_topic_id, delivery_class, ending_at, private_dispatch_version) = 0
            AND num_nonnulls(user_id, topic_id) = 1)
        OR (num_nonnulls(tenant_id, delivery_class, private_dispatch_version) = 3
            AND num_nonnulls(user_uid, tenant_topic_id) = 1 AND num_nonnulls(user_id, topic_id) = 0
            AND delivery_class = 'private' AND private_dispatch_version > 0)
    );

CREATE UNIQUE INDEX live_activity_jobs_legacy_activity_idx ON live_activity_jobs(activity_id) WHERE tenant_id IS NULL;
CREATE UNIQUE INDEX live_activity_jobs_private_user_idx ON live_activity_jobs(tenant_id, user_uid, activity_type)
    WHERE user_uid IS NOT NULL AND status = 'ACTIVE' AND closed_at IS NULL AND ending_at IS NULL;
CREATE UNIQUE INDEX live_activity_jobs_private_topic_idx ON live_activity_jobs(tenant_id, tenant_topic_id, activity_type)
    WHERE tenant_topic_id IS NOT NULL AND status = 'ACTIVE' AND closed_at IS NULL AND ending_at IS NULL;

ALTER TABLE live_activity_dispatches
    ADD COLUMN tenant_id UUID,
    ADD COLUMN operation_id UUID,
    ADD COLUMN request_digest BYTEA,
    ADD COLUMN private_version BIGINT,
    ADD COLUMN skipped_count INTEGER NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
    ADD COLUMN unknown_count INTEGER NOT NULL DEFAULT 0 CHECK (unknown_count >= 0),
    ADD UNIQUE (tenant_id, id),
    ADD UNIQUE (tenant_id, operation_id),
    ADD FOREIGN KEY (tenant_id, live_activity_job_id) REFERENCES live_activity_jobs(tenant_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT live_activity_dispatches_tenant_check CHECK (
        num_nonnulls(tenant_id, operation_id, request_digest, private_version) = 0
        OR (num_nonnulls(tenant_id, operation_id, request_digest, private_version) = 4
            AND octet_length(request_digest) = 32 AND private_version > 0)
    );
CREATE INDEX live_activity_dispatches_private_pending_idx ON live_activity_dispatches(created_at, id)
    WHERE tenant_id IS NOT NULL AND status = 'DISPATCHED';

ALTER TABLE live_activity_tokens
    ADD CONSTRAINT live_activity_tokens_private_binding_key
        UNIQUE (tenant_id, device_id, provider_config_id, platform, id, token_type);

ALTER TABLE user_topic_subscriptions ADD COLUMN la_membership_id UUID;
UPDATE user_topic_subscriptions SET la_membership_id = gen_random_uuid()
WHERE tenant_id IS NOT NULL AND la_subscribed_at IS NOT NULL;
ALTER TABLE user_topic_subscriptions ADD CONSTRAINT user_topic_subscriptions_la_membership_check
    CHECK ((la_membership_id IS NOT NULL) = (tenant_id IS NOT NULL AND la_subscribed_at IS NOT NULL));

ALTER TABLE live_activity_token_activities
    DROP CONSTRAINT live_activity_token_activities_pkey,
    ALTER COLUMN token_id DROP NOT NULL,
    ADD UNIQUE (activity_id, token_id),
    ADD COLUMN update_token_id TEXT,
    ADD COLUMN instance_id UUID,
    ADD COLUMN tenant_id UUID,
    ADD COLUMN job_id TEXT,
    ADD COLUMN device_id UUID,
    ADD COLUMN original_user_uid UUID,
    ADD COLUMN ownership_version BIGINT,
    ADD COLUMN provider_config_id UUID,
    ADD COLUMN platform TEXT,
    ADD COLUMN local_activity_id TEXT,
    ADD COLUMN membership_id UUID,
    ADD COLUMN state TEXT,
    ADD COLUMN binding_version BIGINT,
    ADD COLUMN update_role TEXT GENERATED ALWAYS AS (CASE WHEN tenant_id IS NOT NULL THEN 'update' END) STORED,
    ADD UNIQUE (tenant_id, instance_id),
    ADD UNIQUE (tenant_id, job_id, device_id, ownership_version),
    ADD FOREIGN KEY (tenant_id, job_id, activity_id) REFERENCES live_activity_jobs(tenant_id, id, activity_id) ON DELETE CASCADE,
    ADD FOREIGN KEY (tenant_id, device_id) REFERENCES tenant_devices(tenant_id, id) ON DELETE RESTRICT,
    ADD FOREIGN KEY (tenant_id, original_user_uid) REFERENCES users(tenant_id, uid) ON DELETE RESTRICT,
    ADD FOREIGN KEY (tenant_id, provider_config_id, platform) REFERENCES provider_configs(tenant_id, id, provider) ON DELETE RESTRICT,
    ADD FOREIGN KEY (tenant_id, device_id, provider_config_id, platform, update_token_id, update_role)
        REFERENCES live_activity_tokens(tenant_id, device_id, provider_config_id, platform, id, token_type) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_token_activities_scope_check CHECK (
        (token_id IS NOT NULL AND
            num_nonnulls(instance_id, tenant_id, job_id, device_id, original_user_uid, ownership_version,
                provider_config_id, platform, update_token_id, local_activity_id, membership_id, state, binding_version) = 0)
        OR (token_id IS NULL AND num_nonnulls(instance_id, tenant_id, job_id, device_id, original_user_uid, ownership_version,
                provider_config_id, platform, state, binding_version) = 10
            AND ownership_version >= 1 AND binding_version >= 0
            AND state IN ('start_requested', 'active', 'ended', 'detached')
            AND (state <> 'active' OR update_token_id IS NOT NULL)
            AND (update_token_id IS NOT NULL OR binding_version = 0)
            AND (binding_version > 0 OR update_token_id IS NULL OR platform = 'fcm'))
    );

CREATE UNIQUE INDEX live_activity_token_activities_apns_idx
    ON live_activity_token_activities(tenant_id, update_token_id) WHERE platform = 'apns' AND state = 'active';
CREATE UNIQUE INDEX live_activity_token_activities_local_idx
    ON live_activity_token_activities(tenant_id, device_id, local_activity_id)
    WHERE local_activity_id IS NOT NULL AND state = 'active';
CREATE INDEX live_activity_token_activities_device_idx
    ON live_activity_token_activities(tenant_id, device_id)
    WHERE state IN ('start_requested', 'active');

ALTER TABLE delivery_receipts
    ALTER COLUMN job_id DROP NOT NULL,
    ADD COLUMN la_dispatch_id TEXT,
    ADD COLUMN la_instance_id UUID,
    ADD COLUMN la_binding_version BIGINT,
    ADD COLUMN la_claimed_at TIMESTAMPTZ,
    ADD COLUMN la_admitted_at TIMESTAMPTZ,
    ADD FOREIGN KEY (tenant_id, la_dispatch_id) REFERENCES live_activity_dispatches(tenant_id, id) ON DELETE CASCADE,
    ADD FOREIGN KEY (tenant_id, la_instance_id) REFERENCES live_activity_token_activities(tenant_id, instance_id) ON DELETE CASCADE,
    ADD CONSTRAINT delivery_receipts_lane_check CHECK (
        (job_id IS NOT NULL AND num_nonnulls(la_dispatch_id, la_instance_id, la_binding_version, la_claimed_at, la_admitted_at) = 0)
        OR (job_id IS NULL AND num_nonnulls(tenant_id, la_dispatch_id, la_instance_id, la_binding_version) = 4
            AND la_binding_version >= 0 AND (claim_id IS NULL) = (la_claimed_at IS NULL)
            AND (la_admitted_at IS NULL OR la_claimed_at IS NOT NULL))
    );

CREATE UNIQUE INDEX delivery_receipts_la_dispatch_instance_idx
    ON delivery_receipts(tenant_id, la_dispatch_id, la_instance_id) WHERE la_dispatch_id IS NOT NULL;
CREATE INDEX delivery_receipts_la_pending_idx
    ON delivery_receipts(tenant_id, la_dispatch_id, id) WHERE la_dispatch_id IS NOT NULL AND status = 'PENDING';
CREATE INDEX delivery_receipts_la_sending_idx
    ON delivery_receipts(la_claimed_at, tenant_id, la_dispatch_id) WHERE la_dispatch_id IS NOT NULL AND status = 'SENDING';

CREATE FUNCTION detach_private_la_on_installation_change() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    UPDATE live_activity_token_activities
    SET state = 'detached', last_seen_at = now()
    WHERE tenant_id = NEW.tenant_id AND device_id = NEW.id AND state IN ('start_requested', 'active')
      AND (NEW.retired_at IS NOT NULL OR original_user_uid <> NEW.user_uid OR ownership_version <> NEW.ownership_version);
    RETURN NULL;
END;
$$;
CREATE TRIGGER detach_private_la_on_installation_change
    AFTER UPDATE OF user_uid, ownership_version, retired_at ON tenant_devices
    FOR EACH ROW EXECUTE FUNCTION detach_private_la_on_installation_change();

CREATE FUNCTION close_private_la_instances() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    UPDATE live_activity_token_activities
    SET state = 'ended', last_seen_at = now()
    WHERE tenant_id = NEW.tenant_id AND job_id = NEW.id AND state IN ('start_requested', 'active');
    RETURN NULL;
END;
$$;
CREATE TRIGGER close_private_la_instances AFTER UPDATE OF status ON live_activity_jobs FOR EACH ROW
    WHEN (OLD.status = 'ACTIVE' AND NEW.status <> 'ACTIVE' AND NEW.delivery_class = 'private')
    EXECUTE FUNCTION close_private_la_instances();

CREATE FUNCTION close_private_la_topic_jobs() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = now(), updated_at = now()
    WHERE tenant_id = OLD.tenant_id AND tenant_topic_id = OLD.id AND status = 'ACTIVE';
    RETURN OLD;
END;
$$;
CREATE TRIGGER close_private_la_topic_jobs BEFORE DELETE ON topics FOR EACH ROW
    WHEN (OLD.tenant_id IS NOT NULL) EXECUTE FUNCTION close_private_la_topic_jobs();

COMMIT;
