BEGIN;

LOCK TABLE user_topic_subscriptions IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back with tenant topic memberships'
            USING ERRCODE = '55000';
    END IF;
END
$$;

CREATE TABLE live_activity_user_topic_subscriptions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    topic_id TEXT NOT NULL REFERENCES topics(legacy_id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (user_id, topic_id)
);

INSERT INTO live_activity_user_topic_subscriptions (id, user_id, topic_id, created_at)
SELECT legacy_la_subscription_id, user_id, topic_id, la_subscribed_at
FROM user_topic_subscriptions
WHERE la_subscribed_at IS NOT NULL;

CREATE INDEX idx_live_activity_user_topic_subscriptions_user_id
    ON live_activity_user_topic_subscriptions(user_id);
CREATE INDEX idx_live_activity_user_topic_subscriptions_topic_id
    ON live_activity_user_topic_subscriptions(topic_id);

DELETE FROM user_topic_subscriptions WHERE normal_subscribed_at IS NULL;

ALTER TABLE user_topic_subscriptions
    DROP CONSTRAINT user_topic_subscriptions_scope_check,
    DROP CONSTRAINT user_topic_subscriptions_eligibility_check,
    DROP CONSTRAINT user_topic_subscriptions_legacy_normal_subscription_id_key,
    DROP COLUMN legacy_normal_topic_id,
    DROP COLUMN legacy_la_topic_id,
    DROP COLUMN tenant_id,
    DROP COLUMN user_uid,
    DROP COLUMN la_subscribed_at,
    DROP COLUMN legacy_la_subscription_id,
    ALTER COLUMN user_id SET NOT NULL,
    ALTER COLUMN normal_subscribed_at SET NOT NULL,
    ADD PRIMARY KEY (legacy_normal_subscription_id),
    ADD CONSTRAINT user_topic_subscriptions_topic_id_fkey
        FOREIGN KEY (topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

ALTER TABLE user_topic_subscriptions RENAME COLUMN legacy_normal_subscription_id TO id;
ALTER TABLE user_topic_subscriptions RENAME COLUMN normal_subscribed_at TO created_at;

CREATE INDEX idx_user_topic_subscriptions_topic_id ON user_topic_subscriptions(topic_id);
CREATE INDEX idx_user_topic_subscriptions_topic_user ON user_topic_subscriptions(topic_id, user_id);
CREATE INDEX idx_user_topic_subscriptions_topic_created_user
    ON user_topic_subscriptions(topic_id, created_at DESC, user_id DESC);

COMMIT;
