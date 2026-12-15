#!/usr/bin/env bash
set -euo pipefail

version=${1:?version required}
suffix=${2:?artifact suffix required}
mode=${3:?build mode required}
case "$mode" in
  release) flags=(-s -w); extra=() ;;
  dev) flags=(); extra=(-trimpath) ;;
  *) exit 2 ;;
esac
cleanup() {
  rm -f cmd/hfdesk/resource_windows_amd64.syso cmd/hfdesk/hfdesk.ico cmd/hfdesk-desktop/resource_windows_amd64.syso
}
trap cleanup EXIT
go run ./cmd/hfdesk/genico.go
rsrc -ico cmd/hfdesk/hfdesk.ico -o cmd/hfdesk/resource_windows_amd64.syso
rsrc -ico cmd/hfdesk/hfdesk.ico -manifest cmd/hfdesk-desktop/hfdesk.manifest -o cmd/hfdesk-desktop/resource_windows_amd64.syso
console="hfdesk_windows_amd64_${suffix}.exe"
desktop="hfdesk-desktop_windows_amd64_${suffix}.exe"
ldflags="${flags[*]} -X main.Version=$version"
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build "${extra[@]}" -ldflags "$ldflags" -o "$console" ./cmd/hfdesk
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build "${extra[@]}" -ldflags "$ldflags -H=windowsgui" -o "$desktop" ./cmd/hfdesk-desktop
go run .github/scripts/pesubsystem.go "$console" 3
go run .github/scripts/pesubsystem.go "$desktop" 2
