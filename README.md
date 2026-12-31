# Pushboy

[![Go](https://img.shields.io/badge/Go-1.24.4+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![OpenAPI](https://img.shields.io/badge/OpenAPI-3.1-6BA539.svg)](docs/openapi.yaml)

Pushboy is a self-hosted Go service for push notifications over APNs and FCM. Each app has its own users, installations, topics, provider credentials, and scheduled jobs. Pushboy records provider outcomes in PostgreSQL and supports Live Activities and APNs broadcast channels.

## Quick Start

To run the tenant API with Docker Compose, install the development branch and run the command the installer prints:

```bash
curl -fsSL https://raw.githubusercontent.com/mithileshchellappan/pushboy/main/scripts/setup.sh | PUSHBOY_VERSION=main sh
```

Once `curl -fsS http://localhost:8080/v1/ping` returns `pong`, [bootstrap your first tenant and server key](docs/setup.md#tenant-bootstrap). See the [setup guide](docs/setup.md) for a manual checkout, local Go process, or provider credentials. Follow the [upgrade procedure](docs/setup.md#upgrade-and-rollback) before starting against an older database.

For the published single-tenant release, follow the [v0.1.0 setup guide](https://github.com/mithileshchellappan/pushboy/blob/v0.1.0/docs/setup.md). The 0.x releases may introduce breaking changes.

## Configuration

Copy [`.env.example`](.env.example) for a local process. Pushboy reads the process environment and fills missing values from `.env` in the working directory. Configure tenant APNs and FCM credentials through the [provider management API](docs/setup.md#tenant-provider-credentials).

| Variable | Default | Notes |
| --- | --- | --- |
| `SERVER_PORT` | `:8080` | HTTP bind address. |
| `ADMIN_ORIGIN` | empty | Enables the [operator admin API](docs/setup.md#operator-admin-api) at this exact HTTPS origin. |
| `DATABASE_URL` | `postgres://localhost:5432/pushboy?sslmode=disable` | PostgreSQL connection string. Also used by migration, bootstrap, operator, and backfill commands. Set it explicitly for backfill. |
| `DATABASE_MAX_OPEN_CONNS` | `50` | Connection limit for the server and its database commands. Push page scans, receipt claims and admission queries together use at most half the pool, rounded down with a minimum of one. |
| `PROVIDER_ENCRYPTION_ACTIVE_KEY_ID` | empty | ID used to encrypt new tenant provider credentials. |
| `PROVIDER_ENCRYPTION_KEYS` | empty | JSON object mapping key IDs to standard-base64-encoded 32-byte keys. Inject both encryption settings through your secret manager. |
| `WORKER_COUNT` | `10` | Shared concurrency for job planning and for range scanning. Each stage can run one additional assignment for a tenant with no active work there. Concurrent page reads use one quarter of `DATABASE_MAX_OPEN_CONNS`, rounded down and clamped to 2–8, subject to the shared query and connection limits. |
| `SENDER_COUNT` | `2000` | Push sender workers. |
| `JOB_QUEUE_SIZE` | `1000` | Waiting capacity for each shared job and range queue. Zero requires a waiting reader. See [queue limits](docs/recovery.md#recovery-during-push-dispatch). |
| `TASK_QUEUE_SIZE` | `10000` | Waiting capacity for receipts between range workers and senders. Zero requires a waiting sender. |
| `DLQ_QUEUE_SIZE` | `50000` | Buffer between push senders and outcome persistence. |
| `BATCH_SIZE` | `5000` | Page size for pending push receipts and Live Activities. Push scans page up to 500 members independently of device windows. The first window offers up to 64 eligible devices for estimates above 1,024 members or 128 otherwise, capped by this setting. Later windows offer up to 2,048. |
| `OUTCOME_BATCH_SIZE` | `1000` | Push outcomes per database flush. |
| `OUTCOME_FLUSH_SECONDS` | `10` | Maximum delay between push outcome flushes. |
| `SHUTDOWN_TIMEOUT_SECONDS` | `120` | Time limit for each shutdown phase, HTTP shutdown and worker drain. |
| `PUSHBOY_PERF` | `0` | Set to `1` to print aggregate diagnostics to stdout on graceful shutdown. Reports mean push queue waits and provider HTTP response time, cumulative database pool wait, allocation count and allocated bytes. A mean of −1 indicates no samples. |
| `LA_WORKER_COUNT` | `5` | Live Activity fanout workers. |
| `LA_SENDER_COUNT` | `300` | Live Activity sender workers. |
| `LA_JOB_QUEUE_SIZE` | `1000` | Buffer for pending Live Activity jobs. |
| `LA_TASK_QUEUE_SIZE` | `5000` | Buffer between Live Activity fanout and senders. |
| `LA_QUEUE_SIZE` | unset | Compatibility fallback for either Live Activity queue when its dedicated setting is omitted. |
| `MAX_RETRY_NOTIFICATION` | `3` | Provider retries after the initial APNs or FCM attempt. |
| `APNS_CLIENT_POOL` | `8` | Push-lane APNs HTTP/2 transports per provider route. |
| `APNS_MAX_CONCURRENT` | `0` | Push-lane APNs in-flight cap. A value of `0` derives it from the pool size. |
| `LA_APNS_CLIENT_POOL` | `APNS_CLIENT_POOL` | APNs transports for Live Activities and channel management. |
| `LA_APNS_MAX_CONCURRENT` | `APNS_MAX_CONCURRENT` | APNs Live Activity in-flight cap. |
| `FCM_CLIENT_POOL` | `4` | Push-lane FCM HTTP transports per provider route. |
| `FCM_MAX_CONCURRENT` | `360` | Push-lane FCM in-flight cap. A value of `0` derives it from the pool size. |
| `LA_FCM_CLIENT_POOL` | `FCM_CLIENT_POOL` | FCM transports per Live Activity provider route. |
| `LA_FCM_MAX_CONCURRENT` | `FCM_MAX_CONCURRENT` | FCM Live Activity in-flight cap. |
| `APNS_ENDPOINT` | empty | Test-only APNs endpoint override. Leave unset for normal operation. |

The installer reads `PUSHBOY_VERSION` when choosing a checkout. It writes `PUSHBOY_IMAGE` and `PUSHBOY_COMPOSE_SERVICE` for Docker Compose when installing a release. The bundled Compose stack sets its own database URL and worker defaults. Use a Compose override to pass additional runtime settings into that container.

## API Examples

Use a tenant server key from a trusted backend. The setup guide covers [creating users](docs/setup.md#tenant-user-api), [registering installations and tokens](docs/setup.md#installation-api), and [starting and updating Live Activities](docs/setup.md#live-activities).

<details>
<summary>Create a topic</summary>

Topic creation, detail and list responses include `NormalSubscriberCount`. This counts each user subscribed to normal push once, regardless of how many devices they have. Users subscribed only to Live Activities are excluded.

```bash
curl -X POST http://localhost:8080/v1/topics \
  -H "Authorization: Bearer $PUSHBOY_SERVER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"id":"broadcast","name":"Broadcast"}'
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

## iOS SDK

The Swift package in [`sdk/ios`](sdk/ios) keeps one app installation's account, APNs token, topics and notification permission in step with Pushboy. It supports iOS 15 or later and builds with Xcode 26 or later. It is a preview without a release. Add it to Xcode as a local package.

```swift
let pushboy = try PushboyClient(
    publicAppKey: publicAppKey,
    providerConfigId: providerConfigId,
    apiURL: URL(string: "https://push.example.com")!
)
pushboy.syncAutomatically { error in handle(error) }
```

This client enrolls the phone and registers its token with your server. [Enable phone access](docs/setup.md#mobile-enrollment) there first to get `publicAppKey`. `providerConfigId` is the ID of your app's APNs [provider route](docs/setup.md#tenant-provider-credentials). `apiURL` has to use HTTPS, except on `localhost`. The SDK keeps the secret of the installation in the Keychain. Never put a Pushboy server key in an app.

Phones cannot change accounts, topics or notification permission, turn push off or revoke themselves on the server [yet](https://github.com/mithileshchellappan/pushboy/issues/177). With `apiURL` the methods for that throw an error, usually `.unsupported`. Until then your backend can assign the account with its server key. Wait until a `sync()` has succeeded and `owner` is set. Then send `installationId` and `owner.ownershipVersion` to your backend, which can [identify](docs/setup.md#installation-api) the installation with them. The version goes up with every change of account, so for each later login or logout your backend has to use the `ownershipVersion` from Pushboy's last answer. The SDK does not notice these changes: `isIdentified` stays `false`, and `owner` can be out of date. Your backend must not create the installation itself, because the phone could then no longer enroll and would get `.revoked`.

To build against the complete SDK, pass your own `transport`, for example a mock:

```swift
let pushboy = try PushboyClient(
    publicAppKey: "store-ios",
    providerConfigId: providerConfigId,
    proof: { request in try await backend.proof(for: request) },
    transport: { request, proof in try await mock.respond(to: request, proof: proof) }
)
pushboy.syncAutomatically { error in handle(error) }
try pushboy.identify(namespace: "store", externalId: customerId)
```

`proof` asks your own backend to approve the exact account or private topic change in `request`. Return `nil` if the backend refuses for good. Throw if a later attempt could succeed, for example when the backend cannot be reached or the user's session has to be renewed first.

Create one client per app key at launch and keep it for as long as the app runs, for example in a property of the app delegate. A client that is released stops. Each change is saved on the device before its method returns, but nothing is sent before the app calls `syncAutomatically` or `sync()`.

`syncAutomatically` sends the saved changes at once, after every further change, when the app enters the foreground and when the network returns or changes. Call it once at launch, or after the user has agreed if your app asks for consent. After an error it waits before the next attempt: 1 second at first, then twice as long each time, up to 1 minute. New changes wait too. Only entering the foreground, a new network or a call of `sync()` ends the pause early. Call `sync()` after a change that should not wait, for example a logout. An app with scenes also enters the foreground right after its launch, so a first attempt that fails at once, for example with a mock, is repeated once without a pause. A refused change that is dropped does not stop the others.

The closure receives every error on a background thread, including those that `sync()` throws. They arrive at the end of an attempt, which can take 30 seconds if a later request hangs. The client keeps the closure, so capture the client weakly in it. Do not call `sync()` there, because that would skip the pause.

`sync()` sends the saved changes now and throws the first error. Use it alone if your app decides itself when to send, for example in its tests. Without `syncAutomatically` it stops at that error and keeps the remaining changes for the next call, unless the table below says they are dropped. An interrupted request is retried with the same operation ID, even after a restart. Overlapping calls share one run and its result. Cancelling a caller does not stop the run.

`proof` and `transport` each have 30 seconds to answer. Time in which iOS suspends the app does not count. If a new login or logout replaces their request, the next attempt stops waiting for them at once. In both cases the SDK cancels the callback's task and ignores a late answer. Stop the request when that happens, as the async methods of `URLSession` do. Otherwise it can still be running when the next call starts, and an old topic or permission change can arrive after a newer one. Do not block the thread inside a callback, for example with a semaphore. Do not call `sync()` there either, because it would wait for itself until the time is up. While a callback that took too long is still running, `syncAutomatically` repeats its request only when the app enters the foreground, the network changes or you call `sync()`. Until then the changes behind it wait, and the closure receives `.timedOut` after every pause.

- **Token:** call `registerForRemoteNotifications()` on every launch and pass the result to `didRegisterForRemoteNotifications(deviceToken:)`. The token does not depend on notification permission. Report permission with `updateNotificationPermission(_:)` on every launch and when it changes. `invalidateRegistration()` turns push off until a token is passed again, so an app that keeps push off must not pass the token at the next launch.
- **Account:** an installation starts anonymous. Only behind your own `transport` can your backend give it an account before the phone enrolls. The latest `identify` or `logout` wins, even while an earlier login is being sent. A switch to another account signs the previous one out first, so its notifications stop even if the new login has to wait. That also happens if the app switches back before anything was sent. The SDK does not know about an account that your backend assigned itself, so a refused login may or may not sign that account out. If your backend does that, call `logout()` before the switch. A refused login leaves the installation signed out and drops the topic changes queued behind it. Only a refused repeat of a login that the SDK has already confirmed changes nothing. `sync()` finishes the sign-out before it reports the refusal, or in the next call if the connection fails. Leaving an account discards its unsent topic changes. A change of account goes ahead of token and permission changes, even while one of them is being sent. They wait until a login is approved or refused, so a new phone gets no push before that.
- **Topics:** `setSubscription(_:subscribed:)` accepts public topics before and after a login. A private topic needs a confirmed login and approval from `proof`. Right after a first `identify` the method still throws `.identificationRequired`, so wait for a successful `sync()`. Topic changes also go ahead of token and permission changes, so one that keeps failing delays the push token.
- **Reinstall:** state is kept in Application Support and left out of backups. A reinstalled app or restored phone normally enrolls as a new installation and takes over its token. With `apiURL` it proves its right to the token with the secret of the previous installation, which stays in the Keychain when the app is deleted.
- **Revoke:** `revoke()` retires the installation. After it syncs, `startNewInstallation()` enrolls again.
- **Launch:** the initializer throws `.installationInUse` while another client uses the same app key. It throws a file error while the phone has not been unlocked since a restart, so try again after the unlock. Do not share the storage directory with an app extension.

With `syncAutomatically` you do not need the calls of `sync()` that this table mentions.

| Error | Cause | Next step |
| --- | --- | --- |
| `.rejected(operation)` | Pushboy or your backend refused this change. A refused enrollment, refresh, logout or revocation stays queued. Any other refused change is dropped. | Correct the input or ask the user to sign in again. Call `sync()` again to send the changes behind it. |
| `.rejected(.claim)` | Another installation holds the token, and this phone has no secret that Pushboy accepts for it, for example because your backend revoked the previous installation's access. | Let your backend check the phone and [move the token](docs/setup.md#installation-api) with its server key. The SDK tries again at the next launch. |
| `.ownershipConflict` | The account was changed outside this app. Its unsent topic changes were dropped. | Call `identify` or `logout`, then set the topics again. |
| `.registrationConflict` | Another installation or account holds the token, or the registration changed twice during one `sync()`. The change stays queued, so push can still be on after `invalidateRegistration()`. | Identify the token's account if needed. The next `sync()` tries again. |
| `.revoked` | Pushboy revoked the installation, for example because its account was deleted, or its secret is missing from the Keychain. Each `sync()` reports it until the app responds. | Call `startNewInstallation()`, then set the token, account, permission and topics again. |
| `.proofRequired` | A saved login or private topic change needs `proof`, but the client was created without it. | Create the client with `proof`. |
| `.invalidResponse` | The reply does not fit the request. The change stays queued. | Check `apiURL` or fix the transport. |
| `.unavailable` | The server is overloaded, down or asked to try again later. Pushboy also does that while phone access is off and for an unknown `publicAppKey`. The change stays queued. | Call `sync()` later. If it keeps happening, check the key and the server's settings. |
| `.unsupported` | Phones cannot make this change on the server yet. Nothing was saved. | Let your backend make the change, or use your own transport. |
| `.timedOut` | `proof` or `transport` did not answer within 30 seconds. The change stays queued. | Call `sync()` later. If it happens again, make sure the callback returns or throws within 30 seconds, for example with a shorter network timeout. |
| An error from `proof`, `transport`, the network or the Keychain, or a file error | The outcome is unknown or could not be saved. | Call `sync()` later. |

`transport` sends one request and returns Pushboy's answer. It throws when the outcome is unknown or a later attempt could succeed.

| `request.operation` | Accepted | An expected version is out of date |
| --- | --- | --- |
| `.enroll`, `.refresh`, `.permission` | `.installation` | |
| `.identify`, `.logout` | `.installation` | `.ownershipConflict` |
| `.membership` | `.accepted` | `.ownershipConflict` |
| `.register` | `.registration`, or `.bound` when another installation holds the token | `.registrationConflict` |
| `.claim` | `.registration` | `.registrationConflict` |
| `.invalidateRegistration` | `.accepted` | `.registrationConflict` |
| `.revoke` | `.accepted` | |

`.registrationConflict(current:)` carries the registration Pushboy now has for this installation, or `nil` if there is none. Return it also when an old device of another account holds the token, and when there was nothing left to invalidate. Any request can also be `.rejected` when Pushboy refuses it for good, or `.revoked` when Pushboy no longer knows the installation.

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

PostgreSQL stores jobs, recipients, and receipts. One Pushboy process runs separate queues and worker pools for normal push and Live Activities. Each send rechecks its provider route and recipient before calling APNs or FCM. The channel management routes provision and delete APNs broadcast channels directly.

## Comparison

| Capability | Pushboy | Firebase Cloud Messaging | OneSignal | AWS SNS | Gorush |
| --- | --- | --- | --- | --- | --- |
| Source model | MIT open source | Proprietary Google-managed service | Proprietary hosted service | Proprietary AWS-managed service | MIT open source |
| Deployment | Self-hosted Go binary/container | Google-managed | OneSignal-managed | AWS-managed | Self-hosted Go binary/container |
| Primary shape | Push and Live Activity orchestration | Device push transport | Engagement platform | Pub/sub and mobile push service | Push gateway |
| APNS support | Yes | Yes, through FCM setup | Yes | Yes | Yes |
| FCM support | Yes | Native | Yes | Yes | Yes |
| Topic fanout | App-owned topic table | FCM topics and conditions | Audiences/segments/tags | SNS topics with mobile endpoints | No persisted app topic model |
| User-token-topic ownership | Built in | You build it | Platform-owned | You build app user mapping on top | You supply tokens per request |
| Persisted jobs and receipts | Built in | Provider message ids and Firebase tooling | Platform analytics | CloudWatch/SNS delivery status options | Stats/metrics focus |
| Live Activities | Yes, with unified activity sends | Yes | Yes | Yes | No |
| SDK dependency | None required for server callers | Client SDK and Admin SDK are the normal path; HTTP v1 also exists | SDK-centered for identity, delivery tracking, and Live Activities; REST API for sends | AWS SDK/API centered | REST API and CLI |

Public docs checked for this comparison: [FCM Live Activities](https://firebase.google.com/docs/cloud-messaging/customize-messages/live-activity), [OneSignal Live Activities](https://documentation.onesignal.com/docs/en/live-activities-developer-setup), [AWS SNS mobile push](https://docs.aws.amazon.com/sns/latest/dg/sns-mobile-application-as-subscriber.html), and [Gorush](https://github.com/appleboy/gorush).

## Documentation

- [Setup guide](docs/setup.md)
- [Queue handoff and delivery recovery](docs/recovery.md)
- [APNs broadcast channel management and recovery](docs/setup.md#apns-broadcast-channels)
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
