BEGIN;

CREATE TYPE topic_push_recipient AS (
    ordinal integer, token_id text, device_id uuid, ownership_version bigint,
    registration_id uuid, registration_version bigint, provider_config_id uuid,
    credential_version bigint, user_uid uuid, normal_membership_id uuid
);

CREATE TABLE topic_push_pages (
    tenant_id uuid NOT NULL,
    job_id text NOT NULL,
    last_id text NOT NULL,
    recipients topic_push_recipient[] NOT NULL CHECK (cardinality(recipients) BETWEEN 1 AND 512),
    skipped_at timestamptz,
    PRIMARY KEY (job_id, last_id),
    FOREIGN KEY (job_id, tenant_id) REFERENCES publish_jobs(id, tenant_id) ON DELETE CASCADE
);

-- A UUIDv8 with the random job prefix and a 32-bit ordinal keeps receipt cursors stable across page expansion.
CREATE FUNCTION topic_push_receipt_id(job text, ordinal integer) RETURNS text
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT overlay(left(job, 28) placing '8' from 15 for 1) || lpad(to_hex(ordinal), 8, '0')
$$;

COMMIT;
