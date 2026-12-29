BEGIN;

ALTER TABLE user_topic_subscriptions
    DROP CONSTRAINT user_topic_subscriptions_user_id_topic_id_key,
    DROP CONSTRAINT user_topic_subscriptions_legacy_normal_subscription_id_key,
    DROP CONSTRAINT user_topic_subscriptions_legacy_la_subscription_id_key;

DROP INDEX idx_user_topic_subscriptions_user_id,
    idx_user_topic_subscriptions_user_topic_created;

CREATE UNIQUE INDEX user_topic_subscriptions_legacy_user_topic_idx
    ON user_topic_subscriptions (user_id, topic_id) WHERE user_id IS NOT NULL;
CREATE UNIQUE INDEX user_topic_subscriptions_legacy_normal_id_idx
    ON user_topic_subscriptions (legacy_normal_subscription_id) WHERE legacy_normal_subscription_id IS NOT NULL;
CREATE UNIQUE INDEX user_topic_subscriptions_legacy_la_id_idx
    ON user_topic_subscriptions (legacy_la_subscription_id) WHERE legacy_la_subscription_id IS NOT NULL;

COMMIT;
