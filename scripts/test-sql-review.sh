#!/usr/bin/env bash
set -euo pipefail

repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
go build -o "$repo/check" ./scripts/sqlreview
cd "$repo"
unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_COMMON_DIR
git init -qb fixture
git config user.name "Review test"
git config user.email "review@example.invalid"
git config core.hooksPath /dev/null
git config commit.gpgSign false

scope=$(printf '%s\n' '## Scope' \
  '- Independent review: Reviewer checked the agreed scope' \
  '- Callers: Traced main through the worker and checked alternate paths' \
  '- Failure and concurrency: Covered cancellation and overlapping claims' \
  '## Verification' '- Bug fix: no')

check_pr() {
  ./check "${1:-HEAD^}" HEAD <<< "$scope
$(cat)"
}

reject() {
  local output
  if output=$(check_pr <<< "$1" 2>&1); then
    echo "Expected SQL review failure for $1"
    exit 1
  fi
  grep -Fq -- "- $2:" <<< "$output" || { echo "$output"; exit 1; }
}

cat > query.go <<'GO'
package sample
const query = `select id,
  name
from users
where active
  and account = $1`
GO
git add query.go
git commit -qm base
printf '\nfunc wait() { select {} }\n' >> query.go
cat >> query.go <<'GO'
const guidance = "Select the server where one of the workers can join the pool"
const summary = `Join the queue where one slot remains`
GO
mkdir -p .github/workflows
cat > .github/workflows/report.yml <<'YAML'
run: jq -r 'select(.metric) | select(length > 0) | .metric' results
YAML
git add .github/workflows/report.yml
git commit -qam unrelated
check_pr </dev/null

printf 'echo "Select a worker to join the pool where one slot remains"\n' > helper.sh
git add helper.sh
git commit -qm prose
check_pr </dev/null

sed 's/^  name/  email/' query.go > updated
mv updated query.go
git commit -qam projection
base=$(git rev-parse HEAD^)
head=$(git rev-parse HEAD)
evidence="## SQL performance
- Why: Bound the pending job scan
- Before: $base, 110 ms, plan: Seq Scan, 5000 rows, 32 buffers
- After: $head, 20 ms, plan: Index Scan, 50 rows, 5 buffers"
reject "${evidence/$head/$base}" After
reject "${evidence/$base/$head}" Before
reject '' Why
reject "~~~md
$evidence
~~~" Why
reject "<!--
$evidence
-->" Why
reject "${evidence/Bound the pending job scan/TBD}" Why
reject "${evidence/110 ms/https:\/\/example.com}" Before
reject "${evidence/20 ms/<measurement>}" After
reject "${evidence/110 ms/1000}" Before
reject "${evidence/32 buffers/missing}" Before
reject "${evidence/50 rows/missing}" After
reject "${evidence/plan: Index Scan/missing}" After
check_pr <<< "$evidence"

sed 's/and account/and owner/' query.go > updated
mv updated query.go
git commit -qam predicate
reject '' Why
printf 'CREATE INDEX users_name ON users(name);\n' > index.sql
git add index.sql
git commit -qm migration
reject '' Why
check_pr <<PR
## SQL performance
- Why: Speed up name lookup
- Before: $(git rev-parse HEAD^), 3 ms, [plan](https://github.com/example/plans)
- After: $(git rev-parse HEAD), 130 ms DDL, lock: Access Exclusive
PR
printf 'const query2 = "DELETE FROM users WHERE expired"\n' >> query.go
git commit -qam quoted
reject '' Why
cat >> query.go <<'GO'
const predicate = `WHERE id = $1`
GO
git commit -qam filter
reject '' Why
printf 'psql -c "SELECT email FROM users JOIN devices d ON d.id=users.id"\n' >> helper.sh
git commit -qam psql
reject '' Why
git branch base
git switch -qc candidate HEAD^
printf 'const answer = 42\n' >> query.go
git commit -qam unrelated
check_pr base </dev/null
if ./check unknown HEAD </dev/null 2>/dev/null; then exit 1; fi

cat > smoke.sh <<'SH'
psql <<'SQL'
SELECT id FROM users
WHERE active
AND is_deleted IS FALSE
SQL
SH
git add smoke.sh
git commit -qm smoke
sed 's/IS FALSE/IS TRUE/' smoke.sh > updated
mv updated smoke.sh
git commit -qam condition
reject '' Why

printf 'package sample\n' > helper.go
git add helper.go
git commit -qm review
valid=$scope
scope=''
reject '' 'Independent review'
scope=${valid/Callers:/Other:}
reject '' Callers
scope=${valid/Failure and concurrency:/Tests:}
reject '' 'Failure and concurrency'
scope=${valid/Bug fix: no/Bug fix: TBD}
reject '' 'Bug fix'
scope=${valid/Bug fix: no/Bug fix: yes}
failure="- Reproduction: $(git rev-parse HEAD^) \`go test ./...\` failed with unexpected duplicate submission"
reject '' Reproduction
reject "${failure/$(git rev-parse HEAD^)/$(git rev-parse HEAD)}" Reproduction
reject "${failure/failed with*/failed}" Reproduction
reject "${failure/go test .\/.../<command>}" Reproduction
reject "${failure/unexpected duplicate submission/<observed failure>}" Reproduction
reject "<!-- $failure -->" Reproduction
reject "~~~
$failure
~~~" Reproduction
check_pr <<< "$failure"
scope=$valid
echo 'Extra notes' > notes.md
git add notes.md
git commit -qm notes
reject '' Markdown
reject "## Scope
- Markdown: Document a different file" Markdown
check_pr <<< "## Scope
- Markdown: notes.md records a required separate legal notice"

printf '%s\n' '#!/bin/sh' '# https://example.com/guide' 'echo "# quoted text"' > helper.sh
git commit -qam references
check_pr </dev/null
mkdir -p docs
echo 'description: Lists receipts in order by creation time, returning the newest first.' > docs/openapi.yaml
printf '%s\n' 'cat <<SUMMARY' 'Text' 'SUMMARY' 'printf "text' 'more"' >> helper.sh
printf '%s\n' "name: Don't publish" 'run: |' "  cat <<-'EOF'" '  Text' '  EOF' > .github/workflows/report.yml
git add docs/openapi.yaml
git commit -qam literals
check_pr </dev/null
sed 's/^Text$/## Results/;s/^more"/# output"/' helper.sh > updated
mv updated helper.sh
sed 's/  Text/  ## Summary/' .github/workflows/report.yml > updated
mv updated .github/workflows/report.yml
git commit -qam headings
check_pr </dev/null
printf '  # shellcheck disable=SC2086\n' >> .github/workflows/report.yml
git commit -qam suppression
if output=$(check_pr </dev/null 2>&1); then exit 1; fi
grep -q 'code comment' <<< "$output"
printf '%s\n' 'run: psql -c "SELECT id FROM users"' > .github/workflows/report.yml
git commit -qam query
reject '' Why
printf '%s\n' "n=\$((1 << shift))" '# hidden by an arithmetic shift' 'shift' >> helper.sh
git commit -qam arithmetic
if output=$(check_pr </dev/null 2>&1); then echo "Missed a comment following an arithmetic shift"; exit 1; fi
grep -q 'code comment' <<< "$output"
printf '%s\n' "echo 'cat <<SUMMARY'" >> helper.sh
git commit -qam quoted
check_pr </dev/null
for bad in '# new comment' 'echo running # inline' '# shellcheck disable=SC2086' '# https://example.com/guide more'; do
  echo "$bad" >> helper.sh
  git commit -qam comment
  if output=$(check_pr </dev/null 2>&1); then exit 1; fi
  grep -q 'code comment' <<< "$output"
done
for bad in 'SELECT 1; -- inline' '/* disabled */'; do
  echo "$bad" >> index.sql
  git commit -qam comment
  if output=$(check_pr </dev/null 2>&1); then exit 1; fi
  grep -q 'code comment' <<< "$output"
done
