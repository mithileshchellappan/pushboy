# Working on Pushboy

- Find the file that owns the behavior and trace its production caller before adding a file. Name files for their responsibility within the package. Update or move the existing implementation when replacing it.
- Switch the callers, port assertions that protect live behavior, and delete the superseded layer and its tests in the same PR. Every implementation that remains must have a supported production path, including operator commands and migrations.
- Never add or keep tests solely for unreachable runtime code. Test the entry point that ships. Keep migration, contract, and repository checks that protect shipped behavior.
- Keep code comments to one line for a contract or constraint the code cannot express.
- Finish the change when `make lint`, `make deadcode`, and `make test` pass. Follow the [PR workflow](CONTRIBUTING.md#pull-request-workflow) for review and live verification.
