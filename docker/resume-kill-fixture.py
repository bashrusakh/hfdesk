#!/usr/bin/env python3
# Copyright 2025
# SPDX-License-Identifier: Apache-2.0
"""Offline Hugging Face Hub stand-in for the container-kill resume test.

The hfdesk image ships no Go toolchain, so the Go httptest fixtures cannot run
in the container scenario. This script serves the smallest Hub surface the
downloader needs for one LFS-style file: the revision lookup, the tree
listing, and the resolve/raw payload URLs with byte-range support.

Until the --release marker file exists, exactly one payload range is served
completely and every other payload range is held open after its headers, so
the killed process has exactly one durable completed range. After the marker
exists, every range is served normally. That makes the durable checkpoint and
the resumed request set deterministic instead of timing-dependent.

Payload responses are throttled, and every payload GET is appended to --log
with its range and whether it arrived before or after the release, so the test
can prove that the restarted server requests only the missing bytes. It is
test infrastructure for docker/resume-kill-test.sh and is not part of the
image.
"""

import argparse
import hashlib
import json
import os
import re
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

CHUNK = 32 * 1024
CHUNK_DELAY = 0.02  # about 1.6 MiB/s per connection
RANGE_RE = re.compile(r"^bytes=(\d*)-(\d*)$")
DEFAULT_COMMIT = "0123456789abcdef0123456789abcdef01234567"


class Fixture:
    """One-file repository payload shared by every request handler."""

    def __init__(self, payload, repo, commit, log_path, release_path):
        self.payload = payload
        self.repo = repo
        self.commit = commit
        self.sha = hashlib.sha256(payload).hexdigest()
        self.log_path = log_path
        self.release_path = release_path
        self.lock = threading.Lock()
        self.payload_gets = 0

    def tree(self):
        size = len(self.payload)
        return [{
            "type": "file",
            "path": "weights.bin",
            "size": size,
            "lfs": {"oid": self.sha, "size": size, "sha256": self.sha},
        }]

    def released(self):
        return self.release_path is None or os.path.exists(self.release_path)

    def claim_hold(self):
        """Count a payload GET and report whether it must be held open.

        Only the first range before the release is served; the rest are held,
        so the durable checkpoint of the killed process is exactly that range.
        """
        with self.lock:
            self.payload_gets += 1
            return self.payload_gets > 1

    def record(self, path, range_header, length, released):
        line = "GET %s range=%s bytes=%d released=%d\n" % (
            path, range_header or "-", length, 1 if released else 0)
        with self.lock, open(self.log_path, "a", encoding="utf-8") as log:
            log.write(line)


def parse_range(value, total):
    """Return (start, end, ranged) or None for an unsatisfiable range."""
    if not value:
        return 0, total - 1, False
    match = RANGE_RE.match(value.strip())
    if match is None:
        return None
    first, last = match.groups()
    if first == "":
        if last == "":
            return None
        suffix = int(last)
        if suffix <= 0:
            return None
        start, end = max(total - suffix, 0), total - 1
    else:
        start = int(first)
        end = int(last) if last else total - 1
        if start >= total or start > end:
            return None
        end = min(end, total - 1)
    return start, end, True


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "hfdesk-fixture"
    sys_version = ""
    fixture = None  # set on the subclass before the server starts

    def log_message(self, format, *args):
        pass

    def do_HEAD(self):
        self.dispatch(head=True)

    def do_GET(self):
        self.dispatch(head=False)

    def dispatch(self, head):
        fx = self.fixture
        path = urlsplit(self.path).path
        if path == "/api/models/%s" % fx.repo or path.startswith("/api/models/%s/revision/" % fx.repo):
            self.send_json({"sha": fx.commit}, head)
            return
        tree_prefix = "/api/models/%s/tree/" % fx.repo
        if path.startswith(tree_prefix):
            _revision, _, prefix = path[len(tree_prefix):].partition("/")
            self.send_json([] if prefix else fx.tree(), head)
            return
        repo_prefix = "/%s/" % fx.repo
        if path.startswith(repo_prefix):
            parts = path[len(repo_prefix):].split("/", 2)
            if len(parts) == 3 and parts[0] in ("resolve", "raw") and parts[2] == "weights.bin":
                self.serve_payload(head)
                return
        self.send_error(404)

    def send_json(self, value, head):
        body = json.dumps(value).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if not head:
            self.wfile.write(body)

    def serve_payload(self, head):
        fx = self.fixture
        total = len(fx.payload)
        parsed = parse_range(self.headers.get("Range"), total)
        if parsed is None:
            self.send_response(416)
            self.send_header("Content-Range", "bytes */%d" % total)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        start, end, ranged = parsed
        if head:
            self.payload_headers(start, end, total, ranged)
            return
        # Only the exact one-byte addressing probe is exempt from transfer
        # accounting; a marked request for any other interval is payload.
        probe = (self.headers.get("X-HFDesk-Addressing-Probe") is not None
                 and ranged and start == 0 and end == 0)
        if not probe:
            released = fx.released()
            fx.record(self.path, self.headers.get("Range"), end - start + 1, released)
            if not released and fx.claim_hold():
                # One range of the killed process is durable; every other
                # range is held open without a body until the restart.
                self.payload_headers(start, end, total, ranged)
                while not fx.released():
                    time.sleep(0.2)
                self.close_connection = True
                return
        self.payload_headers(start, end, total, ranged)
        position = start
        try:
            while position <= end:
                stop = min(position + CHUNK, end + 1)
                self.wfile.write(fx.payload[position:stop])
                self.wfile.flush()
                position = stop
                time.sleep(CHUNK_DELAY)
        except OSError:
            # The container was killed mid-transfer: that is the scenario.
            pass

    def payload_headers(self, start, end, total, ranged):
        fx = self.fixture
        self.send_response(206 if ranged else 200)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Content-Length", str(end - start + 1))
        self.send_header("ETag", '"%s"' % fx.sha)
        self.send_header("x-amz-meta-sha256", fx.sha)
        if ranged:
            self.send_header("Content-Range", "bytes %d-%d/%d" % (start, end, total))
        self.end_headers()
        self.wfile.flush()


def main():
    parser = argparse.ArgumentParser(description="Offline Hub fixture for the resume-kill test")
    parser.add_argument("--payload", required=True, help="file served as the repository payload")
    parser.add_argument("--host", default="127.0.0.1", help="address to listen on")
    parser.add_argument("--port", type=int, required=True, help="port to listen on")
    parser.add_argument("--repo", default="hfdesk/resume-fixture", help="owner/name of the fixture repository")
    parser.add_argument("--commit", default=DEFAULT_COMMIT, help="resolved commit SHA reported to the client")
    parser.add_argument("--log", required=True, help="file that records every payload GET")
    parser.add_argument("--release", help="marker file whose creation ends the hold phase")
    args = parser.parse_args()

    with open(args.payload, "rb") as payload_file:
        payload = payload_file.read()
    if not payload:
        parser.error("the payload fixture is empty")

    fixture = Fixture(payload, args.repo, args.commit, args.log, args.release)
    handler = type("FixtureHandler", (Handler,), {"fixture": fixture})
    server = ThreadingHTTPServer((args.host, args.port), handler)
    server.daemon_threads = True
    print("fixture hub listening on %s:%d for %s" % (args.host, args.port, args.repo), flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
