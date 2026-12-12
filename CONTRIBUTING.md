# Contributing

Follow the [implementation and test rules](AGENTS.md). If two implementations must coexist, identify the supported caller for each in the PR and name the condition for retiring any temporary path. Keep production credentials and user data out of source, tests, and reports. Report vulnerabilities through [the private disclosure process](SECURITY.md#reporting-a-vulnerability).

## Local Setup

Follow the [local Go](docs/setup.md#option-2-local-go-process) or [Docker Compose](docs/setup.md#option-1-docker-compose) instructions. Use Node.js 22 and npm for OpenAPI validation.

## Verification

Set `PUSHBOY_TEST_DATABASE_URL` to a disposable PostgreSQL database whose role can create schemas. `make test` migrates that database and runs the normal and race suites. It requires the named integration tests to pass. Install `jq`, `make`, and [golangci-lint v2.11.4](https://github.com/golangci/golangci-lint/releases/tag/v2.11.4). The deadcode tool uses Go 1.26.11. The server builds with the version in `go.mod`.

```bash
make lint deadcode test
npx --yes @redocly/cli@2.30.6 lint docs/openapi.yaml
git diff --check
```

Run `make hooks` once in a clone to use the tracked pre-commit hook. It runs the same three Make targets and requires the disposable database. This sets the clone's `core.hooksPath` to `.githooks`.

Add or update focused automated tests for changed behavior. For a reported bug, include a regression test that fails before the fix. Build the Docker image or run a Compose smoke test when deployment files change.

For the user send flow, set `PUSHBOY_SMOKE_KEY` and `PUSHBOY_SMOKE_OTHER_KEY` to backend keys from two different disposable tenants. Run `bash scripts/smoke-user-send.sh http://127.0.0.1:8080/v1`. It verifies tenant isolation, user creation retries, installation identify/logout, topic membership, and retained notification history. CI runs the same script against the built container.

For the CI container setup, use Docker Compose 2.24.4 or later with `compose.yaml` and `compose.ci.yaml`. The API is exposed at `http://127.0.0.1:18080`.

## API Changes

Update [OpenAPI](docs/openapi.yaml) and the affected usage examples when request or response behavior changes. Call out compatibility breaks in the pull request.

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

## Push delivery performance

For changes to normal push dispatch, scheduling or its database queries, compare the exact base and proposed commit on one idle Docker host. Use trusted revisions. The runner builds both from Git archives. Uncommitted server edits are excluded. Install Go, Git, Docker, Bash, OpenSSL and jq. Allow four CPUs and 3 GiB during setup and enough Docker space for two databases and WAL.

```sh
bash scripts/perf/run.sh origin/main HEAD
CPUSET=0 SCENARIO=solo bash scripts/perf/run.sh origin/main HEAD
SCENARIO=full ROUNDS=1 bash scripts/perf/run.sh origin/main HEAD
```

The [manual workflow](.github/workflows/performance.yml) uses the selected branch as the candidate. Use the actual parent branch for stacked changes. Run long comparisons locally if they exceed the runner time limit.

- Both binaries run their migrations against fresh copies of the same PostgreSQL 16 fixture. The three tenants have 1,000,000, 5,000 and 100 users with one active token each. Pushboy and PostgreSQL share one CPU and 1 GiB by default. Override with `CPUS` and `MEMORY`. A CPU quota can span several cores and cause throttling. Set `CPUSET` to an available Docker CPU such as `0` to pin both revisions to one logical CPU. Record affinity alongside the quota. The external traffic driver and local HTTP/2 provider share only the isolated network. No production credentials or network ports are needed.
- The default mixed run schedules twelve 500-recipient jobs across two tenants for the same instant. Solo starts one immediate 5,000-recipient job. Full starts one immediate million-recipient job. Use full to qualify changes to large audience creation or claim a million-recipient send.
- Each run adds a late 100-recipient job and starts 120 device, token and subscription flows at 20 per second after the first provider acceptance. It publishes to the new members, then checks ten retries after HTTP 429 and ten invalidations after HTTP 410. The mock delays each response by 15 ms. These timings measure provider acceptance and recorded outcomes. Device delivery needs separate verification.
- Every run must reconcile the HTTP job status, receipts and mock recipients. Early, duplicate, missing and cross-tenant sends fail the run. The default alternates run order over three pairs. Completion must follow the final provider outcome. Publish acknowledgment measures the slowest initial job response. Wave measures from due time (or immediate submission) to last acceptance. Drain measures from first to last acceptance. Completed uses the job's recorded completion time. Enrollment covers all five HTTP requests from planned arrival through membership verification.
- The gate subtracts the base timing from the candidate timing within each pair. The separate timing medians are descriptive. A positive median difference blocks the comparison. Slower results in every pair over at least three rounds indicate a consistent slowdown. Other positive medians are inconclusive and require additional pairs. Compare a revision with itself to measure ordinary variation on that host. This calibration cannot qualify a change. Retain all runs and fix reproducible regressions before proposing the change. Record both SHAs, scenario, limits, rounds, results and any failed attempts in the PR. A smoke run or a large fixture alone cannot establish million-recipient throughput.
