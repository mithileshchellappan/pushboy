BEGIN;

LOCK TABLE user_topic_subscriptions, live_activity_user_topic_subscriptions IN ACCESS EXCLUSIVE MODE;

ALTER TABLE user_topic_subscriptions RENAME COLUMN id TO legacy_normal_subscription_id;
ALTER TABLE user_topic_subscriptions RENAME COLUMN created_at TO normal_subscribed_at;

ALTER TABLE user_topic_subscriptions
    DROP CONSTRAINT user_topic_subscriptions_pkey,
    DROP CONSTRAINT user_topic_subscriptions_topic_id_fkey,
    ALTER COLUMN user_id DROP NOT NULL,
    ALTER COLUMN legacy_normal_subscription_id DROP NOT NULL,
    ALTER COLUMN normal_subscribed_at DROP NOT NULL,
    ADD COLUMN tenant_id UUID,
    ADD COLUMN user_uid UUID,
    ADD COLUMN la_subscribed_at TIMESTAMPTZ,
    ADD COLUMN legacy_la_subscription_id TEXT,
    ADD COLUMN legacy_normal_topic_id TEXT GENERATED ALWAYS AS (
        CASE WHEN tenant_id IS NULL AND normal_subscribed_at IS NOT NULL THEN topic_id END
    ) STORED,
    ADD COLUMN legacy_la_topic_id TEXT GENERATED ALWAYS AS (
        CASE WHEN tenant_id IS NULL AND la_subscribed_at IS NOT NULL THEN topic_id END
    ) STORED,
    ADD UNIQUE (legacy_normal_subscription_id),
    ADD UNIQUE (legacy_la_subscription_id),
    ADD UNIQUE (tenant_id, user_uid, topic_id),
    ADD CONSTRAINT user_topic_subscriptions_eligibility_check CHECK (
        normal_subscribed_at IS NOT NULL OR la_subscribed_at IS NOT NULL
    ),
    ADD CONSTRAINT user_topic_subscriptions_scope_check CHECK (
        (tenant_id IS NULL AND user_id IS NOT NULL AND user_uid IS NULL
            AND (normal_subscribed_at IS NULL) = (legacy_normal_subscription_id IS NULL)
            AND (la_subscribed_at IS NULL) = (legacy_la_subscription_id IS NULL))
        OR (tenant_id IS NOT NULL AND user_uid IS NOT NULL AND user_id IS NULL
            AND legacy_normal_subscription_id IS NULL AND legacy_la_subscription_id IS NULL)
    ),
    ADD CONSTRAINT user_topic_subscriptions_legacy_normal_topic_fkey
        FOREIGN KEY (legacy_normal_topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_topic_subscriptions_legacy_la_topic_fkey
        FOREIGN KEY (legacy_la_topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_topic_subscriptions_tenant_user_fkey
        FOREIGN KEY (tenant_id, user_uid) REFERENCES users(tenant_id, uid) ON DELETE CASCADE,
    ADD CONSTRAINT user_topic_subscriptions_tenant_topic_fkey
        FOREIGN KEY (tenant_id, topic_id) REFERENCES topics(tenant_id, id) ON DELETE CASCADE;

INSERT INTO user_topic_subscriptions (user_id, topic_id, legacy_la_subscription_id, la_subscribed_at)
SELECT user_id, topic_id, id, created_at
FROM live_activity_user_topic_subscriptions
ON CONFLICT (user_id, topic_id) DO UPDATE SET
    legacy_la_subscription_id = EXCLUDED.legacy_la_subscription_id,
    la_subscribed_at = EXCLUDED.la_subscribed_at;

DROP TABLE live_activity_user_topic_subscriptions;
DROP INDEX idx_user_topic_subscriptions_topic_id, idx_user_topic_subscriptions_topic_user,
    idx_user_topic_subscriptions_topic_created_user;

CREATE INDEX user_topic_subscriptions_normal_fanout_idx
    ON user_topic_subscriptions (legacy_normal_topic_id, user_id)
    WHERE legacy_normal_topic_id IS NOT NULL;
CREATE INDEX user_topic_subscriptions_la_fanout_idx
    ON user_topic_subscriptions (legacy_la_topic_id, user_id)
    WHERE legacy_la_topic_id IS NOT NULL;
CREATE INDEX user_topic_subscriptions_legacy_subscribers_idx
    ON user_topic_subscriptions (legacy_normal_topic_id, normal_subscribed_at DESC, user_id DESC)
    WHERE legacy_normal_topic_id IS NOT NULL;

CREATE INDEX user_topic_subscriptions_tenant_topic_idx
    ON user_topic_subscriptions (tenant_id, topic_id) WHERE tenant_id IS NOT NULL;

ANALYZE user_topic_subscriptions;

COMMIT;
