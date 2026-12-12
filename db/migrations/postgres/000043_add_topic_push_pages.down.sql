BEGIN;

LOCK TABLE topic_push_pages IN ACCESS EXCLUSIVE MODE;
INSERT INTO delivery_receipts (
    id, job_id, token_id, status, status_reason, dispatched_at, tenant_id, device_id,
    ownership_version, registration_id, registration_version, provider_config_id, credential_version,
    user_uid, normal_membership_id
)
SELECT topic_push_receipt_id(p.job_id, r.ordinal), p.job_id, r.token_id,
       CASE WHEN p.skipped_at IS NULL THEN 'PENDING' ELSE 'SKIPPED' END,
       CASE WHEN p.skipped_at IS NOT NULL THEN 'enqueue_failed' END, p.skipped_at,
       p.tenant_id, r.device_id, r.ownership_version, r.registration_id, r.registration_version,
       r.provider_config_id, r.credential_version, r.user_uid, r.normal_membership_id
FROM topic_push_pages p CROSS JOIN LATERAL unnest(p.recipients) r;

DROP TABLE topic_push_pages;
DROP TYPE topic_push_recipient;
DROP FUNCTION topic_push_receipt_id(text, integer);

COMMIT;
