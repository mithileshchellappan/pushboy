BEGIN;

ALTER TABLE topics ADD COLUMN push_generation uuid;
ALTER TABLE topics ALTER COLUMN push_generation SET DEFAULT gen_random_uuid();

ALTER TABLE publish_jobs
    ADD COLUMN expires_at timestamptz,
    ADD COLUMN topic_generation uuid,
    ADD COLUMN scan_complete boolean NOT NULL DEFAULT true,
    ADD COLUMN scan_user_uid uuid,
    ADD COLUMN scan_device_id uuid;

ALTER TABLE delivery_receipts ADD COLUMN legacy_job_id text;
UPDATE delivery_receipts SET legacy_job_id = job_id WHERE tenant_id IS NULL;
ALTER TABLE delivery_receipts
    ADD CONSTRAINT delivery_receipts_legacy_job_check CHECK (
        legacy_job_id IS NOT DISTINCT FROM CASE WHEN tenant_id IS NULL THEN job_id END
    ),
    ADD CONSTRAINT delivery_receipts_legacy_job_fkey FOREIGN KEY (legacy_job_id)
        REFERENCES publish_jobs(id) ON DELETE CASCADE,
    DROP CONSTRAINT delivery_receipts_job_id_fkey;
CREATE INDEX delivery_receipts_legacy_job_idx ON delivery_receipts (legacy_job_id)
    WHERE legacy_job_id IS NOT NULL;

CREATE INDEX subscriptions_normal_page_idx ON user_topic_subscriptions (tenant_id, topic_id, user_uid)
    WHERE normal_subscribed_at IS NOT NULL AND tenant_id IS NOT NULL;
CREATE UNIQUE INDEX delivery_receipts_job_device_idx ON delivery_receipts (job_id, device_id)
    WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL;

DROP INDEX delivery_receipts_job_page_idx;
CREATE INDEX delivery_receipts_job_page_idx ON delivery_receipts (job_id, id) WHERE status <> 'PENDING';

COMMIT;
