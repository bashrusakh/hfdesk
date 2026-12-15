#!/usr/bin/env bash
set -euo pipefail
dir=$1
metadata=$2
expected=$(mktemp)
trap 'rm -f "$expected"' EXIT
for file in "$dir"/*; do
  test -f "$file"
  hash=$(sha256sum "$file" | cut -d " " -f 1)
  jq -cn --arg name "$(basename "$file")" --arg digest "sha256:$hash" '{$name,$digest}' >> "$expected"
done
jq -e --slurpfile expected "$expected" '([.assets[] | {name,digest}] | sort_by(.name)) == ($expected | sort_by(.name))' "$metadata" >/dev/null
