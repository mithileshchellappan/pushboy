DO $$
BEGIN
    LOCK TABLE tokens IN ACCESS EXCLUSIVE MODE;

    IF EXISTS (SELECT 1 FROM tokens WHERE invalidated_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back push invalidation diagnostics while invalidation metadata exists' USING ERRCODE = '55000';
    END IF;

    ALTER TABLE tokens
        DROP CONSTRAINT tokens_tenant_invalidation_check,
        DROP COLUMN invalidated_at,
        DROP COLUMN invalidation_reason;
END
$$;
