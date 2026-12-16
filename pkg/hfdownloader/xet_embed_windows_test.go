// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

import (
	"crypto/sha256"
	"os"
	"path/filepath"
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

// The helper is opened on the final object itself (FILE_FLAG_OPEN_REPARSE_POINT)
// and a reparse point is refused, so a link to an external file with the correct
// digest is never accepted in place of the private extracted copy; a later run
// at that path could otherwise see a different object. A regular file with the
// same digest is still accepted.
func TestEmbeddedXetHelperRefusesReparsePointTarget(t *testing.T) {
	payload := []byte("windows reparse payload")
	want := sha256.Sum256(payload)
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular.exe")
	if err := os.WriteFile(regular, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	matches, err := xetHelperFileMatches(regular, want)
	if err != nil {
		t.Fatalf("verify a regular file: %v", err)
	}
	if !matches {
		t.Fatal("a regular file with the expected digest was refused")
	}

	link := filepath.Join(dir, "helper.exe")
	if err := os.Symlink(regular, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	matches, err = xetHelperFileMatches(link, want)
	if err != nil {
		t.Fatalf("verify a reparse point: %v", err)
	}
	if matches {
		t.Fatal("a reparse point resolving to the expected digest was accepted")
	}
}
