#!/usr/bin/env bash
# Independent host Go cache. Only successful Go checks can seed this namespace.
set -euo pipefail

fingerprint() {
  local root=$1
  shift
  if [[ ! -d "$root" ]]; then printf '%s\n' missing; return; fi
  find "$root" -type f -size +0c "$@" -printf '%P:%s\n' | LC_ALL=C sort | sha256sum | cut -d ' ' -f 1
}

modules() { fingerprint "$1/cache/download" -name '*.zip'; }
compiler() { fingerprint "$1" \( -name '*-a' -o -name '*-d' \); }
populated() {
  [[ -d "$1/cache/download" && -d "$2" ]] &&
    [[ -n "$(find "$1/cache/download" -type f -name '*.zip' -size +0c -print -quit)" ]] &&
    [[ -n "$(find "$2" -type f -name '*-a' -size +0c -print -quit)" ]] &&
    [[ -n "$(find "$2" -type f -name '*-d' -size +0c -print -quit)" ]]
}
snapshot() {
  printf 'modules=%s\ncompiler=%s\n' "$(modules "$1")" "$(compiler "$2")"
}

case "$1" in
  key)
    deps=$2
    [[ "$deps" =~ ^[0-9a-f]{64}$ ]]
    # Go's build cache does not track arbitrary changes in C toolchains/libraries.
    # Include the runner image revision, compiler and Go build configuration.
    identity=$({
      go version
      go env -json GOOS GOARCH GOAMD64 CGO_ENABLED CC CXX GOTOOLCHAIN CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_LDFLAGS
      cc --version
      c++ --version
      printf '%s\n' "${ImageOS:-unknown}" "${ImageVersion:-unknown}"
      dpkg-query -W gcc g++ libc6 libc6-dev binutils
    } | sha256sum | cut -d ' ' -f 1)
    toolchain_prefix="go-ci-v1-$identity"
    prefix="$toolchain_prefix-$deps"
    printf 'mod=%s\nbuild=%s\ntoolchain-prefix=%s\nprefix=%s\nkey=%s\n' \
      "$(go env GOMODCACHE)" "$(go env GOCACHE)" "$toolchain_prefix" "$prefix" "$prefix-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
    ;;
  plan)
    mod=$2 build=$3 marker=$4 prefix=$5 matched=$6
    needs_save=true
    if [[ "$matched" == "$prefix-"* && -s "$marker" ]] &&
       populated "$mod" "$build" && [[ "$(cat "$marker")" == "$(snapshot "$mod" "$build")" ]]; then
      needs_save=false
    fi
    printf 'needs-save=%s\nmodules=%s\n' "$needs_save" "$(modules "$mod")"
    ;;
  finalize)
    mod=$2 build=$3 marker=$4 needs_save=$5 old_modules=$6 refresh=${7:-false}
    case "$needs_save" in true|false) ;; *) exit 2 ;; esac
    save=false
    if populated "$mod" "$build"; then
      if [[ "$needs_save" == true || "$(modules "$mod")" != "$old_modules" ]] ||
         { [[ "$refresh" == true && -s "$marker" ]] &&
           [[ "$(stat -c %Y "$marker")" -le "$(( $(date +%s) - 86400 ))" ]] &&
           [[ "$(cat "$marker")" != "$(snapshot "$mod" "$build")" ]]; }; then
        mkdir -p "$(dirname "$marker")"
        snapshot "$mod" "$build" > "$marker"
        save=true
      fi
    else
      echo '::warning::Go CI cache is incomplete after successful checks; not saving' >&2
    fi
    printf 'save=%s\n' "$save"
    ;;
  *) exit 2 ;;
esac
