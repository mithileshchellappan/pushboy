# Setup Guide

This guide covers the tenant API and database upgrade for the development branch. For the pre-tenant release, use the [v0.1.0 setup guide](https://github.com/mithileshchellappan/pushboy/blob/v0.1.0/docs/setup.md).

The public liveness check requires no credentials. Other `/v1` operations require a tenant backend server key. The optional [operator admin API](#operator-admin-api) has its own browser login and session cookie. Legacy token registration, subscriptions, and Live Activity job routes are unavailable on this release. Run Pushboy on a private network or behind an authenticated gateway. The deployment handles TLS termination and rate limiting.

## Requirements

- Go 1.24.4 or newer for source builds
- Postgres 16 or compatible Postgres server
- Docker and Docker Compose, if you want the containerized path

APNs and FCM credentials are optional for local API setup. You can create users and topics and verify the HTTP job flow without them. Delivery requires a configured provider route and an active registration.

## Option 1: Docker Compose

To use the tenant API in this guide, install `main` and run the Compose command the installer prints:

```bash
curl -fsSL https://raw.githubusercontent.com/mithileshchellappan/pushboy/main/scripts/setup.sh | PUSHBOY_VERSION=main sh
```

You can also build from a checkout:

```bash
git clone https://github.com/mithileshchellappan/pushboy.git
cd pushboy
docker compose up -d --build
```

After startup, [bootstrap your tenant](#tenant-bootstrap) and [verify API access](#verify-api-setup). Compose stores PostgreSQL data in a named volume.

Omitting `PUSHBOY_VERSION` installs the latest published release. For `v0.1.0`, use the [release-specific setup and verification instructions](https://github.com/mithileshchellappan/pushboy/blob/v0.1.0/docs/setup.md#verify-api-setup). To pin a release, set `PUSHBOY_VERSION` to its tag. The installer saves the image selection in `.env`; deployments sharing that file share the selection. Release notes also list image digests.

To use an existing PostgreSQL server with a standalone container, set `DATABASE_URL` in `.env` to an address reachable from the container (`host.docker.internal` for a macOS host):

```bash
docker build -t pushboy:dev .
docker run --rm -p 8080:8080 --env-file .env pushboy:dev
```

## Option 2: Local Go Process

Use this path when you already have Postgres running locally.

```bash
git clone https://github.com/mithileshchellappan/pushboy.git
cd pushboy
cp .env.example .env
```

Create a database:

```bash
createdb pushboy
```

Set `DATABASE_URL` in `.env` to your local database:

```dotenv
DATABASE_URL=postgres://user:password@localhost:5432/pushboy?sslmode=disable
```

Run the server:

```bash
go run ./cmd/pushboy
```

Pushboy initializes an empty database from `db/migrations/postgres` on startup. Upgrade an existing older schema with the migration command before starting the server.

## Install a release binary

Download the archive for your OS and CPU, along with `SHA256SUMS`. Release archives use `darwin` for macOS and `arm64` for Apple silicon. Verify the archive before extracting it:

```bash
archive=pushboy_v0.1.0_darwin_arm64.tar.gz
awk -v archive="$archive" '$2 == archive' SHA256SUMS | shasum -a 256 -c &&
  mkdir -p pushboy &&
  tar -xzf "$archive" -C pushboy &&
  (cd pushboy && ./pushboy --version)
```

On Linux you can use `sha256sum -c` in place of `shasum -a 256 -c`. Set `DATABASE_URL` in the environment or in `.env`. Start `./pushboy` from the extracted directory so it can find the bundled migrations.

## Upgrade and rollback

Back up PostgreSQL and retain the matching pre-upgrade release. Rehearse the migration on a restored copy first because migration 26 locks and rewrites resource tables.

### Before stopping the pre-tenant release

On v0.1.0, pause new sends and Live Activity requests. Run this inventory while the old workers drain queued work. Connect `psql` to the old database and set `migration_schema` to the schema used by Pushboy, for example `-v migration_schema=public`.

```sql
BEGIN READ ONLY;
SET LOCAL search_path TO :"migration_schema";
SELECT id, user_id, topic_id, status, scheduled_at
FROM publish_jobs
WHERE status IN ('SCHEDULED', 'QUEUED', 'IN_PROGRESS', 'DISPATCHED')
ORDER BY scheduled_at NULLS FIRST, id;

SELECT activity_id, activity_type, user_id, topic_id, expires_at
FROM live_activity_jobs WHERE status = 'ACTIVE'
ORDER BY expires_at NULLS FIRST, activity_id;

SELECT d.id, j.activity_id, d.action, d.status, d.created_at
FROM live_activity_dispatches d JOIN live_activity_jobs j ON j.id = d.live_activity_job_id
WHERE d.status IN ('ENQUEUE_PENDING', 'QUEUED', 'IN_PROGRESS', 'DISPATCHED')
ORDER BY d.created_at, d.id;
COMMIT;
```

- **Scheduled sends.** Let due jobs finish. For each future send you intend to keep, save the legacy job ID, target, `scheduled_at`, and original payload in restricted storage. v0.1.0 has no scheduled-send cancellation endpoint.
- **Live Activities.** Let pending dispatches finish. If the owner requests an end for a live activity and no end is pending, use the old `POST /v1/live-activity/jobs` with `{"action":"end","activityId":"<legacy-activity-id>"}`. Check its returned `dispatchId` in `live_activity_dispatches` and verify the success and failure counts. After upgrade, the tenant API cannot update or end a legacy activity left active.

Stop all old Pushboy processes, repeat the inventory, and take the cutover backup. Reconcile jobs that became due during shutdown against their final status and `delivery_receipts`. Resolve uncertain or partial sends before creating any replacement.

### Apply the tenant migrations

Run the migration from the directory containing the matching binary and its migration files:

```bash
./pushboy migrate
```

For a Compose deployment, with the old service stopped, use the target release configuration:

```bash
docker compose run --rm pushboy migrate
```

The migration runs offline. It preserves unassigned legacy jobs, activities, dispatches, and receipts with their status at shutdown. A legacy `SCHEDULED` send stays `SCHEDULED` even after its due time. Tenant workers skip these rows, and tenant API calls cannot retrieve them. Historical registrations remain outside the tenant API until the [registration backfill](#backfill-legacy-registrations) assigns them to the verified tenant and route.

On the restored copy, compare token counts, invalidation state, and topic memberships in each delivery lane. Use a test provider and an active mapped legacy registration subscribed to a topic. For both a user send and a topic publish, require a `SUCCESS` receipt for that `RegistrationID` from `GET /v1/notifications/{jobID}/receipts`. A job can reach `COMPLETED` with zero recipients or a `SKIPPED` receipt. Check that the same account can claim its old endpoint on a new installation and another tenant cannot. Production cutover stays blocked until these checks pass. [Issue #52](https://github.com/mithileshchellappan/pushboy/issues/52)

After cutover, re-create only approved jobs still `SCHEDULED` at shutdown with no legacy receipts. Verify the owning tenant, mapped user or topic, and eligible recipients. Submit the payload to `POST /v1/users/{uid}/send` or `POST /v1/topics/{topicID}/publish` with a top-level `scheduled_at` in RFC 3339 format. If the time has passed, re-evaluate the send and choose a future time. Record the returned `job_id` against the legacy ID and verify its target, time, and `SCHEDULED` status with `GET /v1/notifications/{jobID}`.

If the POST response is lost, query the upgraded primary through a read-only connection for a matching job. Set `migration_schema` to the upgraded Pushboy schema. For a topic publish, supply the tenant, mapped topic, submitted schedule, and attempt window as `psql` variables.

```sql
SELECT id, status FROM :"migration_schema".publish_jobs
WHERE tenant_id = :'tenant_id' AND tenant_topic_id = :'topic_id'
  AND scheduled_at = :'scheduled_at' AND created_at BETWEEN :'attempt_start' AND :'attempt_end';
```

For a user send, use `user_uid = :'uid'` in place of the topic predicate. If one candidate can be verified against the request, confirm its payload and target through the tenant API and record its ID against the legacy job ID. Keep the replacement on hold while the original request's outcome is uncertain. A second POST creates another job.

Migration 26 is forward-only. To roll back, stop Pushboy and back up the upgraded database, including replacement jobs and their receipts, before restoring the pre-upgrade backup. Use the saved job-ID mapping and delivery outcomes to reconcile restored schedules. Keep the old scheduler stopped while a restored job could repeat a send. Retain the provider encryption keys referenced by both backups.

Migration 30 combines both legacy subscription tables in `user_topic_subscriptions`. Stop older binaries before upgrading. Each lane keeps its original ID and subscription time. Historical memberships stay unassigned to a tenant. The downgrade can reconstruct the old tables while all memberships are unassigned. While tenant memberships exist, use the pre-upgrade backup to return to the older release.

Migration 33 supports tenant topic jobs. Before the first such job is accepted, the down migration can restore schema 32. Once a tenant topic job exists, the down migration refuses to discard its delivery history. To return to schema 32 at that point, restore the pre-upgrade backup.

Migration 44 replaces the two generated topic keys for unassigned memberships with one key. Both the upgrade and rollback take an `ACCESS EXCLUSIVE` lock on `topics` and `user_topic_subscriptions` and rewrite the membership table. Schedule downtime and allow space for the table and rebuilt indexes. Each subscription keeps its original ID, lane and timestamp.

Migrations 45 and 46 rebuild indexes on historical user and subscription IDs. Schedule downtime for `ACCESS EXCLUSIVE` locks on `user_topic_subscriptions` (45) and on `tokens`, `live_activity_tokens` and `publish_jobs` (46). Rollback takes the same locks except that `publish_jobs` takes a `SHARE` lock, which permits reads and blocks writes. Allow extra disk space to restore the full indexes.

Stop all Pushboy processes before applying migration 47. Older workers can complete a newly accepted job before it has selected any devices. The migration keeps previously selected recipients. It backfills the job reference on historical unscoped receipts, validates foreign keys, replaces the receipt history index and adds three indexes. Allow space for index creation and updates to unscoped rows. It takes `ACCESS EXCLUSIVE` locks on `topics`, `publish_jobs` and `delivery_receipts` and a `SHARE` lock on `user_topic_subscriptions`. Start only the matching server version. Before rollback, drain jobs with incomplete scans or deadlines and stop all processes. Rollback takes `ACCESS EXCLUSIVE` locks on all four tables.

Stop Pushboy writers before applying or rolling back migration 48. The migration scans memberships once to populate up to 16 normal subscriber counters per topic. It takes `SHARE ROW EXCLUSIVE` locks on `topics` and `user_topic_subscriptions`, blocking writes to both tables. Rolling back to 47 takes `ACCESS EXCLUSIVE` locks on both tables and drops the counters and triggers. Memberships and delivery history remain intact.

Stop Pushboy before migration 49. It takes an `ACCESS EXCLUSIVE` lock on `publish_jobs`, moves each unfinished scan with a cursor into one full-range batch, and leaves unstarted sends for the planner. Drain active batches before rolling back. The downgrade refuses to discard unfinished ranges.

Stop Pushboy before applying migration 50. It takes `ACCESS EXCLUSIVE` locks on `tenants` and `devices`, leaving mobile access disabled. Rolling back removes all mobile credentials and opt-ins. Existing installations and push registrations remain. Rehearse on an isolated copy before upgrading.

### Backfill legacy registrations

Rehearse on an isolated restored database with the matching Pushboy build and a clean schema at version 50. Set `DATABASE_URL` to that database and schema. Verify the destination [tenant](#tenant-bootstrap), [users](#tenant-user-api), and [provider routes](#tenant-provider-credentials) before running the backfill. The command connects directly to PostgreSQL and starts no server or workers. It requires the migration to have already run.

Create tenant-specific CSV files with this header and one row per verified legacy registration. Split large mappings into smaller files. Each file runs in a single transaction.

```csv
lane,legacy_registration_id,legacy_user_id,user_uid,provider_config_id
```

- Use `push` for `tokens` and `live_activity` for `live_activity_tokens`. In a read-only session on the upgraded copy, take `id` and `user_id` from the row with `tenant_id IS NULL` as `legacy_registration_id` and `legacy_user_id`. Include the source `platform` in your private verification inventory.
- Resolve the source user to an existing identified `user_uid` in the destination tenant using verified account records. An anonymous installation keeps its own UID. Resolve the legacy registration to the destination `provider_config_id` using the original sender configuration and verified app ownership. For APNs, check the bundle ID and sandbox or production environment. For FCM, check the target project. The source platform alone cannot establish the route. Leave ambiguous registrations out of the CSV.
- Write destination UUIDs in lowercase hyphenated form. A CSV writer preserves commas and quotes in legacy IDs. Leave IDs containing a line feed out of the manifest because CSV parsing normalizes embedded CRLF to LF. Store it privately, for example in a restricted directory with file mode `0600`. Live Activity source IDs can contain the endpoint token. Keep the CSV and its source inventory out of logs, tickets, and shell history.

Set `PUSHBOY_TENANT_ID` to the verified tenant UUID printed by bootstrap.

```bash
./pushboy backfill-registrations "$PUSHBOY_TENANT_ID" /private/path/mapping.csv
```

Each newly mapped registration gets its own legacy installation. Several registrations owned by one account can therefore produce several installations. The command assigns the listed registrations to the specified tenant and preserves their stored validity and expiry. It leaves unrelated registrations and historical jobs, activities, receipts, and consent records in place. A rejected file rolls back as a unit. The command reports `mapped` and `already_mapped`. Replaying the same file preserves the original bindings, including after a handoff. A row deleted since the first run, or scoped without verifiable mapping history, causes the file to fail. Keep the approved files and counts in restricted storage for reconciliation. Correct the reported CSV line on validation failures. For an endpoint conflict, check for duplicates both within the file and against registrations on the same provider route. Compare APNs tokens in lowercase and check the token role for Live Activities.

APNs push-to-start and FCM update endpoints support an explicit installation handoff. A legacy per-activity APNs update token keeps its historical activity association. A new per-activity update token must be bound to the reserved instance for that tenant activity through the [update-binding API](#live-activities).

Verify topic memberships separately. The existing legacy subscription rows record membership for each lane and remain unassigned to a tenant. Review the user and topic mappings and establish authorized tenant memberships through the [membership API](#topic-membership) for the verified lanes before testing fanout. Backfilling an endpoint cannot establish topic membership or Live Activity auto-start consent. Rehearse on a backup from the deployment’s actual schema version before scheduling cutover.

### Recover from a refused migration 29 rollback

If a 29 → 28 rollback fails with `cannot roll back push invalidation diagnostics while invalidation metadata exists` (SQLSTATE `55000`), PostgreSQL leaves the schema at 29 and golang-migrate records version 28 as dirty. Keep all Pushboy processes stopped. From the release directory for schema 29, export `DATABASE_URL` for the affected database and schema, using the same target as the failed rollback.

For the inspection, set `PUSHBOY_PSQL_URL` to a libpq-compatible URL for the same database. Omit the Go driver's `search_path` query parameter and preserve the applicable connection and TLS settings. Set `PUSHBOY_MIGRATION_SCHEMA` to the exact schema the failed rollback used. For example, with `search_path` set to `pushboy, public` and `current_schema()` equal to `pushboy`, use `pushboy`. Quote both values when assigning them in the shell.

```bash
psql -X -v ON_ERROR_STOP=1 -v migration_schema="${PUSHBOY_MIGRATION_SCHEMA:?Set the exact migration schema}" \
  "${PUSHBOY_PSQL_URL:?Set the inspection database URL}" <<'SQL'
BEGIN READ ONLY;
SET LOCAL search_path TO :"migration_schema";
SELECT current_database(), current_schema();
SELECT version, dirty FROM schema_migrations;
SELECT column_name, data_type, is_nullable
FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name = 'tokens'
  AND column_name IN ('invalidated_at', 'invalidation_reason');
SELECT pg_get_constraintdef(oid)
FROM pg_constraint
WHERE conrelid = 'tokens'::regclass AND conname = 'tokens_tenant_invalidation_check'
  AND contype = 'c' AND convalidated;
COMMIT;
SQL
```

Confirm the database and schema, a single migration row with `28 | t`, both nullable columns (`invalidated_at` as `timestamp with time zone` and `invalidation_reason` as `text`), and the validated check constraint defined in `db/migrations/postgres/000029_add_tenant_push_invalidation_diagnostics.up.sql`. If any check differs, keep Pushboy stopped and investigate before changing the version.

Use the golang-migrate CLI to restore the version marker, then verify it with the matching Pushboy binary.

```bash
migrate -path db/migrations/postgres -database "$DATABASE_URL" force 29 &&
  migrate -path db/migrations/postgres -database "$DATABASE_URL" version &&
  ./pushboy migrate
```

Restart the schema 29 release once the version is reported as clean 29 and `./pushboy migrate` succeeds.

### Recover from a refused migration 30 rollback

If the downgrade reports `cannot roll back with tenant topic memberships` (SQLSTATE `55000`), keep Pushboy stopped. To resume on schema 30, use the same read-only inspection procedure above for the affected database and schema. Confirm dirty version 29, then run these checks inside that inspection transaction:

```sql
SELECT to_regclass('live_activity_user_topic_subscriptions') IS NULL AS old_table_removed;
SELECT conname, convalidated, pg_get_constraintdef(oid) FROM pg_constraint
WHERE conrelid = 'user_topic_subscriptions'::regclass
  AND conname IN ('user_topic_subscriptions_scope_check', 'user_topic_subscriptions_eligibility_check',
                  'user_topic_subscriptions_tenant_user_fkey', 'user_topic_subscriptions_tenant_topic_fkey');
```

Confirm the old table is absent and all four constraints are validated and match migration 30. Only then, from the schema 30 release directory, run `migrate -path db/migrations/postgres -database "$DATABASE_URL" force 30`. Verify `migrate -path db/migrations/postgres -database "$DATABASE_URL" version` reports clean 30 and `./pushboy migrate` succeeds before restarting the schema 30 release.

### Recover from a refused migration 33 rollback

If the 33 → 32 downgrade reports `cannot roll back tenant topic publish jobs while topic jobs exist` (SQLSTATE `55000`), schema 33 remains intact and golang-migrate marks version 32 dirty. Keep Pushboy stopped. From the matching schema 33 release directory, use the same `DATABASE_URL` as the failed rollback, including its exact `search_path`. Follow the read-only inspection for migration 29 above. Confirm the database, schema, and single `32 | t` marker, then run this in place of its column and constraint checks:

```sql
SELECT EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_topic_id IS NOT NULL) AS topic_jobs_preserved,
       pg_get_indexdef('delivery_receipts_job_page_idx'::regclass) AS receipt_index,
       (SELECT count(*) FROM pg_constraint WHERE convalidated
        AND (conrelid, conname) IN (
            ('delivery_receipts'::regclass, 'delivery_receipts_topic_recipient_check'),
            ('user_topic_subscriptions'::regclass, 'user_topic_subscriptions_normal_membership_check'))) = 2 AS checks_validated;
```

Confirm preserved topic jobs and validated checks both report true and the receipt index matches [migration 33](../db/migrations/postgres/000033_add_tenant_topic_publish_jobs.up.sql). If anything differs, keep Pushboy stopped and investigate. Otherwise run `migrate -path db/migrations/postgres -database "$DATABASE_URL" force 33` in a fresh invocation. Verify `migrate -path db/migrations/postgres -database "$DATABASE_URL" version` reports clean 33, then run `./pushboy migrate`. Restart the matching release after it succeeds.

### Migration 34 rollback

Stop older Live Activity writers before applying migration 34. This migration scopes legacy token uniqueness separately so the same provider token can exist in a tenant registration. Rolling back is supported while tenant Live Activity registrations and settings are empty. If a rollback is refused, keep Pushboy stopped and inspect the intended database schema and the constraints in [migration 34](../db/migrations/postgres/000034_add_tenant_live_activity_registrations.up.sql). Resume the schema 34 release after verifying the transaction preserved its schema and data and restoring the migration marker to clean 34.

### Migration 35 rollback

Migration 35 adds Live Activity instances and dispatch receipts for tenant users and topics while preserving legacy activities, APNs broadcast channels, and normal notification receipts. The 35 → 34 downgrade refuses to run while any tenant Live Activity job history exists (SQLSTATE `55000`). A refused downgrade can leave a dirty version 34 marker with schema 35 intact. Keep Pushboy stopped and inspect the intended database and schema. Confirm the schema matches [migration 35](../db/migrations/postgres/000035_add_private_live_activity_instances.up.sql) and the tenant job, instance, and receipt data are intact before running `migrate -path db/migrations/postgres -database "$DATABASE_URL" force 35` from the schema 35 release. Verify the marker is clean 35 and `./pushboy migrate` succeeds before restarting. If you cannot establish the schema and data state, restore a verified backup before restarting.

### Migration 36 rollback

Migration 36 adds a nullable activation version to normal push registrations. It leaves existing rows and receipts intact. A receipt whose registration version already lagged at upgrade stays stale because older versions cannot establish whether the registration was continuously active. Rolling back removes the activation version and restores exact registration-version matching for pending deliveries.

### Migration 38 upgrade and rollback

Stop and drain all older Live Activity workers before upgrading. Older workers can claim a pending receipt before its retry is due. Migration 38 adds the retry count and due time with defaults that satisfy the new check for existing rows. PostgreSQL enforces the check on writes without scanning receipt history during the upgrade.

The 38 → 37 downgrade refuses to run while a retry is pending or in flight (SQLSTATE `55000`). A refused downgrade can leave a dirty version 37 marker with schema 38 intact. With Pushboy stopped, verify that the intended database still has both retry columns and the retry data. Restore the migration marker to clean 38 with the matching release, restart it to drain retries, then stop it before downgrading again.

## Tenant bootstrap

Set `DATABASE_URL` to the intended PostgreSQL database before creating the app and its first key.

```bash
go run ./cmd/pushboy bootstrap "Example App"
```

If you started Pushboy with Docker Compose, run the bootstrap command inside the service:

```bash
docker compose exec pushboy /app/pushboy bootstrap "Example App"
```

Bootstrap stores the tenant and its first server key. Save the printed key in your backend's secret manager. For the examples below, set `PUSHBOY_SERVER_KEY` in your shell to the printed key.

## Operator admin API

Run `pushboy migrate`, then grant a named operator access to an existing tenant:

```bash
pushboy bootstrap-operator alice "$TENANT_ID" admin
pushboy bootstrap-operator alice "$OTHER_TENANT_ID" viewer
```

Run these commands where `DATABASE_URL` targets the Pushboy database. For Compose, use `docker compose exec pushboy /app/pushboy` in place of `pushboy`. Save the generated login credential in the operator’s password manager. The command displays it only when it creates the operator. Repeating the grant applies the specified role for that tenant. Use `pushboy rotate-operator-credential alice` to generate a replacement and revoke the existing session. Use `pushboy revoke-operator-membership alice "$OTHER_TENANT_ID"` to remove access to that tenant. Membership changes apply on the next request.

Set `ADMIN_ORIGIN=https://admin.example.com` to enable the API. For Compose, set it in `.env` and run `docker compose up -d --no-deps pushboy` to apply the environment change. For a local process, restart Pushboy with the updated environment. Serve the browser and `/admin/v1` on that origin. Terminate TLS at the reverse proxy, preserve the original `Host`, and keep the upstream listener private. An empty `ADMIN_ORIGIN` disables the admin routes. Loopback HTTP origins are accepted for local checks.

- `POST /admin/v1/login` accepts a JSON `name` and `credential`. It sets a Secure, HttpOnly, SameSite=Strict session cookie that expires in eight hours. Each operator can have one active session. Signing in again replaces it.
- `GET /admin/v1/tenants` lists current memberships. Select a tenant by using its `id` in the URL for subsequent reads.
- `GET /admin/v1/tenants/{tenantID}/providers` shows provider readiness for both roles. `GET /admin/v1/tenants/{tenantID}/keys` shows server key metadata for admins. Both responses omit credentials.
- `POST /admin/v1/logout` revokes the current session and clears its cookie. Both POST endpoints require the configured same-origin `Origin` header.

Migration 41 can roll back to 40 while the operator tables are empty. If operators exist, PostgreSQL refuses the downgrade with SQLSTATE `55000`. A refused downgrade can leave a dirty version 40 marker with schema 41 intact. Keep Pushboy stopped, verify that both operator tables and their records remain present, and restore the migration marker to clean 41 with the matching release before restarting.

## Tenant server keys

Keep server keys on the trusted backend and use HTTPS when calling a remote deployment. Use a key with `keys:manage` to issue a key for the same app. This example creates a read-only key and holds the response in a shell variable so the secret stays out of terminal output.

```bash
api=http://localhost:8080/v1
issued=$(curl -fsS "$api/keys" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  --json '{"scopes":["read"]}')
new_id=$(jq -er '.id' <<<"$issued")
new_key=$(jq -er '.key' <<<"$issued")
unset issued
curl -fsS "$api/topics" -H "Authorization: Bearer $new_key" -o /dev/null
```

Save the returned ID and key in your backend's secret manager. Pushboy returns the secret once. Each successful POST creates another key, including retries. The issuer can grant only scopes it holds. If the issuer expires, include a future RFC 3339 `expiresAt` at or before its own expiry.

To rotate an application key, give its replacement the scopes the application uses. After deploying and verifying the replacement, revoke the old key by its public UUID with `DELETE /v1/keys/{keyID}`. Revocation returns HTTP 204. Subsequent requests with the old key return 401, and previously accepted jobs continue.

### Rotate the bootstrap manager

With `PUSHBOY_SERVER_KEY` set to the current bootstrap key, issue a replacement with the same scopes. The part before the dot in the original key is its public UUID.

```bash
api=http://localhost:8080/v1
bootstrap_id=${PUSHBOY_SERVER_KEY%%.*}
scopes='{"scopes":["read","send","users:write","devices:write","topics:write","keys:manage","providers:manage"]}'
replacement_key=$(curl -fsS "$api/keys" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  --json "$scopes" | jq -er '.key')
```

Save the replacement in the backend secret manager and switch callers to it. The commands below verify that it can issue and revoke a temporary read key. Only then do they revoke the old bootstrap key, using the replacement for all three requests.

```bash
manager=(-H "Authorization: Bearer $replacement_key")
check_id=$(curl -fsS "$api/keys" "${manager[@]}" --json '{"scopes":["read"]}' | jq -er '.id') &&
  curl -fsS -X DELETE "$api/keys/$check_id" "${manager[@]}" &&
  curl -fsS -X DELETE "$api/keys/$bootstrap_id" "${manager[@]}"
```

## Tenant user API

Create an identified user from a verified backend account with a key that has `users:write` scope:

```bash
curl -fsS -X POST http://localhost:8080/v1/users \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"identity":{"namespace":"account","externalId":"abc"},"requestId":"32a9bc2e-22fa-4a69-9a67-a3a198984ccb"}'
```

For an anonymous user, send `{}` instead. Both requests return HTTP 201 with a Pushboy-generated `uid` and a `kind` of `identified` or `anonymous`. A separate create request for an existing identity in the same tenant returns HTTP 409.

To retry creation, supply a nonzero, lowercase hyphenated UUID as `requestId`. Repeating the same identity or anonymous request with that ID in the same tenant returns HTTP 201 and the original UID while the user exists. Reusing the ID with a different valid identity or user kind returns HTTP 409. Each tenant has its own request IDs. Deleting a user releases its request ID, so a later retry creates a new user. Omit `requestId` or set it to `null` to create without replay.

For a specific user, set `PUSHBOY_USER_UID` in your shell to the returned `uid`. List or fetch users with a key that has `read` scope:

```bash
curl -fsS "http://localhost:8080/v1/users?limit=20" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"

curl -fsS "http://localhost:8080/v1/users/$PUSHBOY_USER_UID" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

The list returns `items` in newest-first order, plus `next_cursor` and `has_more`. When `has_more` is true, pass `next_cursor` as the next request's `cursor` query parameter with a key for the same tenant.

Delete a user with a key that has `users:write` scope:

```bash
curl -fsS -X DELETE "http://localhost:8080/v1/users/$PUSHBOY_USER_UID" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

Deletion and retries return HTTP 204. An invalid, unknown, or foreign-tenant UID returns HTTP 404. Deletion removes the user's identities, properties, and topic memberships, retires installations the user still owns, and deletes their normal push registrations and Live Activity settings. It erases Live Activity token values while retaining historical registration IDs. Pushboy immediately skips pending receipts for the user's direct-send jobs and sets their payloads to `null`. The user's topic receipts become ineligible and can stay pending until the worker checks them. The topic job continues for other eligible recipients. The tenant can still read jobs and receipts by job ID.

Use a key with `send` for `POST /v1/users/{uid}/send` or `POST /v1/topics/{topicID}/publish` and a key with `read` for `GET /v1/notifications/{jobID}` or `GET /v1/notifications/{jobID}/receipts`. HTTP 202 returns `job_id`, `notification_id` and a status of `queued` or `scheduled`. Both IDs identify the same job. They stay the same through recovery and retries. Every new POST creates a new job.

To target iOS installations registered through Firebase, send `{"title":"Update","os":"ios","provider":"fcm"}` to either endpoint. Both fields are optional, including on scheduled sends. Use `ios` or `android` for `os` and `apns` or `fcm` for `provider`. Android targets FCM. Pairing Android with APNs returns HTTP 400. An OS filter requires a matching installation observation, ignoring case. Report `ios` for iPhones and iPads, including devices whose system name is `iPadOS`. Report `android` for Android devices. A provider filter alone uses the registration route. Filters leave topic subscriber counts and Live Activity membership unchanged.

Pushboy selects recipients in pages when a job runs. `TotalCount` starts at zero and grows as Pushboy selects registrations. A registration on a disabled route or one with a known provider authorization failure counts toward the total and receives a `SKIPPED` receipt with reason `provider_disabled` or `provider_authorization_failed`. Eligible devices on other routes still receive the job.

To schedule a send, set `scheduled_at` to a future RFC3339 time. To stop new provider attempts after a deadline, set `expires_at` to a future RFC3339 time later than `scheduled_at` if supplied. Both use microsecond precision. A job that expires before dispatch is `FAILED`. Pending recipients skipped on expiry receive the reason `expired`. The deadline leaves provider `ttl` unchanged and cannot recall requests already submitted. Pushboy returns HTTP 400 for caller-supplied `data.notification_id` or U+0000 in any JSON string or object key. It sends the job ID as a string beside `aps` in APNs and in FCM `message.data` on every attempt. The encoded APNs body and FCM message without the target token may each contain up to 4,096 bytes including the ID. An oversized payload fails that recipient with `payload_too_large` before transmission. The optional `collapse_id` has a separate 64-byte limit on new requests.

For FCM, a sender ID mismatch produces a `registration_mismatch` receipt. Pushboy invalidates only the registration used for that attempt if its version, owner and route are still current. A third-party credential rejection produces `third_party_auth_failed` and leaves the registration valid. Both errors leave the route available to other recipients.

Reconfirming an active endpoint with the same provider route and token keeps its pending deliveries eligible. Pushboy skips recipients after an ownership change, token or route rotation, or registration invalidation, even if the invalidated endpoint is reactivated before delivery. A lost provider reply produces an unknown outcome and the worker avoids replaying that attempt.

## Topic membership

With an existing user and topic, use a backend key with `topics:write` to subscribe or unsubscribe. A general subscription enables normal push and Live Activity membership for the account. To change only one, append `?lane=normal` or `?lane=liveActivity` to the write URL. List memberships with `read`.

```bash
memberships="http://localhost:8080/v1/users/$PUSHBOY_USER_UID/topics"
curl -fsS -X PUT "$memberships/announcements" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
curl -fsS "$memberships" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
curl -fsS -X DELETE "$memberships/announcements?lane=liveActivity" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

Changing accounts on an installation leaves each account’s subscriptions in place. The per-lane timestamps record when each subscription began. Retrying preserves them.

Topic publishing uses the normal lane. Each page selects active registrations by user UID and device ID. Members joining ahead of the cursor can receive the send. Pushboy never revisits members who join behind it. Unsubscribed users are excluded at selection. An installation logged out of an identified account no longer receives sends for that account. Logging out of an anonymous account keeps its subscriptions. Either logout changes the ownership version, so Pushboy skips any earlier selection still waiting for a provider attempt.

Each job can select an installation or a token on a given provider route only once. Moving that token to another installation during dispatch does not trigger a second send, even if the first selection was skipped. Topic deletions preserve accepted jobs and receipts. Recreating the same topic ID does not transfer pending jobs to the new topic. See the [publish and scheduling examples](../README.md#api-examples).

To page through topics or a user's memberships, request `GET /v1/topics?limit=50` or `GET /v1/users/{uid}/topics?limit=50`. Both endpoints return a JSON array in ascending topic ID order. When more items are available, the response includes a `Link` header such as `<?cursor=abc&limit=50>; rel="next"`. Resolve its target against the request URL and follow it with the same tenant key. The last page has no `Link` header. Page sizes range from 1 to 200. A cursor alone requests 50 items. Omitting both pagination parameters returns the full array.

## Mobile enrollment

Mobile access starts disabled. Run this on the trusted backend with a key that has both `keys:manage` and `devices:write`. Give the app only the returned `publicAppKey` (the tenant UUID), the push provider configuration ID and the HTTPS API URL.

```bash
curl -fsS -X PUT http://localhost:8080/v1/mobile-app \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" --json '{"enabled":true}'
```

Anyone with the public key can create anonymous installations. Apply enrollment rate limits at the edge. For each installation, the phone's transport must save two independent random UUIDs (installation and enrollment operation) and a cryptographically random 32-byte bearer before the first request. Use unpadded base64url for the bearer and keep it in device-only secure storage. Send these headers over HTTPS on all mobile calls. Keep credentials out of URLs and logs.

```http
PUT /v1/mobile/devices/{installationUUID} HTTP/1.1
X-Pushboy-App-Key: {publicAppKey}
Authorization: Bearer {installationCredential}
Content-Type: application/json

{"operationId":"{enrollmentOperationUUID}","os":"ios"}
```

A 201 activates the bearer. Pushboy stores only its digest. Retry unchanged after a lost reply for a 200 with the same installation. Pushboy records the optional `os` (`ios` or `android`) only on creation. A replay ignores any new OS value. Use GET on the same path for the current `uid`, `kind` (`anonymous` or `identified`) and `ownershipVersion`. The phone cannot enroll an existing backend installation or choose an owner.

Append `/push-registration` and PUT the [registration body](openapi.yaml) with a fresh `operationId`, `providerConfigId`, `token` and `expectedRegistrationVersion` of 0. For rotation or confirmation include the current `expectedRegistrationId` and version. Retry an uncertain write unchanged. On `registration_conflict`, GET the slot and refresh ownership before deciding on a new operation. A lost reply can return `valid: false` after invalidation.

After reinstall, enroll with fresh IDs and a fresh credential. For `token_held`, POST to `/push-registration/claim` with the returned `source`, the target's `expectedOwnershipVersion`, the registration fields and a new operation ID. Keep the new bearer and send the previous installation's bearer in `X-Pushboy-Source-Credential`. If that credential is unavailable, the trusted backend must independently verify the transfer before using its [claim route](#installation-api). A token and source metadata alone prove no entitlement.

The bearer has no scheduled expiry. The backend can DELETE `/v1/devices/{installationUUID}/mobile-credential` with both management scopes above to revoke access without retiring the installation or disabling its token. Revocation waits for enrollment if it already holds the installation lock. Deleting its owner clears mobile access. On `installation_gone` start a new installation.

Setting `enabled` to false suspends mobile access. Requests that passed the app check before suspension committed may finish. Later requests return 503 `retry` until re-enabled. Unknown app IDs give the same response. Keep the pending request and retry it unchanged with backoff. Re-enabling the app restores access only for valid credentials. Ownership and registration operation records follow the existing user-deletion cleanup. Retired IDs cannot enroll again.

## Installation API

Generate and persist a random UUID for each app installation. Set `PUSHBOY_INSTALLATION_ID` to that UUID. Use a trusted backend key with `devices:write` to enroll or refresh the installation.

```bash
device_url="http://localhost:8080/v1/devices/$PUSHBOY_INSTALLATION_ID"
curl -fsS -X PUT "$device_url" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"os":"iOS","notificationPermission":"authorized"}'
```

First enrollment returns HTTP 201 with an anonymous `uid` and its `ownershipVersion`. A refresh returns HTTP 200 and the current owner. For the account examples, set `PUSHBOY_OWNERSHIP_VERSION` to the version from the latest response. Set `PUSHBOY_OPERATION_ID` to a fresh UUID for each new change. To retry after a lost response, reuse the operation ID and the original body.

To identify the installation, verify the account in your backend and use a key with both `devices:write` and `users:write`. Set `PUSHBOY_USER_UID` to the verified account's existing Pushboy UID. You can also send its `identity` with `namespace` and `externalId` in place of `uid`.

```bash
curl -fsS -X POST "$device_url/identify" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d "$(jq -n --arg operationId "$PUSHBOY_OPERATION_ID" --arg uid "$PUSHBOY_USER_UID" \
    --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
    '{$operationId, $expectedOwnershipVersion, $uid}')"
```

For logout, update the ownership version and operation ID first. Use a key with `devices:write`.

```bash
curl -fsS -X POST "$device_url/logout" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d "$(jq -n --arg operationId "$PUSHBOY_OPERATION_ID" \
    --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
    '{$operationId, $expectedOwnershipVersion}')"
```

Logging out an identified installation gives it a fresh anonymous UID. A new logout on an already-anonymous installation keeps its UID and advances the ownership version. An identical retry of the latest logout returns the same UID and version. The push registration stays with the installation.

To register a normal push token, set `PUSHBOY_PROVIDER_CONFIG_ID` to the provider route returned by the [provider API](#tenant-provider-credentials) and set `PUSHBOY_PUSH_TOKEN` to the token issued to the installation. Use a fresh `PUSHBOY_OPERATION_ID` and a key with `devices:write`.

```bash
curl -fsS -X PUT "$device_url/push-registration" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d "$(jq -n --arg operationId "$PUSHBOY_OPERATION_ID" \
    --arg providerConfigId "$PUSHBOY_PROVIDER_CONFIG_ID" --arg token "$PUSHBOY_PUSH_TOKEN" \
    '{$operationId, $providerConfigId, $token, expectedRegistrationVersion: 0}')"

curl -fsS "$device_url/push-registration" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

The GET request requires `read` and returns the current registration's ID, version, and validity. Pushboy uses `confirmedAt` as the cutoff for dated provider rejections. It normally records the last accepted registration or confirmation. For registrations with incomplete history before migration 25, it can record that upgrade's time. For later confirmation or rotation, supply the current ID and version as `expectedRegistrationId` and `expectedRegistrationVersion`. A stale registration version returns HTTP 409.

An invalid registration can also include `invalidatedAt` and `invalidationReason`. The reason is `provider_invalid_token` for a definitive provider rejection, `backend_request` for an explicit invalidation, or `endpoint_claimed` after a reinstall claim. Older invalid registrations keep their original state and may lack these details. A new accepted confirmation makes the registration valid again and clears its invalidation details. Replaying a previous confirmation preserves the current state.

If APNs or FCM ends a normal push attempt with HTTP 429, 500, or 503, the receipt records `FAILED` with reason `provider_unavailable`. The registration stays eligible for future sends.

After a reinstall, enroll the new installation and point `device_url` at its UUID. If PUT returns HTTP 409 with a JSON `source`, copy that object into `PUSHBOY_CLAIM_SOURCE`. Use `curl --fail-with-body -sS` to see the response. Set `PUSHBOY_OWNERSHIP_VERSION` to the new installation's current version and use a fresh operation ID.

If concurrent first registrations produce a plain 409, retry the same PUT with its original operation ID to get the committed source, or refresh the target state if its registration version has changed.

```bash
curl -fsS -X POST "$device_url/push-registration/claim" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d "$(jq -n --arg operationId "$PUSHBOY_OPERATION_ID" \
    --arg providerConfigId "$PUSHBOY_PROVIDER_CONFIG_ID" --arg token "$PUSHBOY_PUSH_TOKEN" \
    --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
    --argjson source "$PUSHBOY_CLAIM_SOURCE" \
    '{$operationId, $providerConfigId, $token, $expectedOwnershipVersion, $source, expectedRegistrationVersion: 0}')"
```

Use the same provider route and token as the PUT. If the target has a registration, supply its current ID and version. A claim invalidates the source registration and advances both registration versions. The target keeps its registration ID if it already holds the same endpoint. Both installations keep their owners, and other installations keep their registrations. Retry the latest claim with the same operation ID and body while the target ownership and registration remain current.

### Live Activity registrations

On the trusted backend, register the endpoint issued to an enrolled installation. Set `PUSHBOY_LA_ROLE` to `start` for an APNs push-to-start token or `update` for an FCM registration token. APNs per-activity update tokens require a binding to a reserved activity instance. Use the application's provider configuration, the installation's current ownership version, a fresh operation ID, and a key with `devices:write`.

```bash
la_registration=$(jq -n --arg operationId "$PUSHBOY_OPERATION_ID" \
  --arg providerConfigId "$PUSHBOY_PROVIDER_CONFIG_ID" --arg token "$PUSHBOY_LA_TOKEN" \
  --arg role "$PUSHBOY_LA_ROLE" --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
  '{$operationId, $providerConfigId, $token, $role, $expectedOwnershipVersion, expectedRegistrationVersion: 0}' |
  curl -fsS -X PUT "$device_url/live-activity-registrations" \
    -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" -H "Content-Type: application/json" --data-binary @-)
la_registration_id=$(jq -er '.id' <<<"$la_registration")
```

A key with `read` can GET `"$device_url/live-activity-registrations"` for current IDs, versions, and validity. For confirmation, rotation, or disabling, supply the existing registration ID and version. To disable, send `"disable":true` in place of the provider, role, and token fields. Exact retries use the original body and operation ID while the ownership and registration versions are current. Rotation creates a new ID and preserves the historical row. FCM has one current Live Activity endpoint per installation across its provider routes.

After reinstall, register against the new installation. If PUT returns 409 with a JSON `source`, POST the same provider route, role, and token to `"$device_url/live-activity-registrations/claim"` with that source object, the target versions, and a fresh operation ID. If concurrent registrations return a plain 409, retry the same PUT to retrieve the committed source. Claims are available for APNs start and FCM update endpoints, including a disabled current source. The claim retires the exact source registration and clears its start selections. The target installation keeps its own settings. Retry the claim with the same operation ID and body while the target ownership and registration are current.

For auto-start, choose an activity type and explicitly bind a valid APNs start or FCM update endpoint. Use a fresh operation ID and set `PUSHBOY_LA_BINDING_VERSION` to the current setting version. An unset type starts at version 0.

```bash
la_setting_url="$device_url/live-activity-settings/MatchActivity"
jq -n --arg operationId "$PUSHBOY_OPERATION_ID" --arg selectedStartRegistrationId "$la_registration_id" \
  --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
  --argjson expectedBindingVersion "$PUSHBOY_LA_BINDING_VERSION" \
  '{$operationId, $selectedStartRegistrationId, $expectedOwnershipVersion, $expectedBindingVersion, autoStartEnabled: true}' |
  curl -fsS -X PUT "$la_setting_url" \
    -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" -H "Content-Type: application/json" --data-binary @-
```

GET the setting with `read`. To opt out of this type, send `"autoStartEnabled":false` and omit the selected registration ID. The same FCM update endpoint can be selected independently by several types. Same-route rotation moves existing selections to the replacement. Disabling an endpoint or changing its provider route clears those selections. These changes advance the affected binding versions. Auto-start preferences belong to the installation. Topic membership belongs to the account and is managed through the [membership API](#topic-membership).

## Tenant provider credentials

Set `PROVIDER_ENCRYPTION_ACTIVE_KEY_ID` to the key ID for new credentials and `PROVIDER_ENCRYPTION_KEYS` to a JSON object mapping IDs to standard-base64-encoded 32-byte keys. Inject both from the deployment secret store. Keep keys needed to decrypt current routes and backups.

Use a key with `providers:manage` for create and update, and `read` for list and get. The examples use the tenant key from bootstrap and stream credentials from local files. The complete JSON request must fit within 16 KiB. Larger requests return HTTP 400.

For APNs, set `PUSHBOY_APNS_ENVIRONMENT` to `sandbox` or `production` and supply the app's bundle ID, Apple key ID, and team ID.

```bash
api=http://localhost:8080/v1
jq -n --arg environment "$PUSHBOY_APNS_ENVIRONMENT" --arg applicationId "$PUSHBOY_APNS_BUNDLE_ID" \
  --arg keyId "$PUSHBOY_APNS_KEY_ID" --arg teamId "$PUSHBOY_APNS_TEAM_ID" \
  --rawfile privateKey "$PUSHBOY_APNS_P8_FILE" \
  '{provider:"apns",$environment,$applicationId,credentials:{$keyId,$teamId,$privateKey}}' |
  curl -fsS "$api/providers" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
    -H 'Content-Type: application/json' --data-binary @-
```

For FCM, set `PUSHBOY_FCM_TARGET_PROJECT` to the project that receives the send request. The IAM-authorized service account can belong to a different sender project. [Firebase cross-project authorization](https://firebase.google.com/docs/cloud-messaging/send/v1-api#authorize_a_service_account_from_a_different_project)

```bash
api=http://localhost:8080/v1
jq --arg applicationId "$PUSHBOY_FCM_TARGET_PROJECT" \
  '{provider:"fcm",environment:"production",$applicationId,credentials:.}' "$PUSHBOY_FCM_SERVICE_ACCOUNT_FILE" |
  curl -fsS "$api/providers" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
    -H 'Content-Type: application/json' --data-binary @-
```

New routes default to enabled. Copy the returned `id` into `PUSHBOY_PROVIDER_CONFIG_ID` and set `route` using the commands below. Responses contain metadata and readiness. Readiness reflects local checks and recorded provider authorization failures. These requests make no live provider probe.

```bash
route="$api/providers/$PUSHBOY_PROVIDER_CONFIG_ID"
curl -fsS "$api/providers" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
curl -fsS "$route" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

Set `PUSHBOY_CREDENTIAL_VERSION` to the route's current `credentialVersion` before either update. The first request disables the route and keeps its version. The second example replaces the FCM credentials, re-enables the route, and returns the next version. For APNs, build the replacement credentials with the same `jq --rawfile` fields as create. A stale version returns HTTP 409.

A recipient already selected under the previous credential version and still waiting to send receives a `SKIPPED` receipt with reason `recipient_stale`. Registrations selected after rotation use the replacement credentials, including those for previously scheduled jobs.

```bash
jq -n --argjson credentialVersion "$PUSHBOY_CREDENTIAL_VERSION" \
  '{$credentialVersion,enabled:false}' |
  curl -fsS -X PUT "$route" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
    -H 'Content-Type: application/json' --data-binary @-

jq --argjson credentialVersion "$PUSHBOY_CREDENTIAL_VERSION" \
  '{$credentialVersion,enabled:true,credentials:.}' "$PUSHBOY_FCM_SERVICE_ACCOUNT_FILE" |
  curl -fsS -X PUT "$route" -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
    -H 'Content-Type: application/json' --data-binary @-
```

Global `APNS_KEY_PATH` and `FCM_KEY_PATH` settings belong to [v0.1.0](https://github.com/mithileshchellappan/pushboy/blob/v0.1.0/docs/setup.md#provider-credentials).

To manage APNs broadcast channels, use a tenant key with `providers:manage` and that tenant's APNs provider route. Allow outbound HTTP/2 and TLS to the APNs channel-management endpoint for the route's environment.

- Sandbox at `api-manage-broadcast.sandbox.push.apple.com:2195`
- Production at `api-manage-broadcast.push.apple.com:2196`

<a name="private-live-activities"></a>

## Live Activities

Use the trusted backend to enroll each installation, register its Live Activity transport, and configure opt-in for each activity type. APNs starts use a start registration. FCM starts use an update registration selected by the enabled activity-type setting. A topic start also requires the account's Live Activity membership in that topic.

Send a start with a tenant key that has `send` scope. Use a new logical activity ID for a new run and an idempotency key unique to the operation. Set exactly one of `userId` and `topicId`.

```bash
operation_id=$(uuidgen)
curl -fsS -X POST "$PUSHBOY_URL/v1/live-activity/activities/order-123/start" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Idempotency-Key: $operation_id" \
  -H 'Content-Type: application/json' \
  --data-binary '{
    "topicId": "order-events",
    "activityType": "OrderAttributes",
    "payload": {"state": "preparing"},
    "options": {
      "alert": {"title": "Order received"},
      "attributesType": "OrderAttributes",
      "attributes": {"orderId": "123"}
    }
  }'
```

Pushboy sets the APNs start attributes `pushboyActivityId`, `pushboyInstanceId`, `pushboyInstallationId`, and the numeric `pushboyOwnershipVersion`. Include these fields in the app's ActivityKit attributes. The app and widget can compare the installation and ownership version with the current session to reconcile stale activities. ActivityKit may display an already-admitted start after logout before the app can dismiss it or the widget can hide its private content. APNs starts set `input-push-token` when the start registration reports `supportsBroadcastChannels`.

FCM sends `activity_id`, `instance_id`, `installation_id`, `ownership_version`, and `dispatch_version` as top-level data strings. Use these fields for delivery checks and read app content from `payload`. Discard messages for a different installation or ownership version. Within an instance, discard dispatch versions at or below the highest version already processed. Keep that version after an end so a delayed start or update cannot recreate the activity.

FCM end messages omit the collapse key, even when the request specifies one, so different activities' queued ends can stay independent. [FCM message collapsing](https://firebase.google.com/docs/cloud-messaging/customize-messages/collapsible-message-types)

On the trusted backend, forward the instance ID from the start, the installation's ownership version, the local activity ID, and the APNs update token to the binding endpoint. Use a tenant key with `devices:write`. This request authorizes that installation’s activity instance and stores its update token in one transaction. The provider route comes from the instance.

```bash
jq -n --arg instanceId "$PUSHBOY_INSTANCE_ID" --arg localActivityId "$PUSHBOY_LOCAL_ACTIVITY_ID" \
  --arg token "$PUSHBOY_APNS_UPDATE_TOKEN" --argjson expectedOwnershipVersion "$PUSHBOY_OWNERSHIP_VERSION" \
  '{$instanceId,$localActivityId,$token,$expectedOwnershipVersion}' |
  curl -fsS -X PUT \
    "$PUSHBOY_URL/v1/devices/$PUSHBOY_INSTALLATION_ID/live-activities/order-123/update-binding" \
    -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" -H 'Content-Type: application/json' --data-binary @-
```

The response returns `registrationId` and `bindingVersion`. The first binding uses version zero by default. To rotate the token, send the returned version as `expectedBindingVersion`. To report a local FCM activity or change its endpoint, send the existing FCM update `registrationId` in place of `token`. FCM can receive updates on the endpoint that accepted the start before a separate client binding.

An accepted start returns HTTP 202. If it finds no eligible installation, both the activity and the dispatch have status `FAILED`. Replaying the same start returns the same dispatch. Use a new logical activity ID for a new run.

A distinct start for the same tenant, user or topic, and activity type returns HTTP 409 while the existing activity is active, unexpired, and has no accepted end. After Pushboy accepts an explicit end, you can start a new activity of that type with a new logical activity ID.

Send changes with `POST /v1/live-activity/activities/{activityID}/update` and an object `payload`. Each update uses the bindings eligible at submission time. If no binding is ready and at least one current start is awaiting its update token, Pushboy returns HTTP 409. Retry the same update and key after a binding is ready. An activity with no remaining eligible starts or bindings completes an empty update. A device that binds later participates in future updates.

Send an explicit `POST .../{activityID}/end` with the final payload, or an empty request object to reuse the latest content state. End closes the activity to late starts and bindings and targets the eligible instances already bound. Use a fresh idempotency key for each operation and repeat that key and request if you retry.

With `read` scope, use `GET .../{activityID}` for logical state and `GET .../{activityID}/dispatches/{dispatchID}` with the returned dispatch ID for provider outcomes. `successCount` records provider acceptance. `failedCount` counts definitive failures. Add `successCount`, `failedCount`, `skippedCount`, and `unknownCount` to count terminal recipients once. The existing `failureCount` includes all terminal outcomes without provider acceptance. Its `skippedCount` subset changed eligibility before send, and the `unknownCount` subset has an unconfirmed provider outcome. Use client telemetry to confirm presentation or local dismissal.

Live Activity dispatches retry individual recipients after a definite temporary refusal or a failure before submission, up to `MAX_RETRY_NOTIFICATION` retries. APNs server errors wait at least 15 minutes. FCM uses exponential backoff with jitter starting at 60 seconds for rate limits and 10 seconds for server errors. A longer `Retry-After` delay takes precedence. [APNs retry guidance](https://developer.apple.com/documentation/usernotifications/handling-notification-responses-from-apns) · [FCM retry guidance](https://firebase.google.com/docs/cloud-messaging/scale-fcm#handling_retries) · [FCM quota guidance](https://firebase.google.com/docs/cloud-messaging/error-codes#quota-exceeded)

A definite failure counts immediately if the next permitted retry falls at or after activity expiry. Ambiguous submissions and expired claims count as terminal unknown outcomes. An end closes the activity after all recipients have a terminal outcome.

Account changes stop delivery to the activity under the previous ownership version, including when the same account returns later. The client handles local dismissal and cleanup on logout.

<a name="public-live-activity-channels-and-broadcast-delivery"></a>
<a name="public-live-activity-channel-recovery"></a>

## APNs broadcast channels

Use APNs broadcast channels for public event data. One broadcast request targets all subscribers to the channel.

On `/v1/live-activity/channels/{activityID}`, the tenant key needs `providers:manage` for `PUT` and `DELETE`, `read` for `GET`, and `send` for `POST /update` and `POST /end`. Broadcast requests require a JSON object `payload` (`content-state`) and optional `options`, validate the active channel and APNs route in PostgreSQL before sending, and publish to Apple's broadcast hosts (`https://api-broadcast.push.apple.com` for production and `https://api-broadcast.sandbox.push.apple.com` for sandbox; channel management uses `api-manage-broadcast.*`). Repeating `PUT` for the same mapping returns its state without sending another create request to APNs. A new active mapping returns 201, an existing active mapping returns 200, and an unfinished or uncertain creation returns 202. Only an active mapping exposes `channelId`.

If the state is `ambiguous`, use `DELETE` before provisioning again. For a known channel ID, Pushboy contacts the recorded APNs route. If deletion is interrupted, the mapping stays hidden in `deleting` and the operator can retry. If Pushboy never recorded a channel ID, deletion releases the local mapping and Apple may still have the channel. A crashed `provisioning` reservation can be removed after its 36-second creation and finalization window. During that window, `DELETE` returns 409. After a successful deletion, a new `PUT` can reuse the activity ID.

## Configuration

See the [runtime settings and defaults](../README.md#configuration) and [local environment example](../.env.example). For a bundled Compose deployment, set `PROVIDER_ENCRYPTION_ACTIVE_KEY_ID` and `PROVIDER_ENCRYPTION_KEYS` through the host environment or Compose settings. Use a Compose override to pass additional runtime settings into the service.

### Production throughput profile

The pre-tenant deployment's throughput settings are recorded in `deploy/production-throughput.env.example`.

## Verify API Setup

The liveness endpoint returns `pong`. After [bootstrap](#tenant-bootstrap), the second command lists topics for the authenticated tenant:

```bash
curl -fsS http://localhost:8080/v1/ping
curl -fsS http://localhost:8080/v1/topics \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY"
```

## Common Issues

When an API handler returns an unexpected error, look up the response's `X-Request-ID` in the server logs. The diagnostic includes the route template, operation, and a cause such as a PostgreSQL SQLSTATE. Successful key issuance and revocation also record the tenant, acting key ID, and target key ID.

### The server cannot connect to Postgres

Check `DATABASE_URL`, confirm Postgres is running, and confirm the database exists. In Docker Compose, the app uses the internal host name `postgres`, not `localhost`.

### Migrations cannot be found

Run Pushboy from the repository root when using `go run ./cmd/pushboy`. The migration path is `db/migrations/postgres`.

### A tenant provider is unavailable

Check that the tenant has an enabled provider route with credentials for the target app and environment. Confirm that the runtime has the encryption key the route uses and that the current registration belongs to that route.
