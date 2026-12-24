BEGIN;

LOCK TABLE publish_jobs IN SHARE MODE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM publish_jobs WHERE tenant_id IS NOT NULL
            AND status IN ('SCHEDULED', 'QUEUED', 'IN_PROGRESS', 'DISPATCHED')
            AND (NOT scan_complete OR expires_at IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'Finish pending push scans and expiring jobs before rollback' USING ERRCODE = '55000';
    END IF;
END $$;

ALTER TABLE delivery_receipts
    ADD CONSTRAINT delivery_receipts_job_id_fkey FOREIGN KEY (job_id) REFERENCES publish_jobs(id) ON DELETE CASCADE,
    DROP COLUMN legacy_job_id;

DROP INDEX delivery_receipts_job_device_idx, subscriptions_normal_page_idx;
ALTER TABLE publish_jobs
    DROP COLUMN expires_at,
    DROP COLUMN topic_generation,
    DROP COLUMN scan_complete,
    DROP COLUMN scan_user_uid,
    DROP COLUMN scan_device_id;
ALTER TABLE topics DROP COLUMN push_generation;

DROP INDEX delivery_receipts_job_page_idx;
CREATE INDEX delivery_receipts_job_page_idx ON delivery_receipts (job_id, id);

COMMIT;
