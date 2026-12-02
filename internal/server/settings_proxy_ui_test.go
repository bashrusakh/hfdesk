// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os/exec"
	"testing"
)

// Node's built-in VM drives the shipped app.js settings save path with DOM and
// fetch stubs. The harness clicks the real Save handler and inspects the POST
// body it produces, so the WebUI's proxy-clear wire contract is verified against
// the shipped script rather than a reimplementation of its rules.
func TestSettingsProxyUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable: run testdata/settings-proxy-ui.cjs with Node to verify proxy clearing")
	}

	cmd := exec.Command(node, "testdata/settings-proxy-ui.cjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("settings proxy UI regression: %v\n%s", err, out)
	}
	t.Log(string(out))
}
