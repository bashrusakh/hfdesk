#!/usr/bin/env bash
set -euo pipefail
script=.github/scripts/go-docker-cache.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
id=$(printf 'a%.0s' {1..64})
deps=$(printf 'b%.0s' {1..64})
other_id=$(printf 'c%.0s' {1..64})
other_deps=$(printf 'd%.0s' {1..64})
key() { bash "$script" key amd64 "$1" "$2" 42 1 "$3"; }
get() { sed -n "s/^$1=//p"; }
actual=$(key "$id" "$deps" Dockerfile)
prefix=$(printf '%s\n' "$actual" | get prefix)
toolchain=$(printf '%s\n' "$actual" | get toolchain-prefix)
new_key=$(printf '%s\n' "$actual" | get key)
sed 's/^FROM alpine:/FROM alpine-other:/; s|^FROM amneziavpn/|FROM other/|' Dockerfile > "$tmp/docker"
runtime_key=$(key "$id" "$deps" "$tmp/docker")
test "$runtime_key" = "$actual"
sed 's/^FROM golang:/FROM golang:cache-test-/' Dockerfile > "$tmp/docker"
changed_image_key=$(key "$id" "$deps" "$tmp/docker")
test "$changed_image_key" != "$actual"
changed_identity_key=$(key "$other_id" "$deps" Dockerfile)
test "$changed_identity_key" != "$actual"
fallback=$(key "$id" "$other_deps" Dockerfile)
test "$(printf '%s\n' "$fallback" | get toolchain-prefix)" = "$toolchain"
test "$(printf '%s\n' "$fallback" | get prefix)" != "$prefix"
old_prefix=$(printf '%s\n' "$fallback" | get prefix)
root="$tmp/cache"
mkdir -p "$root/go-mod/cache/download" "$root/go-build/$id"
plan() { bash "$script" plan "$root" "$id" "$prefix" "$toolchain" "$new_key" "$1"; }
expect_plan() {
  local result
  result=$(plan "$1")
  test "$(printf '%s\n' "$result" | get inject)" = "$2"
  test "$(printf '%s\n' "$result" | get needs-save)" = "$3"
  test "$(printf '%s\n' "$result" | get seed)" = "$4"
}
expect_plan "" false true "$new_key"
printf '%s\n' "$prefix" > "$root/identity"
expect_plan "$prefix-1-1" false true "$new_key"
printf 'module' > "$root/go-mod/cache/download/mod.zip"
printf 'action' > "$root/go-build/$id/cache-a"
expect_plan "$prefix-1-1" false true "$new_key"
printf 'data' > "$root/go-build/$id/cache-d"
expect_plan "$prefix-1-1" true false "$prefix-1-1"
printf '%s\n' "$old_prefix" > "$root/identity"
expect_plan "$old_prefix-1-1" true true "$new_key"
expect_plan "$prefix-1-1" false true "$new_key"
printf '%s\n' "wrong" > "$root/identity"
expect_plan "wrong-1-1" false true "$new_key"
# Exercise the exact archive import used by the save action with read-only
# module directories, as produced by Go, and reject incomplete exports.
mkdir -p "$root/go-mod/example.org/mod@v1.0.0"
printf 'module example.org/mod\n' > "$root/go-mod/example.org/mod@v1.0.0/go.mod"
chmod 0444 "$root/go-mod/example.org/mod@v1.0.0/go.mod"
chmod 0555 "$root/go-mod/example.org/mod@v1.0.0"
tar -cf "$tmp/cache.tar" -C "$root" go-mod go-build
chmod u+w "$root/go-mod/example.org/mod@v1.0.0"
bash "$script" unpack "$tmp/cache.tar" "$tmp/unpacked" "$id"
cmp "$root/go-mod/example.org/mod@v1.0.0/go.mod" "$tmp/unpacked/go-mod/example.org/mod@v1.0.0/go.mod"
test -w "$tmp/unpacked/go-mod/example.org/mod@v1.0.0"
test -w "$tmp/unpacked/go-mod/example.org/mod@v1.0.0/go.mod"
test "$(stat -c %u "$tmp/unpacked/go-mod/example.org/mod@v1.0.0/go.mod")" = "$(id -u)"
# A truncated tar must fail even if some entries could be unpacked.
head -c 700 "$tmp/cache.tar" > "$tmp/truncated.tar"
if bash "$script" unpack "$tmp/truncated.tar" "$tmp/broken" "$id" 2>/dev/null; then
  echo "Accepted a truncated archive" >&2
  exit 1
fi
tar -cf "$tmp/empty-compiler.tar" -C "$root" go-mod
if bash "$script" unpack "$tmp/empty-compiler.tar" "$tmp/incomplete" "$id"; then
  echo "Accepted an archive missing the compiler cache" >&2
  exit 1
fi
echo "Go Docker cache policy tests passed"
