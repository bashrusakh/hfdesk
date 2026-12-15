#!/usr/bin/env bash
set -euo pipefail
script="$(dirname "${BASH_SOURCE[0]}")/release-aliases.sh"
tags=$'v1.3.2\nv1.3.10\nv1.4.0-beta.1\nv2.0.0\nnot-a-release'
check() {
  local actual
  actual=$(printf '%s\n' "$tags" | bash "$script" "$1")
  [[ "$actual" == "$2" ]] || { printf 'alias mismatch: %s\n%s\n' "$1" "$actual" >&2; exit 1; }
}
check v1.3.2 '1.3.2'
check v1.3.10 $'1.3.10\n1.3\n1'
check v1.4.0-beta.1 '1.4.0-beta.1'
check v2.0.0 $'2.0.0\n2.0\n2\nlatest'
check v1.5.0 $'1.5.0\n1.5\n1'
tags=$'v1.3.2\nv1.4.0-beta.1'
check v1.4.1 $'1.4.1\n1.4\n1\nlatest'
echo 'release alias checks passed'
