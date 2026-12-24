BEGIN;

ALTER TABLE publish_jobs
    ADD COLUMN batch_count smallint NOT NULL DEFAULT 0 CHECK (batch_count BETWEEN 0 AND 256),
    ADD COLUMN remaining_batches smallint NOT NULL DEFAULT 0 CHECK (remaining_batches BETWEEN 0 AND batch_count);

CREATE TABLE push_batches (
    job_id text NOT NULL,
    tenant_id uuid NOT NULL,
    ordinal smallint NOT NULL CHECK (ordinal BETWEEN 0 AND 255),
    lower_uid uuid NOT NULL,
    upper_uid uuid CHECK (upper_uid > lower_uid),
    cursor_uid uuid,
    cursor_device uuid,
    available_at timestamptz NOT NULL DEFAULT '-infinity',
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    page_failures smallint NOT NULL DEFAULT 0,
    complete boolean NOT NULL DEFAULT false,
    PRIMARY KEY (job_id, tenant_id, ordinal),
    FOREIGN KEY (job_id, tenant_id) REFERENCES publish_jobs(id, tenant_id) ON DELETE CASCADE
);

CREATE INDEX push_batches_open_idx ON push_batches (job_id, tenant_id) WHERE NOT complete;

WITH partial AS (
    UPDATE publish_jobs SET batch_count = 1, remaining_batches = 1
    WHERE tenant_id IS NOT NULL AND NOT scan_complete AND scan_user_uid IS NOT NULL
        AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
    RETURNING id, tenant_id, scan_user_uid, scan_device_id
)
INSERT INTO push_batches (job_id, tenant_id, ordinal, lower_uid, cursor_uid, cursor_device)
SELECT id, tenant_id, 0, '00000000-0000-0000-0000-000000000000', scan_user_uid, scan_device_id FROM partial;

ALTER TABLE publish_jobs DROP COLUMN scan_user_uid, DROP COLUMN scan_device_id;

COMMIT;
