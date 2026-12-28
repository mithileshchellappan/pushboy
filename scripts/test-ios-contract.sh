#!/usr/bin/env bash
set -euo pipefail

: "${PUSHBOY_TEST_DATABASE_URL:?set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database}"
PUSHBOY_RECORDINGS=$(mktemp -d)
export PUSHBOY_RECORDINGS
trap 'rm -rf "$PUSHBOY_RECORDINGS"' EXIT
(cd sdk/ios && swift test --filter randomHistories)
go test -count=1 -run '^TestIOSInstallationContract$' ./internal/server
