BEGIN;

LOCK TABLE publish_jobs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM publish_jobs WHERE remaining_batches > 0
            AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
    ) THEN
        RAISE EXCEPTION 'Finish active push ranges before rollback' USING ERRCODE = '55000';
    END IF;
END $$;

DROP TABLE push_batches;
ALTER TABLE publish_jobs
    ADD COLUMN scan_user_uid uuid,
    ADD COLUMN scan_device_id uuid,
    DROP COLUMN remaining_batches,
    DROP COLUMN batch_count;

COMMIT;
