BEGIN;

LOCK TABLE users, topics, live_activity_channels, tenant_users, tenant_topics,
    tenant_live_activity_channels IN ACCESS EXCLUSIVE MODE;

ALTER TABLE tokens DROP CONSTRAINT tokens_user_id_fkey;
ALTER TABLE user_topic_subscriptions
    DROP CONSTRAINT user_topic_subscriptions_user_id_fkey,
    DROP CONSTRAINT user_topic_subscriptions_topic_id_fkey;
ALTER TABLE publish_jobs
    DROP CONSTRAINT publish_jobs_user_id_fkey,
    DROP CONSTRAINT publish_jobs_topic_id_fkey;
ALTER TABLE live_activity_tokens DROP CONSTRAINT live_activity_tokens_user_id_fkey;
ALTER TABLE live_activity_user_topic_subscriptions
    DROP CONSTRAINT live_activity_user_topic_subscriptions_user_id_fkey,
    DROP CONSTRAINT live_activity_user_topic_subscriptions_topic_id_fkey;
ALTER TABLE live_activity_jobs
    DROP CONSTRAINT live_activity_jobs_user_id_fkey,
    DROP CONSTRAINT live_activity_jobs_topic_id_fkey;
ALTER TABLE live_activity_channels DROP CONSTRAINT live_activity_channels_topic_id_fkey;

ALTER TABLE users
    DROP CONSTRAINT users_pkey,
    ALTER COLUMN id DROP NOT NULL,
    ALTER COLUMN created_at SET DEFAULT now(),
    ADD COLUMN tenant_id UUID REFERENCES tenants(id) ON DELETE RESTRICT,
    ADD COLUMN uid UUID,
    ADD COLUMN kind TEXT,
    ADD COLUMN creation_request_id UUID,
    ADD COLUMN creation_request_digest BYTEA,
    ADD CONSTRAINT users_legacy_id_key UNIQUE (id),
    ADD CONSTRAINT users_tenant_uid_key UNIQUE (tenant_id, uid),
    ADD CONSTRAINT users_scope_check CHECK (
        (tenant_id IS NULL AND id IS NOT NULL
            AND num_nonnulls(uid, kind, creation_request_id, creation_request_digest) = 0)
        OR (tenant_id IS NOT NULL AND id IS NULL AND uid IS NOT NULL
            AND kind IS NOT NULL AND kind IN ('anonymous', 'identified'))
    ),
    ADD CONSTRAINT users_creation_request_digest_check CHECK (
        (creation_request_id IS NULL AND creation_request_digest IS NULL)
        OR (creation_request_id IS NOT NULL AND creation_request_digest IS NOT NULL
            AND octet_length(creation_request_digest) = 32)
    );

CREATE UNIQUE INDEX users_creation_request_idx ON users (tenant_id, creation_request_id)
    WHERE creation_request_id IS NOT NULL;

CREATE INDEX users_tenant_list_idx ON users (tenant_id, created_at DESC, uid DESC)
    WHERE tenant_id IS NOT NULL;

CREATE INDEX publish_jobs_tenant_user_history_idx
    ON publish_jobs (tenant_id, user_uid, COALESCE(scheduled_at, created_at) DESC, id DESC)
    WHERE tenant_id IS NOT NULL;

ALTER TABLE topics
    DROP CONSTRAINT topics_pkey,
    ALTER COLUMN id SET NOT NULL,
    ADD COLUMN tenant_id UUID REFERENCES tenants(id) ON DELETE RESTRICT,
    ADD COLUMN legacy_id TEXT GENERATED ALWAYS AS (CASE WHEN tenant_id IS NULL THEN id END) STORED,
    ADD CONSTRAINT topics_legacy_id_key UNIQUE (legacy_id),
    ADD CONSTRAINT topics_tenant_id_key UNIQUE (tenant_id, id),
    ADD CONSTRAINT topics_tenant_name_key UNIQUE (tenant_id, name),
    DROP CONSTRAINT topics_name_key;

CREATE UNIQUE INDEX topics_legacy_name_idx ON topics (name) WHERE tenant_id IS NULL;

ALTER TABLE live_activity_channels
    ADD COLUMN tenant_id UUID,
    ADD COLUMN provider_config_id UUID,
    ADD COLUMN provider TEXT NOT NULL DEFAULT 'apns' CHECK (provider = 'apns'),
    ADD COLUMN provisioning_id UUID,
    ADD COLUMN state TEXT,
    ADD COLUMN deletion_attempt BIGINT NOT NULL DEFAULT 0 CHECK (deletion_attempt >= 0),
    ADD COLUMN legacy_topic_id TEXT GENERATED ALWAYS AS (CASE WHEN tenant_id IS NULL THEN topic_id END) STORED,
    ALTER COLUMN channel_id DROP NOT NULL,
    ALTER COLUMN created_at SET DEFAULT now(),
    DROP CONSTRAINT live_activity_channels_pkey,
    ALTER COLUMN activity_id SET NOT NULL,
    DROP CONSTRAINT live_activity_channels_channel_id_key,
    ADD CONSTRAINT live_activity_channels_legacy_topic_fkey
        FOREIGN KEY (legacy_topic_id) REFERENCES topics(legacy_id) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_channels_tenant_topic_fkey
        FOREIGN KEY (tenant_id, topic_id) REFERENCES topics(tenant_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_channels_tenant_provider_fkey
        FOREIGN KEY (tenant_id, provider_config_id, provider)
        REFERENCES provider_configs(tenant_id, id, provider) ON DELETE RESTRICT,
    ADD CONSTRAINT live_activity_channels_tenant_activity_key UNIQUE (tenant_id, activity_id),
    ADD CONSTRAINT live_activity_channels_tenant_route_channel_key UNIQUE (tenant_id, provider_config_id, channel_id),
    ADD CONSTRAINT live_activity_channels_scope_check CHECK (
        (tenant_id IS NULL AND num_nonnulls(provider_config_id, provisioning_id, state) = 0
            AND deletion_attempt = 0 AND channel_id IS NOT NULL)
        OR (tenant_id IS NOT NULL AND num_nonnulls(provider_config_id, provisioning_id, state) = 3
            AND length(activity_id) BETWEEN 1 AND 128 AND state IN ('provisioning', 'ambiguous', 'active', 'deleting')
            AND (channel_id IS NULL OR channel_id <> '')
            AND (state NOT IN ('active', 'deleting') OR channel_id IS NOT NULL)
            AND (state <> 'deleting' OR deletion_attempt > 0)
            AND (state <> 'provisioning' OR channel_id IS NULL))
    );

CREATE UNIQUE INDEX live_activity_channels_legacy_activity_idx ON live_activity_channels (activity_id) WHERE tenant_id IS NULL;
CREATE UNIQUE INDEX live_activity_channels_legacy_channel_idx ON live_activity_channels (channel_id) WHERE tenant_id IS NULL;
CREATE INDEX live_activity_channels_tenant_topic_idx ON live_activity_channels (tenant_id, topic_id) WHERE tenant_id IS NOT NULL;

INSERT INTO users (tenant_id, uid, kind, created_at, creation_request_id, creation_request_digest)
SELECT tenant_id, uid, kind, created_at, creation_request_id, creation_request_digest
FROM tenant_users;

INSERT INTO topics (tenant_id, id, name)
SELECT tenant_id, id, name FROM tenant_topics;

INSERT INTO live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, provider,
    channel_id, provisioning_id, state, deletion_attempt, created_at)
SELECT tenant_id, activity_id, topic_id, provider_config_id, provider,
    channel_id, provisioning_id, state, deletion_attempt, created_at
FROM tenant_live_activity_channels;

DO $$
BEGIN
    IF (SELECT count(*) FROM users WHERE tenant_id IS NOT NULL) <> (SELECT count(*) FROM tenant_users)
       OR (SELECT count(*) FROM topics WHERE tenant_id IS NOT NULL) <> (SELECT count(*) FROM tenant_topics)
       OR (SELECT count(*) FROM live_activity_channels WHERE tenant_id IS NOT NULL)
           <> (SELECT count(*) FROM tenant_live_activity_channels) THEN
        RAISE EXCEPTION 'tenant resource counts differ after consolidation';
    END IF;
END
$$;

ALTER TABLE tenant_user_identities
    DROP CONSTRAINT tenant_user_identities_tenant_id_user_uid_fkey,
    ADD FOREIGN KEY (tenant_id, user_uid) REFERENCES users(tenant_id, uid) ON DELETE CASCADE;

ALTER TABLE tenant_devices
    DROP CONSTRAINT tenant_devices_tenant_id_user_uid_fkey,
    ADD FOREIGN KEY (tenant_id, user_uid) REFERENCES users(tenant_id, uid) ON DELETE RESTRICT;

ALTER TABLE publish_jobs
    DROP CONSTRAINT publish_jobs_tenant_user_fkey,
    ADD CONSTRAINT publish_jobs_tenant_user_fkey
        FOREIGN KEY (tenant_id, user_uid) REFERENCES users(tenant_id, uid) ON DELETE RESTRICT,
    ADD CONSTRAINT publish_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    ADD CONSTRAINT publish_jobs_topic_id_fkey FOREIGN KEY (topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

ALTER TABLE tokens
    ADD CONSTRAINT tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;

ALTER TABLE user_topic_subscriptions
    ADD CONSTRAINT user_topic_subscriptions_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    ADD CONSTRAINT user_topic_subscriptions_topic_id_fkey
        FOREIGN KEY (topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

ALTER TABLE live_activity_tokens
    ADD CONSTRAINT live_activity_tokens_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;

ALTER TABLE live_activity_user_topic_subscriptions
    ADD CONSTRAINT live_activity_user_topic_subscriptions_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    ADD CONSTRAINT live_activity_user_topic_subscriptions_topic_id_fkey
        FOREIGN KEY (topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

ALTER TABLE live_activity_jobs
    ADD CONSTRAINT live_activity_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    ADD CONSTRAINT live_activity_jobs_topic_id_fkey FOREIGN KEY (topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

DROP TABLE tenant_live_activity_channels, tenant_topics, tenant_users;

COMMIT;
