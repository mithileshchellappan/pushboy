# Contributing

Follow the [implementation and test rules](AGENTS.md). If two implementations must coexist, identify the supported caller for each in the PR and name the condition for retiring any temporary path. Keep production credentials and user data out of source, tests, and reports. Report vulnerabilities through [the private disclosure process](SECURITY.md#reporting-a-vulnerability).

## Local Setup

Follow the [local Go](docs/setup.md#option-2-local-go-process) or [Docker Compose](docs/setup.md#option-1-docker-compose) instructions. Use Node.js 22 and npm for OpenAPI validation.

## Verification

Set `PUSHBOY_TEST_DATABASE_URL` to a disposable PostgreSQL database whose role can create schemas. `make test` migrates that database and runs the normal and race suites. It requires the named integration tests to pass. Install `jq`, `make`, ShellCheck and [golangci-lint v2.11.4](https://github.com/golangci/golangci-lint/releases/tag/v2.11.4). The deadcode tool uses Go 1.26.11. The server builds with the version in `go.mod`.

```bash
make check
npx --yes @redocly/cli@2.30.6 lint docs/openapi.yaml
git diff --check
```

Run `make hooks` once in a clone to use the tracked pre-commit hook. It runs `make check`, which requires the disposable database, and `make check-ios` when the commit changes `sdk/ios`. This sets the clone's `core.hooksPath` to `.githooks`.

CI allows new linters and removal of existing exclusions. Other changes to lint policy require an explicit update to the guard in CI. Any dead-code finding fails verification.

Add or update focused automated tests for changed behavior. For a reported bug, include a regression test that fails before the fix. Build the Docker image or run a Compose smoke test when deployment files change.

For the user send flow, set `PUSHBOY_SMOKE_KEY` and `PUSHBOY_SMOKE_OTHER_KEY` to backend keys from two different disposable tenants. Run `bash scripts/smoke-user-send.sh http://127.0.0.1:8080/v1`. It verifies tenant isolation, user creation retries, installation identify/logout, topic membership, and retained notification history. CI runs the same script against the built container.

For the CI container setup, use Docker Compose 2.24.4 or later with `compose.yaml` and `compose.ci.yaml`. The API is exposed at `http://127.0.0.1:18080`.

### iOS SDK Verification

Use a Mac with Xcode 26 or later. `make check-ios` runs the package tests, builds the SDK for iOS 15 devices and checks the names and links in its documentation.

```bash
make check-ios
cd sdk/ios && xcodebuild test -scheme Pushboy -destination 'platform=iOS Simulator,name=iPhone 17'
```

The public methods of `PushboyClient` have documentation comments that Xcode shows to app developers. Update them together with the README.

When you change the SDK's logic, also run the deeper checks:

- `bash scripts/test-ios-mutants.sh` makes about a hundred small changes to a copy of the SDK, such as `==` to `!=` or a removed call, and expects the tests to fail for each one. Add a test for every mutant that survives. It needs `jq` and [Muter 17](https://github.com/muter-mutation-testing/muter/releases/tag/17).
- `PUSHBOY_HOST_CALLS=3 swift test -c release -Xswiftc -enable-testing` in `sdk/ios` tries every order of three calls by the app with lost, late and repeated requests, a restart and changes by another phone. The package tests do the same for two calls.
- `bash scripts/test-ios-contract.sh` records 400 random histories from the mock server of the SDK tests and expects the same answers from the server router. It needs `PUSHBOY_TEST_DATABASE_URL`.

The [SDK workflow](.github/workflows/ios-sdk.yml) runs all of them for every pull request that changes the SDK, and the package tests with Swift 6.0 on Linux. Other pull requests run only the last one. The `iOS SDK` check reports the result. When GitHub has no free Mac, it fails and lists the job as `abandoned`. Rerun the failed jobs then.

The SDK tests and `TestIOSInstallationContract` replay the same [recorded exchanges](sdk/ios/Tests/PushboyTests/Fixtures/exchanges) against the SDK and the server router. Update the recording, the mock server and both sides together. The tests cannot reach the real Keychain, because it only works in an app. After a change to `Keychain.swift`, run an app with the SDK on a simulator, delete it and install it again. It should take over its token.

## API Changes

Update [OpenAPI](docs/openapi.yaml) and the affected usage examples when request or response behavior changes. Call out compatibility breaks in the pull request.

## Database Changes

Database changes must include migrations under `db/migrations/postgres`.

Migration expectations:

- Use sequential migration numbers.
- Include both `.up.sql` and `.down.sql` files unless a rollback is not possible.
- Keep migrations readable by the non-root Docker user.
- Test migrations through `docker compose up --build` from a clean volume.

### SQL Performance Review

Every SQL change needs a reason and before/after evidence in the PR, including embedded queries, indexes and migrations. Use the same representative fixture, parameters and limits on both revisions. Report rows, latency, buffer reads, CPU or locks where relevant, and the query plans. For new operations, compare against the previous user flow. For DDL, measure migration duration, locks and the affected queries. Run `EXPLAIN (ANALYZE, BUFFERS)` on disposable data only. Test fresh and analyzed tables for changes sensitive to planner statistics. The [PR check](.github/workflows/pr-evidence.yml) flags SQL files and recognizable statements. Under `## SQL performance`, fill in the `Why`, `Before` and `After` lines in the PR template. Include the full base commit SHA on the Before line and the full head SHA on the After line. Each measurement needs a time with units and either plan details with rows and buffers, a link to the plan, or DDL lock details. Review dynamic fragments and the quality of the evidence manually.

## Pull Request Workflow

The **SQL performance evidence** job also checks the [PR template](.github/PULL_REQUEST_TEMPLATE.md) on every PR, including documentation changes. Under Scope, record independent review, production callers, duplicate or test-only paths, and failure and concurrency coverage. Explain any inapplicable item. Justify each new Markdown file by path. Under Verification, answer the bug fix question. For a fix, use the template’s reproduction line with the full base SHA, command in backticks and observed failure. Include the passing result for the tested head.

1. Open a PR for the implementation and link its issue or describe the agreed plan. Have an independent reviewer compare the diff against the PR’s base branch and check it against the agreed scope. Fix any deviations and summarize the scope check in the PR.
2. Get a completed Codex code review on GitHub for the current PR head. Use an existing completed review for that commit or comment `@codex review` and wait for the review. Address actionable findings.
3. Exercise the changed behavior with dummy data. For API changes, start Pushboy against disposable PostgreSQL, call the affected routes over HTTP and pass returned IDs into subsequent calls where the workflow uses them. Check tenant isolation where relevant and rehearse changed migrations against a populated disposable database. For docs-only PRs, check the changed instructions and links. Record the tested commit SHA, what you ran, and the result in the PR.
4. Read the diff line by line and remove redundancy, unnecessary helpers, and unnecessary comments. If cleanup or a later push changes behavior covered by the live check, rerun the affected paths and update the result and tested SHA.
5. If the PR head changed after the last Codex review, get a completed GitHub Codex review for the latest commit. Address any findings that require changes, re-test affected paths, and repeat the review on the new head. Record the full tested SHA and results under `## Verification` and link the bot’s completed Codex Review Summary comment. Saving the description reruns the [PR evidence checks](.github/workflows/pr-evidence.yml). The reviewed head check will fail until the current commit has a completed review with no unresolved findings and the summary is linked.
6. Before merging, confirm that the recorded verification still covers the reviewed head, resolve actionable review findings, and wait for every job in [CI](.github/workflows/ci.yml) to pass on that commit and the SQL performance evidence, push delivery latency and [iOS SDK](.github/workflows/ios-sdk.yml) checks to pass. When merging with `gh pr merge`, pass `--match-head-commit <reviewed-sha>` so a new push cannot replace the reviewed head.

## Push delivery performance

[Performance CI](.github/workflows/performance.yml) builds the PR base and head from Git archives. It runs four alternating pairs for each of two arrival patterns so each revision runs first twice per pattern against fresh PostgreSQL 16 clones and an isolated HTTP/2 APNs stub. Run `SCENARIO=pr CPUSET=0 bash scripts/perf/run.sh origin/main HEAD` locally with Docker, Go, Bash, jq and OpenSSL. Use the actual base branch. Only committed changes are measured. The PR job takes no timings when both commits build the same server file and nothing else that the comparison uses has changed: `.env`, `.gitattributes`, `go.mod`, `db`, `scripts/perf` and the workflow. Every difference would be noise.

Each PR trial seeds 20,000, 5,000 and 100 users across three apps. It schedules twelve jobs of 500 with `WORKER_COUNT=10`, registers 120 devices during delivery and verifies retries, invalidations and a lost reply. The mock and public job counts must agree, including a republish to the 90 remaining devices. Receipt-based builds also check the database. Planning and range scanning each allow ten concurrent assignments plus one for a tenant with no active assignment at that stage. In `mixed`, the third app publishes its late job after ten distinct campaigns reach the provider. In `fixed`, it publishes 500 ms after the scheduled due time regardless of provider progress. Each arrival is gated separately. Both builds run timed pairs with `PUSHBOY_PERF=0`. After the pairs, each build that supports diagnostics runs one additional trial per arrival on a fresh clone with `PUSHBOY_PERF=1`. Its delivery checks and diagnostic measurements must succeed. Only the timed pairs enter latency medians. The summary shows actual offsets, throughput and peak RSS for timed trials and reports queue, HTTP, pool and allocation data separately. Older builds show unavailable for unsupported diagnostics. Compare the individual paired changes in the job summary to identify timing variation. First acceptance includes scheduler delay. Drain measures time from first to last acceptance. Correctness failures block the PR.

The PR gate checks for a paired median increase of at least 5 ms and at least 10% of the base median. If any metric reaches both thresholds and is slower in every pair, CI fails without adding trials. Otherwise, a result that reaches both thresholds is `inconclusive`. CI adds four alternating pairs per arrival once on the same runner. The summary retains the initial results and reports all eight pairs together. For each metric, the 10% gate uses the lower of the initial and pooled base medians. Any increase that still reaches both thresholds blocks the PR. Investigate smaller increases reported as `review`. Record both SHAs, workload, limits, results and any regressions.

For a PR-scale noise check, choose `calibration` in the manual performance workflow. It runs the selected base revision on both sides with the workflow branch’s verifier. The equivalent command is `SCENARIO=calibration CPUSET=0 bash scripts/perf/run.sh origin/main origin/main`. Both arrival patterns use at least four pairs and require an even count. Results show variation only. The required PR job needs two distinct commits.

Larger manual comparisons use `SCENARIO=mixed`, `fixed`, `solo` or `full` with a million users in the largest app. Only `full` sends to a million recipients. Manual runs flag every positive median change. Compare a revision to itself for calibration. Provider acceptance does not confirm device delivery.
