BEGIN;

DROP TRIGGER count_topic_subscribers_insert ON user_topic_subscriptions;
DROP TRIGGER count_topic_subscribers_update ON user_topic_subscriptions;
DROP TRIGGER count_topic_subscribers_delete ON user_topic_subscriptions;
DROP FUNCTION update_topic_subscriber_counts();
DROP FUNCTION topic_subscriber_shard(UUID);
DROP TABLE topic_subscriber_counts;

COMMIT;
