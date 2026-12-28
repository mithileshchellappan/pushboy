#!/usr/bin/env bash
set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/sdk"
cp -R sdk/ios/Package.swift sdk/ios/Sources sdk/ios/Tests "$work/sdk"
cat > "$work/sdk/muter.conf.yml" <<YAML
executable: /usr/bin/swift
arguments: [test, --no-parallel, --skip, everyOrderOfEvents]
mutationTestTimeout: 30
mutationTestWorkers: $(($(sysctl -n hw.ncpu) / 4))
YAML

export PUSHBOY_HISTORIES=100
(cd "$work/sdk" && muter run --skip-update-check --format json --output "$work/report.json")
jq -er '
  [ .fileReports[] | .fileName as $file | .appliedOperators[] |
    { outcome: .testSuiteOutcome, change: "\($file):\(.mutationPoint.position.line) \(.mutationSnapshot.description)" }
  ] as $mutants |
  [ $mutants[] | select(.outcome | IN("failed", "runtimeError", "timeout") | not) | "\(.change) (\(.outcome))" ] as $missed |
  "\($mutants | length) mutants, \([ $mutants[] | select(.outcome == "timeout") ] | length) stopped after 30 seconds",
  if $missed == [] then "Every mutant fails the tests."
  else $missed[], error("\($missed | length) mutants pass the tests") end
' "$work/report.json"
