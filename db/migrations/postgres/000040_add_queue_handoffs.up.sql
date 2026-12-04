BEGIN;

CREATE TABLE queue_handoffs (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    lane TEXT NOT NULL,
    stage TEXT NOT NULL,
    dedupe_key TEXT NOT NULL,
    payload JSONB NOT NULL,
    status TEXT NOT NULL DEFAULT 'PENDING',
    attempt_count INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 10,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_owner TEXT,
    lease_expires_at TIMESTAMPTZ,
    published_at TIMESTAMPTZ,
    dead_lettered_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT queue_handoffs_lane_check CHECK (lane IN ('push', 'live_activity')),
    CONSTRAINT queue_handoffs_stage_check CHECK (stage IN ('job', 'task', 'outcome')),
    CONSTRAINT queue_handoffs_dedupe_key_check CHECK (length(dedupe_key) BETWEEN 1 AND 256),
    CONSTRAINT queue_handoffs_payload_check CHECK (jsonb_typeof(payload) = 'object'),
    CONSTRAINT queue_handoffs_status_check CHECK (status IN ('PENDING', 'PUBLISHED', 'DEAD_LETTERED')),
    CONSTRAINT queue_handoffs_attempts_check CHECK (attempt_count >= 0 AND max_attempts > 0 AND attempt_count <= max_attempts),
    CONSTRAINT queue_handoffs_state_timestamps_check CHECK (
        (status = 'PENDING' AND published_at IS NULL AND dead_lettered_at IS NULL)
        OR (status = 'PUBLISHED' AND published_at IS NOT NULL AND dead_lettered_at IS NULL AND lease_owner IS NULL AND lease_expires_at IS NULL)
        OR (status = 'DEAD_LETTERED' AND dead_lettered_at IS NOT NULL AND published_at IS NULL AND lease_owner IS NULL AND lease_expires_at IS NULL)
    ),
    CONSTRAINT queue_handoffs_lease_check CHECK ((lease_owner IS NULL) = (lease_expires_at IS NULL)),
    CONSTRAINT queue_handoffs_lane_stage_dedupe_key UNIQUE (lane, stage, dedupe_key)
);

CREATE INDEX queue_handoffs_pending_due_idx
    ON queue_handoffs (lane, stage, next_attempt_at, id)
    WHERE status = 'PENDING';

CREATE INDEX queue_handoffs_tenant_status_idx
    ON queue_handoffs (tenant_id, status, created_at DESC, id DESC);

CREATE INDEX queue_handoffs_retention_idx
    ON queue_handoffs (published_at, id)
    WHERE status = 'PUBLISHED';

COMMIT;
