#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
export LC_ALL=C

temp_dir=$(mktemp -d)
trap 'rm -rf "$temp_dir"' EXIT

baseline=scripts/deadcode.baseline
if [ -n "${DEADCODE_BASE:-}" ]; then
    base=$(git rev-parse --verify "${DEADCODE_BASE}^{commit}")
    base_baseline=$(git ls-tree --name-only "$base" -- "$baseline")
    if [ -n "$base_baseline" ]; then
        git show "$base:$baseline" > "$temp_dir/base"
        sort -u "$temp_dir/base" > "$temp_dir/base-sorted"
        sort -u "$baseline" > "$temp_dir/baseline-sorted"
        comm -13 "$temp_dir/base-sorted" "$temp_dir/baseline-sorted" > "$temp_dir/additions"
        if [ -s "$temp_dir/additions" ]; then
            echo "The dead-code baseline cannot grow:" >&2
            cat "$temp_dir/additions" >&2
            exit 1
        fi
    fi
fi

if ! GOTOOLCHAIN=go1.26.11 go run golang.org/x/tools/cmd/deadcode@v0.53.0 ./... > "$temp_dir/raw"; then
    echo "deadcode analysis failed" >&2
    exit 1
fi

sed -E 's/:([0-9]+):([0-9]+): unreachable func: /: unreachable func: /' "$temp_dir/raw" > "$temp_dir/normalized"
sort -u "$temp_dir/normalized" > "$temp_dir/findings"
if ! diff -u "$baseline" "$temp_dir/findings"; then
    echo "Dead-code findings changed. Remove unreachable code and prune resolved baseline entries." >&2
    exit 1
fi
