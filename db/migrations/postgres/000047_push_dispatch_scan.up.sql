BEGIN;

ALTER TABLE topics ADD COLUMN push_generation uuid;
ALTER TABLE topics ALTER COLUMN push_generation SET DEFAULT gen_random_uuid();

ALTER TABLE publish_jobs
    ADD COLUMN expires_at timestamptz,
    ADD COLUMN topic_generation uuid,
    ADD COLUMN scan_complete boolean NOT NULL DEFAULT true,
    ADD COLUMN scan_user_uid uuid,
    ADD COLUMN scan_device_id uuid;

CREATE INDEX subscriptions_normal_page_idx ON user_topic_subscriptions (tenant_id, topic_id, user_uid)
    WHERE normal_subscribed_at IS NOT NULL AND tenant_id IS NOT NULL;
CREATE UNIQUE INDEX delivery_receipts_job_device_idx ON delivery_receipts (device_id, job_id)
    WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL;

COMMIT;
