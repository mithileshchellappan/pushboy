# Security Policy

## Supported Status

Security fixes are developed on `main`. For the earlier single-tenant release, see the [v0.1.0 security policy](https://github.com/mithileshchellappan/pushboy/blob/v0.1.0/SECURITY.md).

## Current Security Model

The `/v1` management and send routes require scoped tenant bearer keys. The optional [operator admin API](docs/setup.md#operator-admin-api) uses its own origin and session cookie. Users, installations, topics, provider routes, jobs, and delivery receipts are scoped to a tenant. `/v1/ping` is public. Keep server keys in trusted backends. Terminate TLS and enforce rate limits at the gateway or reverse proxy.

## Sensitive Data

Pushboy stores device tokens, notification payloads, Live Activity payloads, delivery receipts, and job metadata in Postgres. These values may be user data in your application.

Recommended deployment controls:

- Use a private Postgres instance.
- Encrypt database storage at rest.
- Restrict direct database access.
- Rotate APNS and FCM credentials if they are ever copied into logs, tickets, issue comments, or shell history.
- Configure APNs and FCM credentials using the [tenant provider API](docs/setup.md#tenant-provider-credentials). Keep the server’s provider encryption keyring in your secret manager.
- Keep `.env`, `keys/`, `.p8` files, service-account JSON, and database dumps out of git.

## Reporting A Vulnerability

Please do not report security vulnerabilities in public GitHub issues.

To report an issue privately:

1. Use GitHub private vulnerability reporting for this repository if available.
2. Include the affected route, deployment assumptions, reproduction steps, and expected impact.
3. Avoid including real device tokens, APNS keys, Firebase service accounts, database URLs, or production payloads.

If private vulnerability reporting is not enabled yet, contact the maintainer through their GitHub profile and ask for a private disclosure channel.

## What To Report

Security reports are especially useful for:

- Authentication or authorization bypasses.
- Cross-user or cross-tenant data access.
- Device-token exfiltration or unauthorized token deletion.
- Unauthorized notification or Live Activity dispatch.
- Secret leakage in images, logs, errors, examples, or release artifacts.
- SQL injection, request smuggling, SSRF, path traversal, or unsafe file access.
- Denial-of-service issues against the API, worker pools, or database.

## Deployment limitations

`/v1/ping` reports process liveness. Worker queues run within one process. PostgreSQL persists accepted work and records uncertain delivery outcomes after a crash. See [queue recovery](docs/recovery.md) for retry and delivery guarantees.
