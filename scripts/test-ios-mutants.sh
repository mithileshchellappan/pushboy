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

export PUSHBOY_HISTORIES=100 NSUnbufferedIO=YES
(cd "$work/sdk" && muter run --skip-coverage --skip-update-check --format json --output "$work/report.json")
failed=$(grep -al 'recorded an issue' "$work"/sdk_mutated/*.log || true)
jq -er --arg failed "$failed" '
  ($failed | split("\n") | map(split("/") | last)) as $failed |
  [ .fileReports[] | .fileName as $file | .appliedOperators[] | .mutationPoint.position as $at |
    "\($file)_\(.mutationPoint.mutationOperatorId)_\($at.utf8Offset)_\($at.line)_\($at.column).log" as $log |
    { outcome: (if .testSuiteOutcome == "buildError" and ($log | IN($failed[])) then "failed" else .testSuiteOutcome end),
      change: "\($file):\($at.line) \(.mutationSnapshot.description)" }
  ] as $mutants |
  [ $mutants[] | select(.outcome | IN("failed", "runtimeError", "timeout") | not) | "\(.change) (\(.outcome))" ] as $missed |
  [ $mutants[] | select(.outcome == "timeout") ] as $stopped |
  "\($mutants | length) mutants, \($stopped | length) stopped after 30 seconds",
  if $mutants == [] then error("Muter found nothing to change")
  elif $missed != [] then $missed[], error("\($missed | length) mutants pass the tests")
  elif ($stopped | length) * 4 > ($mutants | length) then error("Too many were stopped to trust the result")
  else "Every mutant fails the tests." end
' "$work/report.json"
