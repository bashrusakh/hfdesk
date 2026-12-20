#!/usr/bin/env bash
set -euo pipefail
dir=$1
metadata=$2
expected=$(mktemp)
trap 'rm -f "$expected"' EXIT
for file in "$dir"/*; do
  test -f "$file"
  hash=$(sha256sum "$file" | cut -d " " -f 1)
  # GitHub rewrites stored asset names: every character outside [A-Za-z0-9._-]
  # becomes ".", so e.g. an RPM "1.3.3~beta.1" is stored as "1.3.3.beta.1".
  name=$(basename "$file" | sed 's/[^A-Za-z0-9._-]/./g')
  jq -cn --arg name "$name" --arg digest "sha256:$hash" '{$name,$digest}' >> "$expected"
done
jq -e --slurpfile expected "$expected" '([.assets[] | {name,digest}] | sort_by(.name)) == ($expected | sort_by(.name))' "$metadata" >/dev/null
