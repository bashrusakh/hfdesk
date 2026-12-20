#!/bin/sh
# Copyright 2025
# SPDX-License-Identifier: Apache-2.0
# Container-kill resume test for the CI Docker job.
#
# Hard-kills a running HFDesk container in the middle of a download, restarts
# the same container on the same /data volume, and requires the acknowledged
# job to be restored and resumable to completion through the HTTP API, without
# manual staging cleanup.
#
# The local Hub fixture serves exactly one payload range to completion and
# holds every other range open, so the killed process has a deterministic,
# nonzero durable checkpoint. After the restart the fixture serves normally and
# the test proves from its request log that only the missing bytes are
# requested: a full re-download fails the test.
#
# Isolation: the app runs on a private bridge network and its port is published
# only on 127.0.0.1; the fixture listens on that network's host-side gateway
# address, never on a wildcard address.
#
# Usage: sh docker/resume-kill-test.sh [image]
#
# Requires: docker, python3, curl, sha256sum (all present on the Linux runner).
set -eu

IMG="${1:-hfdesk:ci}"
REPO="hfdesk/resume-fixture"
PAYLOAD_SIZE=16777216
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

for tool in docker python3 curl sha256sum; do
    command -v "$tool" >/dev/null 2>&1 || {
        echo "resume-kill: $tool is required" >&2
        exit 1
    }
done
[ "$(uname -s)" = Linux ] || {
    echo "resume-kill: the fixture binds the Docker bridge on a Linux Docker host" >&2
    exit 1
}

PREFIX="hfdesk-resume-kill-$$"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/$PREFIX.XXXXXX")
DATA="$WORK/data"
CONTAINER="$PREFIX-app"
NETWORK="$PREFIX-net"
FIXTURE_PID=""

cleanup() {
    code=$?
    trap - EXIT
    trap '' INT TERM
    if [ -n "$FIXTURE_PID" ]; then
        kill "$FIXTURE_PID" 2>/dev/null || true
        wait "$FIXTURE_PID" 2>/dev/null || true
    fi
    if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
        docker rm -f "$CONTAINER" >/dev/null 2>&1 || code=1
    fi
    if docker network inspect "$NETWORK" >/dev/null 2>&1; then
        docker network rm "$NETWORK" >/dev/null 2>&1 || code=1
    fi
    rm -rf "$WORK" || code=1
    exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
    echo "FAIL: $*" >&2
    if [ -f "$WORK/fixture.log" ]; then
        echo '--- fixture requests ---' >&2
        cat "$WORK/fixture.log" >&2
    fi
    exit 1
}

pick_port() { # $1 is the address to reserve the port on
    python3 -c 'import socket, sys
s = socket.socket()
s.bind((sys.argv[1], 0))
print(s.getsockname()[1])
s.close()' "$1"
}

json_field() { # reads one JSON document on stdin; $1 is a dotted path
    python3 -c '
import json, sys
value = json.load(sys.stdin)
for key in sys.argv[1].split("."):
    value = value[key]
print(value)
' "$1"
}

# durable_committed prints the durable committed bytes of a staging record,
# with the downloader's normalization: a full prefix without framing proof
# reserves its last byte.
durable_committed() { # $1 is the staging record path
    python3 -c '
import json, sys
meta = json.load(open(sys.argv[1], encoding="utf-8"))
total = 0
for r in meta.get("ranges") or []:
    want = r["end"] - r["start"] + 1
    committed = r.get("committed", 0)
    if r.get("done"):
        committed = want
    elif committed == want:
        committed = want - 1
    total += committed
print(total)
' "$1"
}

# verify_resume_ranges proves from the fixture request log that the restarted
# server asked only for bytes the durable record did not already authorize, and
# that those requests cover exactly the missing bytes.
verify_resume_ranges() { # $1 = record copied before the restart, $2 = fixture log
    python3 - "$1" "$2" <<'PY'
import json
import re
import sys

meta = json.load(open(sys.argv[1], encoding="utf-8"))
size = meta["size"]
ranges = []
for r in meta.get("ranges") or []:
    want = r["end"] - r["start"] + 1
    committed = r.get("committed", 0)
    if r.get("done"):
        committed = want
    elif committed == want:
        committed = want - 1
    ranges.append((r["start"], r["end"], committed))
committed_total = sum(c for _, _, c in ranges)


def floor(offset):
    for start, end, committed in ranges:
        if start <= offset <= end:
            return start + committed
    return 0


line_re = re.compile(r"GET (\S+) range=(\S+) bytes=(\d+) released=(\d)")
range_re = re.compile(r"^bytes=(\d+)-(\d*)$")
resumed = []
for line in open(sys.argv[2], encoding="utf-8"):
    match = line_re.search(line)
    if not match or match.group(4) != "1":
        continue
    span = range_re.match(match.group(2))
    if span is None:
        sys.exit("after the restart the server requested an unbounded payload: " + line.strip())
    start = int(span.group(1))
    end = int(span.group(2)) if span.group(2) else size - 1
    resumed.append((start, end))

if not resumed:
    sys.exit("the restarted server requested no payload range")
requested = 0
for start, end in resumed:
    requested += end - start + 1
    if start < floor(start):
        sys.exit("after the restart the server requested bytes %d-%d below the durable offset %d"
                 % (start, end, floor(start)))
missing = size - committed_total
if requested != missing:
    sys.exit("the restarted server requested %d payload bytes, want only the %d missing bytes (durable checkpoint %d)"
             % (requested, missing, committed_total))
print("resumed requests=%d bytes=%d (durable checkpoint %d)" % (len(resumed), requested, committed_total))
PY
}

docker network create "$NETWORK" >/dev/null
GATEWAY=$(docker network inspect -f '{{range .IPAM.Config}}{{.Gateway}}{{"\n"}}{{end}}' "$NETWORK" | grep -v ':' | grep . | head -n 1 || true)
[ -n "$GATEWAY" ] || fail "the test network has no IPv4 gateway address"
APP_PORT=$(pick_port 127.0.0.1)
FIXTURE_PORT=$(pick_port "$GATEWAY")
BASE_URL="http://127.0.0.1:$APP_PORT"
FIXTURE_URL="http://$GATEWAY:$FIXTURE_PORT"
mkdir -p "$DATA"

wait_health() {
    tries=0
    until curl -fsS --max-time 2 "$BASE_URL/api/health" >/dev/null 2>&1; do
        tries=$((tries + 1))
        if [ "$tries" -ge 60 ]; then
            docker logs "$CONTAINER" >&2 || true
            fail "HFDesk did not become healthy"
        fi
        if [ "$(docker inspect -f '{{.State.Running}}' "$CONTAINER")" != true ]; then
            docker logs "$CONTAINER" >&2 || true
            fail "HFDesk container exited"
        fi
        sleep 1
    done
}

# The payload is random so a resumed transfer cannot accidentally match the
# expected digest by reading stale or zero bytes.
head -c "$PAYLOAD_SIZE" /dev/urandom > "$WORK/weights.bin"
EXPECTED_SHA=$(sha256sum "$WORK/weights.bin" | cut -d' ' -f 1)

python3 "$SCRIPT_DIR/resume-kill-fixture.py" \
    --payload "$WORK/weights.bin" --host "$GATEWAY" --port "$FIXTURE_PORT" \
    --release "$WORK/release" --repo "$REPO" --log "$WORK/fixture.log" \
    > "$WORK/fixture.out" 2>&1 &
FIXTURE_PID=$!
tries=0
until curl -fsS --max-time 2 "$FIXTURE_URL/api/models/$REPO/revision/main" >/dev/null 2>&1; do
    tries=$((tries + 1))
    [ "$tries" -lt 100 ] || {
        cat "$WORK/fixture.out" >&2
        fail "fixture hub did not start"
    }
    kill -0 "$FIXTURE_PID" 2>/dev/null || {
        cat "$WORK/fixture.out" >&2
        fail "fixture hub exited"
    }
    sleep 0.1
done
echo "PASS local Hub fixture on $FIXTURE_URL"

docker run -d --name "$CONTAINER" --network "$NETWORK" \
    -p "127.0.0.1:$APP_PORT:$APP_PORT" \
    -e PUID="$(id -u)" -e PGID="$(id -g)" \
    -v "$DATA:/data" \
    "$IMG" --no-open --port "$APP_PORT" >/dev/null
wait_health
echo "PASS HFDesk published only on 127.0.0.1:$APP_PORT"

curl -fsS --max-time 30 -X POST -H 'Content-Type: application/json' \
    --data "{\"endpoint\":\"$FIXTURE_URL\",\"localDir\":\"/data/Models\",\"connections\":2,\"multipartThreshold\":\"1MB\",\"retries\":0,\"stallTimeout\":\"0\",\"verify\":\"sha256\",\"maxActive\":1}" \
    "$BASE_URL/api/settings" >/dev/null
[ "$(curl -fsS --max-time 10 "$BASE_URL/api/settings" | json_field endpoint)" = "$FIXTURE_URL" ] ||
    fail "the endpoint setting did not apply"
echo "PASS settings point at the fixture and /data/Models"

download=$(curl -fsS --max-time 60 -X POST -H 'Content-Type: application/json' \
    --data "{\"repo\":\"$REPO\"}" "$BASE_URL/api/download")
JOB_ID=$(printf '%s' "$download" | json_field id)
[ -n "$JOB_ID" ] || fail "no job id in $download"
echo "PASS download job $JOB_ID admitted"

# Wait for a durable checkpoint, not merely for reported progress: the
# staging record on the mounted volume must authorize nonzero committed
# bytes, and the staging payload must have the recorded size. The record is
# copied as soon as it qualifies: the restarted server rewrites it, and a
# failed job may remove it.
committed=0
tries=0
while :; do
    snapshot=$(curl -fsS --max-time 10 "$BASE_URL/api/jobs/$JOB_ID" || true)
    status=$(printf '%s' "$snapshot" | json_field status 2>/dev/null || echo unknown)
    case "$status" in
        queued | running) ;;
        *) fail "job $status before the kill: $snapshot" ;;
    esac
    META=$(find "$DATA/Models" -name '*.incomplete.meta' -print -quit 2>/dev/null || true)
    if [ -n "$META" ] && cp "$META" "$WORK/killed-meta.json" 2>/dev/null; then
        committed=$(durable_committed "$WORK/killed-meta.json" 2>/dev/null || echo 0)
        if [ "$committed" -gt 0 ] 2>/dev/null; then
            break
        fi
    fi
    tries=$((tries + 1))
    [ "$tries" -lt 300 ] || fail "no durable checkpoint within 150s: $snapshot"
    sleep 0.5
done
META_SIZE=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["size"])' "$WORK/killed-meta.json")
STAGING=$(find "$DATA/Models" -name '*.incomplete' -print -quit 2>/dev/null || true)
STAGING_SIZE=$(stat -c %s "$STAGING" 2>/dev/null || echo missing)
[ "$STAGING_SIZE" = "$META_SIZE" ] ||
    fail "the staging payload is $STAGING_SIZE bytes, the record expects $META_SIZE"
echo "PASS durable checkpoint before the kill: $committed of $META_SIZE bytes"
docker kill "$CONTAINER" >/dev/null
kill_code=$(docker wait "$CONTAINER")
[ "$kill_code" = 137 ] || fail "expected a hard kill (137), got exit code $kill_code"
echo "PASS hard kill (SIGKILL)"

docker start "$CONTAINER" >/dev/null
wait_health
snapshot=$(curl -fsS --max-time 10 "$BASE_URL/api/jobs/$JOB_ID")
status=$(printf '%s' "$snapshot" | json_field status)
[ "$status" = paused ] || fail "job was not restored as paused after restart: $snapshot"
echo "PASS job $JOB_ID restored from the state file"

# The restarted server must be served normally from here on.
touch "$WORK/release"
curl -fsS --max-time 30 -X POST "$BASE_URL/api/jobs/$JOB_ID/resume" >/dev/null
tries=0
while :; do
    snapshot=$(curl -fsS --max-time 10 "$BASE_URL/api/jobs/$JOB_ID")
    status=$(printf '%s' "$snapshot" | json_field status)
    case "$status" in
        completed) break ;;
        failed | cancelled)
            error=$(printf '%s' "$snapshot" | json_field error || true)
            fail "job $status after resume: $error"
            ;;
    esac
    tries=$((tries + 1))
    [ "$tries" -lt 240 ] || fail "job did not complete within 120s: $snapshot"
    sleep 0.5
done

FINAL="$DATA/Models/$REPO/weights.bin"
[ -f "$FINAL" ] || fail "published file missing: $FINAL"
printf '%s  %s\n' "$EXPECTED_SHA" "$FINAL" | sha256sum -c - >/dev/null
verify_resume_ranges "$WORK/killed-meta.json" "$WORK/fixture.log"
leftover=$(find "$DATA/Models" -type f \
    \( -name '*.incomplete*' -o -name '*.part*' -o -name '*.meta.tmp' -o -name '*.tmp-*' \) \
    -print -quit)
[ -z "$leftover" ] || fail "staging artifacts were left behind after completion: $leftover"
echo "PASS resumed download completed with the expected content and no re-download"
echo "PASS resume-kill: $IMG"
