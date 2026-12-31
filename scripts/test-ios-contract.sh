#!/usr/bin/env bash
set -euo pipefail

: "${PUSHBOY_TEST_DATABASE_URL:?set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database}"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export PUSHBOY_RECORDINGS="$work/recordings"
mkdir "$PUSHBOY_RECORDINGS"
(cd sdk/ios && swift test --filter randomHistories)
if ! go test -v -count=1 -run '^TestIOSInstallationContract$' ./internal/server > "$work/log"; then
  grep -vE '^=== |^[0-9/]+ [0-9:]+ |--- PASS' "$work/log"
  exit 1
fi
printf 'Histories with the same answers from the server: '
grep -c -- '--- PASS: TestIOSInstallationContract/seed_' "$work/log"
