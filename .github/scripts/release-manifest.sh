#!/usr/bin/env bash
set -euo pipefail
# Compare the complete descriptor set, including provenance manifests.
normalize() { jq -e -S '.manifests | if type == "array" and length > 0 then sort_by(.digest) else error("invalid index") end' "$1"; }
expected=$(normalize "$1")
actual=$(normalize "$2")
[[ "$expected" == "$actual" ]] || { echo "Published manifest differs from tested descriptors" >&2; exit 1; }
