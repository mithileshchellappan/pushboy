BEGIN;

ALTER TABLE publish_jobs
    ADD COLUMN tenant_topic_id TEXT,
    ADD FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT,
    DROP CONSTRAINT chk_job_target,
    ADD CONSTRAINT chk_job_target CHECK (
        (tenant_id IS NULL AND user_uid IS NULL AND tenant_topic_id IS NULL AND num_nonnulls(topic_id, user_id) = 1)
        OR (tenant_id IS NOT NULL AND topic_id IS NULL AND user_id IS NULL AND num_nonnulls(user_uid, tenant_topic_id) = 1)
    );

ALTER TABLE user_topic_subscriptions ADD COLUMN normal_membership_id UUID;

UPDATE user_topic_subscriptions SET normal_membership_id = gen_random_uuid()
WHERE tenant_id IS NOT NULL AND normal_subscribed_at IS NOT NULL;

ALTER TABLE user_topic_subscriptions
    ADD CONSTRAINT user_topic_subscriptions_normal_membership_check CHECK (
        (normal_membership_id IS NOT NULL) = (tenant_id IS NOT NULL AND normal_subscribed_at IS NOT NULL)
    );

ALTER TABLE delivery_receipts
    ADD COLUMN user_uid UUID,
    ADD COLUMN normal_membership_id UUID,
    ADD CONSTRAINT delivery_receipts_topic_recipient_check CHECK (
        num_nonnulls(user_uid, normal_membership_id) = 0
        OR num_nonnulls(tenant_id, user_uid, normal_membership_id) = 3
    );

DROP INDEX idx_delivery_receipts_job_id, delivery_receipts_tenant_job_page_idx;
CREATE INDEX delivery_receipts_job_page_idx ON delivery_receipts (job_id, id);

COMMIT;
