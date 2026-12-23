BEGIN;

ALTER TABLE user_topic_subscriptions
    DROP COLUMN legacy_topic_id,
    ADD COLUMN legacy_normal_topic_id TEXT GENERATED ALWAYS AS (
        CASE WHEN tenant_id IS NULL AND normal_subscribed_at IS NOT NULL THEN topic_id END
    ) STORED,
    ADD COLUMN legacy_la_topic_id TEXT GENERATED ALWAYS AS (
        CASE WHEN tenant_id IS NULL AND la_subscribed_at IS NOT NULL THEN topic_id END
    ) STORED,
    ADD CONSTRAINT user_topic_subscriptions_legacy_normal_topic_fkey
        FOREIGN KEY (legacy_normal_topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE,
    ADD CONSTRAINT user_topic_subscriptions_legacy_la_topic_fkey
        FOREIGN KEY (legacy_la_topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

CREATE INDEX user_topic_subscriptions_normal_fanout_idx
    ON user_topic_subscriptions (legacy_normal_topic_id, user_id)
    WHERE legacy_normal_topic_id IS NOT NULL;
CREATE INDEX user_topic_subscriptions_la_fanout_idx
    ON user_topic_subscriptions (legacy_la_topic_id, user_id)
    WHERE legacy_la_topic_id IS NOT NULL;
CREATE INDEX user_topic_subscriptions_legacy_subscribers_idx
    ON user_topic_subscriptions (legacy_normal_topic_id, normal_subscribed_at DESC, user_id DESC)
    WHERE legacy_normal_topic_id IS NOT NULL;

ANALYZE user_topic_subscriptions;

COMMIT;
