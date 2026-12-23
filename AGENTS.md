# Working on Pushboy

- Find the file that owns the behavior and trace its production caller before adding a file. Name files for their responsibility within the package. Update or move the existing implementation when replacing it.
- Switch the callers, port assertions that protect live behavior, and delete the superseded layer and its tests in the same PR. Every implementation that remains must have a supported production path, including operator commands and migrations.
- Test shipped behavior through its real entry point. Reproduce a bug before fixing it. Cover the affected failure and concurrency paths. Remove redundant assertions and tests for unreachable code. Keep migration, contract and repository checks that protect shipped behavior.
- Do not add code comments, commented-out code or narration in tests. Express intent through names and structure. Retain only required tool directives or an indispensable source URL. Avoid new Markdown files. Edit the existing owner only when a public contract, setup, operation or contributor rule must change.
- Keep SQL narrow. Select only consumed fields, bound scans and batch work. Justify each join and index. Review every SQL change, including embedded queries and migrations, with the [SQL performance evidence](CONTRIBUTING.md#sql-performance-review) in the PR.
- Run `make check` with disposable PostgreSQL. It must pass lint, deadcode, build, tests and race tests. Fix failures and rerun before claiming completion. Do not disable checks, widen suppressions, grow baselines or omit failed measurements.
- Follow the [PR workflow](CONTRIBUTING.md#pull-request-workflow). Block merge on missing verification, unresolved review findings, failing CI or a performance regression. Verify the final reviewed commit.
