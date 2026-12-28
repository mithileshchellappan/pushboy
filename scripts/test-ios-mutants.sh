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
(cd "$work/sdk" && muter run --skip-coverage --skip-update-check --format json --output "$work/report.json")
jq -er '
  [ .fileReports[] | .fileName as $file | .appliedOperators[] |
    { outcome: .testSuiteOutcome, change: "\($file):\(.mutationPoint.position.line) \(.mutationSnapshot.description)" }
  ] as $mutants |
  [ $mutants[] | select(.outcome | IN("failed", "runtimeError", "timeout", "buildError") | not) | "\(.change) (\(.outcome))" ] as $missed |
  [ $mutants[] | select(.outcome == "timeout") ] as $stopped |
  [ $mutants[] | select(.outcome == "buildError") | "No result: \(.change)" ] as $unknown |
  "\($mutants | length) mutants, \($stopped | length) stopped after 30 seconds", $unknown[],
  if $mutants == [] then error("Muter found nothing to change")
  elif $missed != [] then $missed[], error("\($missed | length) mutants pass the tests")
  elif ($stopped | length) * 4 > ($mutants | length) then error("Too many were stopped to trust the result")
  elif ($unknown | length) > 3 then error("Too many have no result")
  else "Every mutant with a result fails the tests." end
' "$work/report.json"
