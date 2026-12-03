BEGIN;

ALTER TABLE delivery_receipts
    ADD COLUMN la_attempt_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN la_retry_at TIMESTAMPTZ,
    ADD CONSTRAINT delivery_receipts_la_retry_check CHECK (
        la_attempt_count >= 0
        AND (la_dispatch_id IS NOT NULL OR la_attempt_count = 0)
        AND (la_retry_at IS NULL OR (la_dispatch_id IS NOT NULL AND status = 'PENDING' AND la_attempt_count > 0))
    ) NOT VALID;

COMMIT;
