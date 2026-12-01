ALTER TABLE tokens
    ADD COLUMN invalidated_at TIMESTAMPTZ,
    ADD COLUMN invalidation_reason TEXT,
    ADD CONSTRAINT tokens_tenant_invalidation_check CHECK (
        num_nonnulls(invalidated_at, invalidation_reason) = 0 OR (
            num_nonnulls(invalidated_at, invalidation_reason) = 2 AND tenant_id IS NOT NULL AND is_deleted
            AND invalidation_reason IN ('provider_invalid_token', 'backend_request', 'endpoint_claimed')
        )
    );
