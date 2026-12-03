# Contributing

Thanks for taking the time to improve Pushboy.

Pushboy is still pre-1.0, so contributions that clarify behavior, harden operations, improve API safety, add tests, or make deployment easier are especially valuable.

## Ground Rules

- Keep changes narrow and behavior-focused.
- Follow the [implementation and test rules](AGENTS.md). If two implementations must coexist, identify the supported caller for each in the PR and name the condition for retiring any temporary path.
- Do not commit secrets, device tokens, APNS `.p8` files, Firebase service-account JSON, `.env` files, database dumps, or production payloads.
- Do not include real user data in issues, pull requests, tests, fixtures, screenshots, or logs.
- Prefer explicit docs when behavior is intentionally limited. For example, the current runtime is Postgres-backed and single-node, with in-process worker queues.
- Update [README.md](README.md) examples whenever a public workflow changes, including CLI usage and setup.
- Open security reports privately. See [SECURITY.md](SECURITY.md).

## Local Setup

Requirements:

- Go 1.24+
- Postgres
- Node.js 22 and npm for OpenAPI validation
- Docker Desktop or a compatible Docker runtime if you want to test containers

Clone the repo and copy the example environment:

```bash
git clone https://github.com/mithileshchellappan/pushboy.git
cd pushboy
cp .env.example .env
```

Set `DATABASE_URL` to a local Postgres database. Provider credentials are optional for API and worker smoke tests, but real APNS/FCM sends require valid credentials mounted outside git.

Run the app locally:

```bash
go run ./cmd/pushboy
```

Check the server:

```bash
curl http://localhost:8080/v1/ping
```

## Docker Setup

Run Pushboy with Postgres through Compose:

```bash
docker compose up --build
```

Check the server:

```bash
curl http://localhost:8080/v1/ping
```

Stop and remove the local Compose stack:

```bash
docker compose down -v
```

## Verification

Set `PUSHBOY_TEST_DATABASE_URL` to a disposable PostgreSQL database whose role can create schemas. `make test` migrates that database and runs the normal and race suites. It requires the named integration tests to pass. Install `jq`, `make`, and [golangci-lint v2.11.4](https://github.com/golangci/golangci-lint/releases/tag/v2.11.4). The deadcode tool uses Go 1.26.11. The server builds with the version in `go.mod`.

```bash
make lint deadcode test
npx --yes @redocly/cli@2.30.6 lint docs/openapi.yaml
git diff --check
```

Run `make hooks` once in a clone to use the tracked pre-commit hook. It runs the same three Make targets and requires the disposable database. This sets the clone's `core.hooksPath` to `.githooks`.

Add or update focused automated tests for changed behavior. For a reported bug, include a regression test that fails before the fix. Build the Docker image or run a Compose smoke test when deployment files change.

For the user send flow, set `PUSHBOY_SMOKE_KEY` and `PUSHBOY_SMOKE_OTHER_KEY` to backend keys from two different disposable tenants. Run `bash scripts/smoke-user-send.sh http://127.0.0.1:8080/v1`. It retries anonymous user creation, sends to the returned UID, and checks job completion, receipts, and tenant isolation. CI runs the same script against the built container.

For the CI container setup, use Docker Compose 2.24.4 or later with `compose.yaml` and `compose.ci.yaml`. The API is exposed at `http://127.0.0.1:18080`.

## API Changes

If you change request or response behavior:

- Update [docs/openapi.yaml](docs/openapi.yaml).
- Keep current wire behavior explicit, even when it is imperfect.
- Call out compatibility breaks in the pull request.

## Database Changes

Database changes must include migrations under `db/migrations/postgres`.

Migration expectations:

- Use sequential migration numbers.
- Include both `.up.sql` and `.down.sql` files unless a rollback is not possible.
- Keep migrations readable by the non-root Docker user.
- Test migrations through `docker compose up --build` from a clean volume.

## Pull Request Workflow

1. Open a PR for the implementation and link its issue or describe the agreed plan. Have an independent reviewer compare the diff against the PR’s base branch and check it against the agreed scope. Fix any deviations and summarize the scope check in the PR.
2. Get a completed Codex code review on GitHub for the current PR head. Use an existing completed review for that commit or comment `@codex review` and wait for the review. Address actionable findings.
3. Exercise the changed behavior with dummy data. For API changes, start Pushboy against disposable PostgreSQL, call the affected routes over HTTP and pass returned IDs into subsequent calls where the workflow uses them. Check tenant isolation where relevant and rehearse changed migrations against a populated disposable database. For docs-only PRs, check the changed instructions and links. Record the tested commit SHA, what you ran, and the result in the PR.
4. Read the diff line by line and remove redundancy, unnecessary helpers, and unnecessary comments. If cleanup or a later push changes behavior covered by the live check, rerun the affected paths and update the result and tested SHA.
5. If the PR head changed after the last Codex review, get a completed GitHub Codex review for the latest commit. Address any findings that require changes, re-test affected paths, and repeat the review on the new head. Record the final review link and commit SHA in the PR.
6. Before merging, confirm that the recorded verification still covers the reviewed head, resolve actionable review findings, and wait for every job in [CI](.github/workflows/ci.yml) to pass on that commit (Lint, Deadcode, Go and PostgreSQL, OpenAPI, and Docker and Compose). When merging with `gh pr merge`, pass `--match-head-commit <reviewed-sha>` so a new push cannot replace the reviewed head.

## Good First Contributions

Useful starter areas:

- Tests for config parsing, Live Activity option parsing, scheduled date validation, and pipeline close behavior.
- `SECURITY.md` follow-up once GitHub private vulnerability reporting is enabled.
- API response DTOs with stable JSON casing.
- Better readiness checks.
- Metrics for queue depth, provider errors, and dispatch latency.
