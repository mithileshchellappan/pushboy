BEGIN;

LOCK TABLE publish_jobs IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_topic_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back tenant topic publish jobs while topic jobs exist' USING ERRCODE = '55000';
    END IF;
END
$$;

ALTER TABLE delivery_receipts
    DROP CONSTRAINT delivery_receipts_topic_recipient_check,
    DROP COLUMN normal_membership_id,
    DROP COLUMN user_uid;

ALTER TABLE user_topic_subscriptions
    DROP CONSTRAINT user_topic_subscriptions_normal_membership_check,
    DROP COLUMN normal_membership_id;

ALTER TABLE publish_jobs
    DROP CONSTRAINT chk_job_target,
    DROP CONSTRAINT publish_jobs_tenant_id_fkey,
    DROP COLUMN tenant_topic_id,
    ADD CONSTRAINT chk_job_target CHECK (
        (tenant_id IS NULL AND user_uid IS NULL AND num_nonnulls(topic_id, user_id) = 1)
        OR (topic_id IS NULL AND user_id IS NULL AND num_nonnulls(tenant_id, user_uid) = 2)
    );

DROP INDEX delivery_receipts_job_page_idx;
CREATE INDEX idx_delivery_receipts_job_id ON delivery_receipts (job_id);
CREATE INDEX delivery_receipts_tenant_job_page_idx ON delivery_receipts (tenant_id, job_id, id)
    WHERE tenant_id IS NOT NULL;

COMMIT;
