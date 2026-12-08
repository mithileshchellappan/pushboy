# Pushboy

[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![OpenAPI](https://img.shields.io/badge/OpenAPI-3.1-6BA539.svg)](docs/openapi.yaml)

Pushboy is a self-hosted Go service for push notifications over APNs and FCM. The development branch's authenticated `/v1` API manages tenant users, installation enrollment and account changes, normal push and Live Activity registrations, topics, user and topic notifications and receipts, provider routes, private Live Activities, and public APNs Live Activity channels.

For the API that predates tenant authentication, use the [v0.1.0 release and its documentation](https://github.com/mithileshchellappan/pushboy/tree/v0.1.0). Use the [current OpenAPI specification](docs/openapi.yaml) for development endpoints and the [setup guide](docs/setup.md#upgrade-and-rollback) before moving an existing database.

## Contents

- [Why Pushboy](#why-pushboy) - the ownership problem this repo solves
- [What It Does](#what-it-does) - APNS, FCM, topics, scheduling, receipts, and Live Activities
- [Project Status](#project-status) - current release scope
- [Quick Start](#quick-start) - run the service locally
- [Setup Guide](docs/setup.md) - detailed Docker, Postgres, APNS, and FCM setup
- [Public APNs channel management](docs/setup.md#public-live-activity-channel-recovery) - provision, inspect, and delete channels
- [Docker](#docker) - build and run the container
- [Configuration](#configuration) - environment variables
- [API Examples](#api-examples) - common curl flows
- [Architecture](#architecture) - push and Live Activity delivery
- [Comparison](#comparison) - Firebase, OneSignal, AWS SNS, and Gorush
- [OpenAPI](#openapi) - machine-readable API spec
- [Documentation](#documentation) - supporting project docs
- [License](#license) - MIT

## Why Pushboy

APNS and FCM deliver to devices, but most apps still need a backend layer that owns application users, device tokens, topics, scheduled jobs, receipts, and Live Activity state. Managed products can solve that, but they usually move the ownership boundary into a hosted platform. Pushboy keeps that orchestration layer in your infrastructure while still using APNS and FCM as the final transports.

## What It Does

- Manages users, installations, provider registrations, and topic memberships within each tenant.
- Schedules user and topic push notifications and records their delivery receipts in PostgreSQL.
- Dispatches installation-bound Live Activities and manages public APNs broadcast channels.
- Runs as a single Go binary or Docker container. The [OpenAPI document](docs/openapi.yaml) describes the HTTP API.

## Project Status

Pushboy 0.x releases are previews and may include breaking changes. See the [changelog](CHANGELOG.md) for changes between versions.

## Quick Start

Requirements:

- Go 1.24+
- Postgres

Fast Docker setup:

```bash
curl -fsSL https://raw.githubusercontent.com/mithileshchellappan/pushboy/main/scripts/setup.sh | sh
```

Run the Compose command printed by the installer. It selects the latest stable release by default and saves the image selection for future runs. To pin a specific release:

```bash
curl -fsSL https://raw.githubusercontent.com/mithileshchellappan/pushboy/main/scripts/setup.sh | PUSHBOY_VERSION=v0.1.0 sh
```

Use `PUSHBOY_VERSION=main` to build the development branch locally. The historical `v0.0.0` tag also builds from source.

Manual local setup:

```bash
git clone https://github.com/mithileshchellappan/pushboy.git
cd pushboy
cp .env.example .env
```

Create a Postgres database and update `DATABASE_URL` in `.env`:

```bash
createdb pushboy
```

Run the server:

```bash
go run ./cmd/pushboy
```

An empty database initializes on startup. For an existing older schema, follow the [offline migration instructions](docs/setup.md#upgrade-and-rollback) and [backfill verified legacy registrations](docs/setup.md#backfill-legacy-registrations). Check the process:

```bash
curl http://localhost:8080/v1/ping
```

Expected response:

```text
pong
```

## Docker

Build the image:

```bash
docker build -t pushboy:dev .
```

Or run Pushboy and Postgres together:

```bash
docker compose up --build
```

Run it with a reachable PostgreSQL URL:

```bash
docker run --rm \
  -p 8080:8080 \
  --env-file .env \
  pushboy:dev
```

Inside Docker, `localhost` points at the container itself. If Postgres is running on your host, use a Docker-accessible hostname such as `host.docker.internal` on macOS, or put Pushboy and Postgres on the same Docker network.

The image runs as a non-root user, exposes port `8080`, copies Postgres migrations into `/app/db/migrations`, and includes a liveness health check against `/v1/ping`.

## Configuration

Copy [`.env.example`](.env.example) for a local process. Pushboy reads the process environment and fills missing values from `.env` in the working directory. Configure tenant APNs and FCM credentials through the [provider management API](docs/setup.md#tenant-provider-credentials).

| Variable | Default | Notes |
| --- | --- | --- |
| `SERVER_PORT` | `:8080` | HTTP bind address. |
| `ADMIN_ORIGIN` | empty | Enables the [operator admin API](docs/setup.md#operator-admin-api) at this exact HTTPS origin. |
| `DATABASE_URL` | `postgres://localhost:5432/pushboy?sslmode=disable` | PostgreSQL connection string. Also used by migration, bootstrap, operator, and backfill commands. Set it explicitly for backfill. |
| `DATABASE_MAX_OPEN_CONNS` | `50` | Connection limit for the server and its database commands. |
| `PROVIDER_ENCRYPTION_ACTIVE_KEY_ID` | empty | ID used to encrypt new tenant provider credentials. |
| `PROVIDER_ENCRYPTION_KEYS` | empty | JSON object mapping key IDs to standard-base64-encoded 32-byte keys. Inject both encryption settings through your secret manager. |
| `WORKER_COUNT` | `10` | Push workers that fan out jobs into token batches. |
| `SENDER_COUNT` | `2000` | Push sender workers. |
| `JOB_QUEUE_SIZE` | `1000` | Buffer for pending push jobs. |
| `TASK_QUEUE_SIZE` | `10000` | Buffer between push fanout and senders. |
| `DLQ_QUEUE_SIZE` | `50000` | Buffer between push senders and outcome persistence. |
| `BATCH_SIZE` | `5000` | Token batch size read from PostgreSQL. |
| `OUTCOME_BATCH_SIZE` | `1000` | Push outcomes per database flush. |
| `OUTCOME_FLUSH_SECONDS` | `10` | Maximum delay between push outcome flushes. |
| `SHUTDOWN_TIMEOUT_SECONDS` | `120` | Time limit for each shutdown phase, HTTP shutdown and worker drain. |
| `LA_WORKER_COUNT` | `5` | Private Live Activity fanout workers. |
| `LA_SENDER_COUNT` | `300` | Private Live Activity sender workers. |
| `LA_JOB_QUEUE_SIZE` | `1000` | Buffer for pending private Live Activity jobs. |
| `LA_TASK_QUEUE_SIZE` | `5000` | Buffer between private Live Activity fanout and senders. |
| `LA_QUEUE_SIZE` | unset | Compatibility fallback for either private Live Activity queue when its dedicated setting is omitted. |
| `MAX_RETRY_NOTIFICATION` | `3` | Provider retries after the initial APNs or FCM attempt. |
| `APNS_CLIENT_POOL` | `8` | Push-lane APNs HTTP/2 transports per provider route. |
| `APNS_MAX_CONCURRENT` | `0` | Push-lane APNs in-flight cap. A value of `0` derives it from the pool size. |
| `LA_APNS_CLIENT_POOL` | `APNS_CLIENT_POOL` | APNs transports for private Live Activities and channel management. |
| `LA_APNS_MAX_CONCURRENT` | `APNS_MAX_CONCURRENT` | APNs Live Activity in-flight cap. |
| `FCM_CLIENT_POOL` | `4` | Push-lane FCM HTTP transports per provider route. |
| `FCM_MAX_CONCURRENT` | `360` | Push-lane FCM in-flight cap. A value of `0` derives it from the pool size. |
| `LA_FCM_CLIENT_POOL` | `FCM_CLIENT_POOL` | FCM transports per private Live Activity provider route. |
| `LA_FCM_MAX_CONCURRENT` | `FCM_MAX_CONCURRENT` | FCM Live Activity in-flight cap. |
| `APNS_ENDPOINT` | empty | Test-only APNs endpoint override. Leave unset for normal operation. |

The installer reads `PUSHBOY_VERSION` when choosing a checkout. It writes `PUSHBOY_IMAGE` and `PUSHBOY_COMPOSE_SERVICE` for Docker Compose when installing a release. The bundled Compose stack sets its own database URL and worker defaults. Use a Compose override to pass additional runtime settings into that container.

## API Examples

Examples for the global token, subscription, and Live Activity job routes apply to [v0.1.0](https://github.com/mithileshchellappan/pushboy/tree/v0.1.0). Use the [current OpenAPI specification](docs/openapi.yaml) for tenant endpoints and the [setup guide](docs/setup.md#live-activity-registrations) to register Live Activity endpoints and configure auto-start. The [private Live Activity example](docs/setup.md#private-live-activities) shows how to start an activity, bind its update token, and read dispatch results.

Create, list, fetch, and delete tenant users with a backend bearer key. Pushboy assigns each tenant user a UUID. See the [tenant user API examples](docs/setup.md#tenant-user-api).

Enroll an app installation, identify or log out its owner, and register or refresh its push token through the [installation API examples](docs/setup.md#installation-api).

To create, inspect, rotate, or disable a tenant's APNs or FCM route, use the [provider setup examples](docs/setup.md#tenant-provider-credentials). The upload examples read credentials from local files.

<details>
<summary>Create a topic</summary>

```bash
curl -X POST http://localhost:8080/v1/topics \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"id":"broadcast","name":"Broadcast"}'
```

</details>

<details>
<summary>Register an APNS or FCM device token for the legacy topic API</summary>

This request uses a legacy user ID and creates the legacy user if needed.

```bash
curl -X POST http://localhost:8080/v1/users/tokens \
  -H "Content-Type: application/json" \
  -d '{
    "id": "user-123",
    "platform": "apns",
    "token": "device-token"
  }'
```

</details>

<details>
<summary>Send a notification to one tenant user</summary>

Set `PUSHBOY_USER_UID` to the UID returned by tenant user creation and use a `PUSHBOY_SERVER_KEY` with `send` scope. The send targets installations with push registrations provisioned for that tenant.

```bash
curl -X POST "http://localhost:8080/v1/users/$PUSHBOY_USER_UID/send" \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "title": "Order update",
    "body": "Your driver is nearby.",
    "collapse_id": "order-123",
    "data": {
      "orderId": "order-123"
    }
  }'
```

</details>

<details>
<summary>Publish to a topic</summary>

Create the topic in your tenant and use a `PUSHBOY_SERVER_KEY` with `send` scope. The job targets active registrations of users subscribed to the topic's normal lane.

```bash
curl -X POST http://localhost:8080/v1/topics/broadcast/publish \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "title": "Maintenance complete",
    "body": "All systems are back online."
  }'
```

</details>

<details>
<summary>Schedule a future notification</summary>

Set `PUSHBOY_SCHEDULED_AT` to a future RFC3339 timestamp. Use the returned `job_id` to read the job or its receipts with a key that has `read` scope.

```bash
curl -X POST http://localhost:8080/v1/topics/broadcast/publish \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d @- <<EOF
{
  "title": "Reminder",
  "body": "Your session starts soon.",
  "scheduled_at": "$PUSHBOY_SCHEDULED_AT"
}
EOF
```

</details>

<details>
<summary>Register a Live Activity token</summary>

```bash
curl -X POST http://localhost:8080/v1/live-activity/tokens \
  -H "Content-Type: application/json" \
  -d '{
    "userId": "user-123",
    "topicId": "orders",
    "activityId": "order-123",
    "platform": "apns",
    "tokenType": "update",
    "token": "live-activity-update-token"
  }'
```

</details>

<details>
<summary>Start a Live Activity</summary>

```bash
curl -X POST http://localhost:8080/v1/live-activity/jobs \
  -H "Content-Type: application/json" \
  -d '{
    "action": "start",
    "activityId": "order-123",
    "activityType": "OrderDeliveryAttributes",
    "userId": "user-123",
    "payload": {
      "status": "driver_assigned",
      "etaMinutes": 18
    },
    "options": {
      "alert": {
        "title": "Order update",
        "body": "Your driver is on the way."
      },
      "attributesType": "OrderDeliveryAttributes",
      "attributes": {
        "orderId": "order-123"
      },
      "priority": "high"
    }
  }'
```

</details>

## Architecture

```mermaid
flowchart LR
    API["Tenant HTTP API"] --> DB[(PostgreSQL)]
    DB --> Push["Push scheduler and workers"]
    DB --> Activities["Live Activity scheduler and workers"]
    Push --> Providers["Tenant APNs and FCM routes"]
    Activities --> Providers
    Push --> Outcomes["Push outcome worker"] --> DB
    Activities -->|settle attempts| DB
```

PostgreSQL stores jobs, recipients, and receipts. One Pushboy process runs separate queues and worker pools for normal push and private Live Activities. Each send rechecks its provider route and recipient before calling APNs or FCM. The public channel management routes provision and delete APNs channels directly.

## Comparison

APNS and FCM are still the device transports; Pushboy is the self-hosted orchestration layer above them.

| Capability | Pushboy | Firebase Cloud Messaging | OneSignal | AWS SNS | Gorush |
| --- | --- | --- | --- | --- | --- |
| Source model | MIT open source | Proprietary Google-managed service | Proprietary hosted service | Proprietary AWS-managed service | MIT open source |
| Deployment | Self-hosted Go binary/container | Google-managed | OneSignal-managed | AWS-managed | Self-hosted Go binary/container |
| Primary shape | Push and Live Activity orchestration | Device push transport | Engagement platform | Pub/sub and mobile push service | Push gateway |
| APNS support | Yes | Yes, through FCM setup | Yes | Yes | Yes |
| FCM support | Yes | Native | Yes | Yes | Yes |
| Extra push providers | Adding support soon | No | Web, Huawei, Amazon, macOS, Windows | Other AWS-supported endpoint types | HMS |
| Topic fanout | App-owned topic table | FCM topics and conditions | Audiences/segments/tags | SNS topics with mobile endpoints | No persisted app topic model |
| User-token-topic ownership | Built in | You build it | Platform-owned | You build app user mapping on top | You supply tokens per request |
| Persisted jobs and receipts | Built in | Provider message ids and Firebase tooling | Platform analytics | CloudWatch/SNS delivery status options | Stats/metrics focus |
| Live Activities | Yes, with unified activity sends | Yes | Yes | Yes | No |
| SDK dependency | None required for server callers | Client SDK and Admin SDK are the normal path; HTTP v1 also exists | SDK-centered for identity, delivery tracking, and Live Activities; REST API for sends | AWS SDK/API centered | REST API and CLI |

Pushboy owns the application layer above APNS and FCM: users, device tokens, app topics, jobs, receipts, and unified Live Activity dispatch state.

Public docs checked for this comparison: [FCM Live Activities](https://firebase.google.com/docs/cloud-messaging/customize-messages/live-activity), [OneSignal Live Activities](https://documentation.onesignal.com/docs/en/live-activities-developer-setup), [AWS SNS mobile push](https://docs.aws.amazon.com/sns/latest/dg/sns-mobile-application-as-subscriber.html), and [Gorush](https://github.com/appleboy/gorush).

## OpenAPI

The API spec lives at [docs/openapi.yaml](docs/openapi.yaml).

## Documentation

- [Setup guide](docs/setup.md)
- [Public APNs channel management and recovery](docs/setup.md#public-live-activity-channel-recovery)
- [OpenAPI spec](docs/openapi.yaml)
- [Postman collection](pushboy.postman_collection.json)
- [Security policy](SECURITY.md)
- [Contributing guide](CONTRIBUTING.md)
- [Code of conduct](CODE_OF_CONDUCT.md)
- [Changelog](CHANGELOG.md)
- [Postgres migrations](db/migrations/postgres)
- [Systemd example](deploy/pushboy.service)

## License

MIT License. See [LICENSE](LICENSE).
