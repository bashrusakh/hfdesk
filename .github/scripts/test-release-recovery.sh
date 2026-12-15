#!/usr/bin/env bash
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/assets"
printf payload > "$tmp/assets/file"
hash=$(sha256sum "$tmp/assets/file" | cut -d " " -f 1)
jq -n --arg hash "sha256:$hash" '{assets:[{name:"file",digest:$hash}]}' > "$tmp/release.json"
bash "$scripts/release-assets.sh" "$tmp/assets" "$tmp/release.json"
printf altered > "$tmp/assets/file"
if bash "$scripts/release-assets.sh" "$tmp/assets" "$tmp/release.json"; then exit 1; fi
printf '{"manifests":[{"digest":"sha256:a"},{"digest":"sha256:b"}]}\n' > "$tmp/expected.json"
printf '{"manifests":[{"digest":"sha256:b"},{"digest":"sha256:a"}]}\n' > "$tmp/actual.json"
bash "$scripts/release-manifest.sh" "$tmp/expected.json" "$tmp/actual.json"
printf '{"manifests":[{"digest":"sha256:c"}]}\n' > "$tmp/actual.json"
if bash "$scripts/release-manifest.sh" "$tmp/expected.json" "$tmp/actual.json" 2>/dev/null; then exit 1; fi
git init -q "$tmp/repo"
cd "$tmp/repo"
git config user.email test@example.invalid
git config user.name test
mkdir -p .github/workflows
printf original > .github/workflows/release.yml
git add . && git commit -qm base
git branch main-contract
git checkout -qb beta
printf app > app.go
git add . && git commit -qm app
bash "$scripts/release-contract.sh" main-contract true
if bash "$scripts/release-contract.sh" main-contract false; then exit 1; fi
printf reverted > .github/workflows/release.yml
git add . && git commit -qm revert
if bash "$scripts/release-contract.sh" main-contract true >/dev/null; then exit 1; fi
echo "release recovery checks passed"
