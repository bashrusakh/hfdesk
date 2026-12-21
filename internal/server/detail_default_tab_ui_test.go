// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os/exec"
	"testing"
)

// TestDetailDefaultTabUI drives the shipped app.js analysis renderer inside
// Bun's VM. The default Model Details tab is decided by whether the analysis
// is recognized, not by whether it produced selectable items: a plain
// Transformers base model with no selectable items opens on Overview, and only
// an unrecognized/generic repository opens on Files.
func TestDetailDefaultTabUI(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun unavailable: run testdata/detail-default-tab-ui.cjs with Bun to verify the default detail tab")
	}

	cmd := exec.Command(bun, "testdata/detail-default-tab-ui.cjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("detail default tab regression: %v\n%s", err, out)
	}
	t.Log(string(out))
}
