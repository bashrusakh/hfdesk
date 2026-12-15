#!/usr/bin/env bash
set -euo pipefail
# stdin: published stable release tags; stdout: exact Docker tag and eligible moving aliases.
tag=${1:?tag required}
source "$(dirname "${BASH_SOURCE[0]}")/release-version.sh"
release_version "$tag" >/dev/null
version=${tag#v}
printf '%s\n' "$version"
if [[ "$version" == *-beta.* ]]; then exit 0; fi
major=${version%%.*}
minor=${version%.*}
# Include the candidate even if absent from the caller's snapshot.
stable=$( { printf '%s\n' "$tag"; cat; } | grep -E '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' | sed 's/^v//' | sort -Vu )
[[ "$(printf '%s\n' "$stable" | awk -F. -v major="$major" -v minor="$minor" '$1"."$2 == minor {v=$0} END {print v}')" != "$version" ]] || printf '%s\n' "$minor"
[[ "$(printf '%s\n' "$stable" | awk -F. -v major="$major" '$1 == major {v=$0} END {print v}')" != "$version" ]] || printf '%s\n' "$major"
[[ "$(printf '%s\n' "$stable" | tail -n 1)" != "$version" ]] || printf '%s\n' latest
