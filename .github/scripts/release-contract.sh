#!/usr/bin/env bash
set -euo pipefail
main=$1
prerelease=$2
case "$prerelease" in
  false) git merge-base --is-ancestor HEAD "$main" ;;
  true) ;;
  *) exit 2 ;;
esac
# Compare actual tracked content, not merely ancestry.
git diff --exit-code "$main" HEAD -- \
  .github/workflows/ci.yml .github/workflows/release.yml \
  .github/workflows/docker-publish.yml .github/workflows/beta-release-validation.yml \
  .github/actions .github/scripts docker/smoke-test.sh
