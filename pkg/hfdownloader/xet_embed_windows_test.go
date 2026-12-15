// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

import (
	"os"
	"testing"
)

// A published helper is read-only on Windows: os.Chmod only toggles that
// attribute there, and it is the strongest std-only protection available.
// ACLs, Defender and SmartScreen are outside this boundary.
func TestEmbeddedXetHelperIsReadOnlyOnWindows(t *testing.T) {
	withEmbeddedXetPayload(t, []byte("windows payload"))

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat the extracted helper: %v", err)
	}
	if info.Mode().Perm()&0o200 != 0 {
		t.Fatalf("helper mode = %v, want the read-only attribute", info.Mode())
	}
}
