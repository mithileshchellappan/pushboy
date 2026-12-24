BEGIN;

LOCK TABLE topics, user_topic_subscriptions IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE topic_subscriber_counts (
    tenant_id UUID NOT NULL,
    topic_id TEXT NOT NULL,
    shard SMALLINT NOT NULL CHECK (shard BETWEEN 0 AND 15),
    subscribers BIGINT NOT NULL CHECK (subscribers >= 0),
    PRIMARY KEY (tenant_id, topic_id, shard),
    FOREIGN KEY (tenant_id, topic_id) REFERENCES topics(tenant_id, id) ON DELETE CASCADE
);

CREATE FUNCTION topic_subscriber_shard(UUID) RETURNS SMALLINT LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT (get_byte(uuid_send($1), 15) % 16)::smallint;
$$;

INSERT INTO topic_subscriber_counts (tenant_id, topic_id, shard, subscribers)
SELECT tenant_id, topic_id, topic_subscriber_shard(user_uid), count(*)
FROM user_topic_subscriptions
WHERE tenant_id IS NOT NULL AND normal_subscribed_at IS NOT NULL
GROUP BY 1, 2, 3;

CREATE FUNCTION update_topic_subscriber_counts() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NOT EXISTS (
            SELECT 1 FROM old_memberships o FULL JOIN new_memberships n USING (tenant_id, user_uid, topic_id)
            WHERE (o.normal_subscribed_at IS NULL) <> (n.normal_subscribed_at IS NULL)
        ) THEN
            RETURN NULL;
        END IF;
    END IF;

    IF TG_OP <> 'INSERT' THEN
        WITH removed AS (
            SELECT tenant_id, topic_id, topic_subscriber_shard(user_uid) AS shard, count(*) AS n
            FROM old_memberships
            WHERE tenant_id IS NOT NULL AND normal_subscribed_at IS NOT NULL
            GROUP BY 1, 2, 3
        ), locked AS (
            SELECT c.tenant_id, c.topic_id, c.shard, r.n
            FROM topic_subscriber_counts c JOIN removed r USING (tenant_id, topic_id, shard)
            ORDER BY c.tenant_id, c.topic_id, c.shard
            FOR NO KEY UPDATE OF c
        )
        UPDATE topic_subscriber_counts c
        SET subscribers = c.subscribers - locked.n
        FROM locked
        WHERE c.tenant_id = locked.tenant_id AND c.topic_id = locked.topic_id AND c.shard = locked.shard;
    END IF;

    IF TG_OP <> 'DELETE' THEN
        INSERT INTO topic_subscriber_counts (tenant_id, topic_id, shard, subscribers)
        SELECT tenant_id, topic_id, topic_subscriber_shard(user_uid), count(*)
        FROM new_memberships
        WHERE tenant_id IS NOT NULL AND normal_subscribed_at IS NOT NULL
        GROUP BY 1, 2, 3 ORDER BY 1, 2, 3
        ON CONFLICT (tenant_id, topic_id, shard) DO UPDATE
        SET subscribers = topic_subscriber_counts.subscribers + EXCLUDED.subscribers;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER count_topic_subscribers_insert AFTER INSERT ON user_topic_subscriptions
    REFERENCING NEW TABLE AS new_memberships
    FOR EACH STATEMENT EXECUTE FUNCTION update_topic_subscriber_counts();
CREATE TRIGGER count_topic_subscribers_update AFTER UPDATE ON user_topic_subscriptions
    REFERENCING OLD TABLE AS old_memberships NEW TABLE AS new_memberships
    FOR EACH STATEMENT EXECUTE FUNCTION update_topic_subscriber_counts();
CREATE TRIGGER count_topic_subscribers_delete AFTER DELETE ON user_topic_subscriptions
    REFERENCING OLD TABLE AS old_memberships
    FOR EACH STATEMENT EXECUTE FUNCTION update_topic_subscriber_counts();

COMMIT;
