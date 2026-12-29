BEGIN;

ALTER TABLE publish_jobs ADD COLUMN coverage text NOT NULL DEFAULT 'legacy';
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM publish_jobs WHERE tenant_id IS NOT NULL AND completed_at IS NULL
            AND (batch_count > 0 OR scan_complete OR total_count > 0)
    ) THEN
        RAISE EXCEPTION 'Drain selected normal push jobs before upgrading' USING ERRCODE = '55000';
    END IF;
END $$;

UPDATE publish_jobs SET coverage = 'pending'
WHERE tenant_id IS NOT NULL AND completed_at IS NULL AND status IN ('SCHEDULED','QUEUED','IN_PROGRESS','DISPATCHED');
ALTER TABLE publish_jobs ALTER COLUMN coverage SET DEFAULT 'pending';
DELETE FROM push_batches;
DELETE FROM queue_handoffs WHERE lane = 'push' AND status = 'PENDING';

ALTER TABLE push_batches
    ADD COLUMN window_id uuid,
    ADD COLUMN window_signature uuid,
    ADD COLUMN next_uid uuid,
    ADD COLUMN next_device uuid,
    ADD COLUMN last_window boolean NOT NULL DEFAULT false,
    ADD COLUMN scanned boolean NOT NULL DEFAULT false,
    ADD COLUMN reservation_id uuid,
    ADD COLUMN reservation_generation bigint,
    ADD COLUMN reserved bit varying(500) NOT NULL DEFAULT B'',
    ADD COLUMN settled bit varying(500) NOT NULL DEFAULT B'',
    ADD COLUMN total_count integer NOT NULL DEFAULT 0,
    ADD COLUMN success_count integer NOT NULL DEFAULT 0,
    ADD COLUMN failure_count integer NOT NULL DEFAULT 0,
    ADD COLUMN skipped_count integer NOT NULL DEFAULT 0,
    ADD COLUMN unknown_count integer NOT NULL DEFAULT 0,
    ADD COLUMN stopped boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT push_batch_progress CHECK (
        bit_length(reserved) = bit_length(settled) AND (settled & reserved) = settled
        AND (window_id IS NULL) = (bit_length(reserved) = 0)
        AND (window_id IS NULL) = (window_signature IS NULL)
    );

DROP INDEX publish_jobs_tenant_active_idx, delivery_receipts_push_sending_idx;
CREATE INDEX push_batches_due_idx ON push_batches
    (greatest(available_at, lease_until), job_id) WHERE NOT complete;
CREATE INDEX publish_jobs_repair_idx ON publish_jobs (COALESCE(scheduled_at, created_at), id)
    WHERE tenant_id IS NOT NULL AND completed_at IS NULL AND status <> 'SCHEDULED' AND remaining_batches = 0;

CREATE TABLE push_windows (
    job_id text NOT NULL,
    tenant_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    id uuid NOT NULL,
    slots jsonb,
    signature uuid GENERATED ALWAYS AS (md5(slots::text)::uuid) STORED,
    keys bytea[] NOT NULL,
    PRIMARY KEY (job_id, tenant_id, ordinal, id),
    FOREIGN KEY (job_id, tenant_id, ordinal) REFERENCES push_batches ON DELETE CASCADE
);

CREATE FUNCTION push_window_keys(text, bytea[]) RETURNS bytea[] IMMUTABLE STRICT COST 9000 LANGUAGE SQL AS $$
    SELECT array_agg(uuid_send($1::uuid) || key) FROM unnest($2) x(key)
$$;
CREATE INDEX push_windows_keys_idx ON push_windows USING gin (push_window_keys(job_id, keys)) WITH (fastupdate=off);

CREATE TABLE push_exceptions (
    job_id text NOT NULL,
    tenant_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    id uuid NOT NULL,
    target jsonb NOT NULL,
    status text NOT NULL CHECK (status IN ('FAILED','UNKNOWN','PENDING')),
    reason text NOT NULL,
    dispatched_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    retry_at timestamptz,
    PRIMARY KEY (job_id, tenant_id, id),
    FOREIGN KEY (job_id, tenant_id) REFERENCES publish_jobs(id, tenant_id) ON DELETE CASCADE,
    CHECK ((status = 'PENDING') = (retry_at IS NOT NULL))
);
CREATE INDEX push_exceptions_retry_idx ON push_exceptions (job_id, tenant_id, ordinal, retry_at, id)
    WHERE retry_at IS NOT NULL;

COMMIT;
