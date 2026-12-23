BEGIN;

DROP INDEX user_topic_subscriptions_legacy_user_topic_idx,
    user_topic_subscriptions_legacy_normal_id_idx,
    user_topic_subscriptions_legacy_la_id_idx;

ALTER TABLE user_topic_subscriptions
    ADD UNIQUE (user_id, topic_id),
    ADD UNIQUE (legacy_normal_subscription_id),
    ADD UNIQUE (legacy_la_subscription_id);

CREATE INDEX idx_user_topic_subscriptions_user_id
    ON user_topic_subscriptions (user_id);
CREATE INDEX idx_user_topic_subscriptions_user_topic_created
    ON user_topic_subscriptions (user_id, topic_id, normal_subscribed_at);

COMMIT;
