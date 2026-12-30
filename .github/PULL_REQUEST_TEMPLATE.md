Follow the [pull request workflow](https://github.com/mithileshchellappan/pushboy/blob/main/CONTRIBUTING.md#pull-request-workflow).

## Scope

Link the issue or agreed plan, summarize the change, and record any deviations found and fixed during scope review. Note known limitations and security-sensitive changes.

- Independent review: <reviewer, scope result, deviations and resolutions>
- Callers: <production entry points and checks for duplicate or test-only implementations>
- Failure and concurrency: <affected paths and tests, or explain why they do not apply>
- Markdown: <for each new Markdown path, why an existing owner cannot cover it>

## Verification

- Bug fix: <yes or no>
- Reproduction: <full base SHA> `<command>` failed with <observed failure before the fix>

Give the full tested commit SHA, the commands you ran, and the observed results. For a docs-only change, identify the instructions and links you checked. Omit secrets, device tokens, database URLs, production payloads, and real user data.

## Codex Review

Link the bot’s completed Codex Review Summary comment for the current head and record its SHA.

## SQL performance

For SQL changes, replace the prompts with measured evidence. Otherwise omit this section.

- Why: <query or migration and expected benefit>
- Before: <full base SHA, fixture, plan, rows, buffers and latency in ms>
- After: <full head SHA, same workload, plan, rows, buffers and latency in ms>

## Delivery performance

For normal push changes, include the [live comparison](https://github.com/mithileshchellappan/pushboy/blob/main/CONTRIBUTING.md#push-delivery-performance) with base and candidate SHAs, workload, limits, rounds, delivery counts, timing medians and any regressions investigated.
