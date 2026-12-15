#!/usr/bin/env bash
set -euo pipefail
script=.github/scripts/go-ci-cache.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mod=$tmp/mod
build=$tmp/build
marker=$tmp/manifest
prefix=go-ci-v1-toolchain-deps
plan() { bash "$script" plan "$mod" "$build" "$marker" "$prefix" "$1"; }
get() { sed -n "s/^$1=//p"; }
finalize() { bash "$script" finalize "$mod" "$build" "$marker" "$1" "$2" "${3:-false}" | get save; }
# Negative fixtures must verify the diagnostic without emitting Actions annotations.
assert_incomplete() {
  test "$(finalize true "$1" 2>"$tmp/expected-warning")" = false
  test "$(cat "$tmp/expected-warning")" = '::warning::Go CI cache is incomplete after successful checks; not saving'
}
test "$(plan '' | get needs-save)" = true
mkdir -p "$mod/cache/download/example" "$build"
printf 'zip' > "$mod/cache/download/example/a.zip"
printf 'action' > "$build/a-a"
assert_incomplete missing
test ! -e "$marker"
printf 'data' > "$build/a-d"
test "$(finalize true missing)" = true
test "$(plan "$prefix-1-1" | get needs-save)" = false
test "$(plan "go-ci-v1-toolchain-other-1-1" | get needs-save)" = true
warm=$(plan "$prefix-1-1")
before=$(printf '%s\n' "$warm" | get modules)
test "$(finalize false "$before")" = false
printf 'new compiler result' > "$build/b-d"
test "$(finalize false "$before" true)" = false
touch -d '2 days ago' "$marker"
test "$(finalize false "$before" false)" = false
test "$(finalize false "$before" true)" = true
touch -d '2 days ago' "$marker"
test "$(finalize false "$before" true)" = false
printf 'zip' > "$mod/cache/download/example/b.zip"
test "$(finalize false "$before")" = true
test "$(plan "$prefix-2-1" | get needs-save)" = false
# A partial cache must be repaired even if the primary dependency identity matches.
rm "$build/a-d" "$build/b-d"
test "$(plan "$prefix-2-1" | get needs-save)" = true
assert_incomplete "$before"
printf 'data' > "$build/a-d"
test "$(finalize true "$before")" = true
rm "$mod/cache/download/example/b.zip"
test "$(plan "$prefix-3-1" | get needs-save)" = true
printf 'Go CI cache policy tests passed\n'
