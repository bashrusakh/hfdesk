// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os/exec"
	"testing"
)

// TestWebSocketStatusUI drives the shipped app.js connection-status path with
// Node's built-in VM. The harness exercises the real threshold probe, its
// deadline, the connection-session guard, the recovered healthy status and
// the file-preview label against DOM, fetch, timer and WebSocket stubs.
func TestWebSocketStatusUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable: run testdata/ws-status-ui.cjs with Node to verify WebSocket status rendering")
	}

	cmd := exec.Command(node, "testdata/ws-status-ui.cjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("websocket status regression: %v\n%s", err, out)
	}
	t.Log(string(out))
}
