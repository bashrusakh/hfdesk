#!/usr/bin/env bash
# Cache policy; also used by CI tests.
set -euo pipefail

populated() {
  local root=$1 identity=$2
  [[ -d "$root/go-mod/cache/download" && -d "$root/go-build/$identity" ]] &&
    [[ -n "$(find "$root/go-mod/cache/download" -type f -name '*.zip' -size +0c -print -quit)" ]] &&
    [[ -n "$(find "$root/go-build/$identity" -type f -name '*-a' -size +0c -print -quit)" ]] &&
    [[ -n "$(find "$root/go-build/$identity" -type f -name '*-d' -size +0c -print -quit)" ]]
}

# BuildKit's tar exporter streams the filesystem; GNU tar restores directory
# permissions after extracting children. Normalize ownership and write access
# for the runner before actions/cache saves the files or cache-dance reads them.
unpack() {
  local archive=$1 dest=$2 identity=$3
  mkdir "$dest"
  tar --extract --file "$archive" --directory "$dest" \
    --no-same-owner --no-same-permissions --delay-directory-restore
  chmod -R u+rwX "$dest"
  populated "$dest" "$identity"
}

case "$1" in
  key)
    platform=$2 identity=$3 deps=$4 run_id=$5 attempt=$6 dockerfile=$7
    [[ "$platform" =~ ^(amd64|arm64)$ && "$identity" =~ ^[0-9a-f]{64}$ && "$deps" =~ ^[0-9a-f]{64}$ ]]
    [[ "$run_id" =~ ^[0-9]+$ && "$attempt" =~ ^[0-9]+$ ]]
    go_stage=$(sed -n '/^FROM golang:/,/^FROM scratch AS go-cache-export/p' "$dockerfile")
    [[ "$go_stage" == *" AS go-toolchain"* && "$go_stage" == *" AS go-builder"* ]]
    stage_hash=$(printf '%s\n' "$go_stage" | sha256sum | cut -d ' ' -f 1)
    toolchain_prefix="docker-go-v2-$platform-$stage_hash-$identity"
    prefix="$toolchain_prefix-$deps"
    printf 'toolchain=%s\ntoolchain-prefix=%s\nprefix=%s\nkey=%s\n' \
      "$identity" "$toolchain_prefix" "$prefix" "$prefix-$run_id-$attempt"
    ;;
  populated)
    populated "$2" "$3"
    ;;
  unpack)
    unpack "$2" "$3" "$4"
    ;;
  plan)
    root=$2 identity=$3 prefix=$4 toolchain_prefix=$5 new_key=$6 matched_key=$7
    inject=false needs_save=true seed=$new_key
    if [[ -s "$root/identity" ]] && populated "$root" "$identity"; then
      marker=$(cat "$root/identity")
      if [[ "$marker" == "$toolchain_prefix-"* && "$matched_key" == "$marker-"* ]]; then
        inject=true
        if [[ "$marker" == "$prefix" ]]; then
          needs_save=false
          seed=$matched_key
        fi
      fi
    fi
    printf 'inject=%s\nneeds-save=%s\nseed=%s\n' "$inject" "$needs_save" "$seed"
    ;;
  *) exit 2 ;;
esac
