DO $$
BEGIN
    LOCK TABLE delivery_receipts IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (
        SELECT 1 FROM delivery_receipts
        WHERE la_dispatch_id IS NOT NULL
          AND ((status = 'PENDING' AND la_retry_at IS NOT NULL) OR (status = 'SENDING' AND la_attempt_count > 1))
    ) THEN
        RAISE EXCEPTION 'cannot downgrade while private Live Activity retries are pending or in flight' USING ERRCODE = '55000';
    END IF;

    ALTER TABLE delivery_receipts
        DROP CONSTRAINT delivery_receipts_la_retry_check,
        DROP COLUMN la_retry_at,
        DROP COLUMN la_attempt_count;
END
$$;
