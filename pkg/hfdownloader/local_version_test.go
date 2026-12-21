// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalFileVersion(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(path, []byte("aaaa"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := LocalFileVersion(root, path, info); got != want {
			t.Fatalf("version = %q, want %q", got, want)
		}
	}
	check("")
	digest := strings.Repeat("a", 64)
	if err := recordLocalVersion(root, path, digest); err != nil {
		t.Fatal(err)
	}
	check(digest)
	if err := os.WriteFile(path, []byte("bbbb"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := recordLocalVersion(root, path, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	check(strings.Repeat("b", 64))
	if err := os.Truncate(path, 1); err != nil {
		t.Fatal(err)
	}
	check("")
}
