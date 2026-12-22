// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os/exec"
	"testing"
)

// Bun's built-in VM drives the shipped app.js settings controls with DOM
// stubs: stepper normalization on blur, speed-preset synchronization and the
// password reveal pressed state. The harness fires the real handlers, so it
// cannot pass by reimplementing their rules.
func TestSettingsControlsUI(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun unavailable: run testdata/settings-controls-ui.cjs with Bun to verify settings controls")
	}

	cmd := exec.Command(bun, "testdata/settings-controls-ui.cjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("settings controls UI regression: %v\n%s", err, out)
	}
	t.Log(string(out))
}
