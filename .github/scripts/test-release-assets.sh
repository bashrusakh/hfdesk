#!/usr/bin/env bash
set -euo pipefail
script=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-assets.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

mkdir "$tmp/assets"
printf 'rpm payload' > "$tmp/assets/hfdesk-1.3.3~beta.1-1.src.rpm"
digest=$(sha256sum "$tmp/assets/hfdesk-1.3.3~beta.1-1.src.rpm" | cut -d ' ' -f 1)
wrong_digest=$(printf 'different content' | sha256sum | cut -d ' ' -f 1)

# GitHub stores the asset under its normalized name (hfdesk-1.3.3.beta.1-1.src.rpm).
jq -n --arg digest "sha256:$digest" '{assets:[{name:"hfdesk-1.3.3.beta.1-1.src.rpm",digest:$digest}]}' > "$tmp/release.json"
bash "$script" "$tmp/assets" "$tmp/release.json"

# The digest comparison stays exact.
jq -n --arg digest "sha256:$wrong_digest" '{assets:[{name:"hfdesk-1.3.3.beta.1-1.src.rpm",digest:$digest}]}' > "$tmp/release.json"
if bash "$script" "$tmp/assets" "$tmp/release.json"; then
  echo 'wrong digest unexpectedly accepted' >&2
  exit 1
fi

# The name pairing is not dropped: the unnormalized name must not match.
jq -n --arg digest "sha256:$digest" '{assets:[{name:"hfdesk-1.3.3~beta.1-1.src.rpm",digest:$digest}]}' > "$tmp/release.json"
if bash "$script" "$tmp/assets" "$tmp/release.json"; then
  echo 'unnormalized asset name unexpectedly accepted' >&2
  exit 1
fi

# Names that already use only allowed characters are compared unchanged.
mkdir "$tmp/plain"
printf 'plain payload' > "$tmp/plain/hfdesk-1.3.3-1.x86_64.rpm"
digest=$(sha256sum "$tmp/plain/hfdesk-1.3.3-1.x86_64.rpm" | cut -d ' ' -f 1)
jq -n --arg digest "sha256:$digest" '{assets:[{name:"hfdesk-1.3.3-1.x86_64.rpm",digest:$digest}]}' > "$tmp/release.json"
bash "$script" "$tmp/plain" "$tmp/release.json"

echo 'release asset checks passed'
