\set ON_ERROR_STOP on
BEGIN;
SET LOCAL jit = off;
SELECT lpad(to_hex(:prefix::int), 8, '0') AS tenant_hex, (:start::int + :n::int - 1) AS last_id \gset
INSERT INTO users (tenant_id, uid, kind)
SELECT :'tenant', (:'tenant_hex' || '-0001-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid, 'anonymous'
FROM generate_series(:start::int, :last_id::int) AS i;

INSERT INTO tenant_devices (tenant_id, id, user_uid, origin, notification_permission, os)
SELECT :'tenant',
    (:'tenant_hex' || '-0002-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid,
    (:'tenant_hex' || '-0001-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid,
    'registered', 'authorized', 'iOS'
FROM generate_series(:start::int, :last_id::int) AS i;

INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, normal_membership_id)
SELECT :'tenant',
    (:'tenant_hex' || '-0001-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid, 'all', now(),
    (:'tenant_hex' || '-0003-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid
FROM generate_series(:start::int, :last_id::int) AS i;

INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
SELECT :'tenant',
    (:'tenant_hex' || '-0002-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid,
    (:'tenant_hex' || '-0004-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid,
    sha256(int4send(:prefix::int) || int4send(i))
FROM generate_series(:start::int, :last_id::int) AS i;

INSERT INTO tokens (id, tenant_id, device_id, provider_config_id, registration_id, platform, token, token_fingerprint,
    registration_version, registration_operation_id, created_at, registration_confirmed_at)
SELECT :'tenant_hex' || '-0005-4000-8000-0000' || seq, :'tenant',
    (:'tenant_hex' || '-0002-4000-8000-0000' || seq)::uuid, :'route',
    (:'tenant_hex' || '-0006-4000-8000-0000' || seq)::uuid, 'apns',
    :'tenant_hex' || repeat('0', 48) || seq, sha256(convert_to(:'tenant_hex' || repeat('0', 48) || seq, 'UTF8')),
    1, (:'tenant_hex' || '-0004-4000-8000-0000' || seq)::uuid, now(), now()
FROM (SELECT lpad(to_hex(i), 8, '0') AS seq FROM generate_series(:start::int, :last_id::int) AS i) AS batch;
COMMIT;

INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, normal_membership_id)
SELECT :'tenant', (:'tenant_hex' || '-0001-4000-8000-0000' || lpad(to_hex(i), 8, '0'))::uuid,
       'burst', now(), gen_random_uuid()
FROM generate_series(:start::int, LEAST(:last_id::int, 500)) i;
