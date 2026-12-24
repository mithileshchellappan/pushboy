BEGIN;

ALTER TABLE user_topic_subscriptions
    DROP COLUMN legacy_normal_topic_id,
    DROP COLUMN legacy_la_topic_id,
    ADD COLUMN legacy_topic_id TEXT GENERATED ALWAYS AS (
        CASE WHEN tenant_id IS NULL THEN topic_id END
    ) STORED,
    ADD CONSTRAINT user_topic_subscriptions_legacy_topic_fkey
        FOREIGN KEY (legacy_topic_id) REFERENCES topics(legacy_id) ON DELETE CASCADE;

CREATE INDEX user_topic_subscriptions_legacy_topic_idx
    ON user_topic_subscriptions (legacy_topic_id)
    WHERE legacy_topic_id IS NOT NULL;

ANALYZE user_topic_subscriptions;

COMMIT;
