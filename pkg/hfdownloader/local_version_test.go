// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"context"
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
	if err := recordLocalVersion(root, path, digest, nil); err != nil {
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
	if err := recordLocalVersion(root, path, strings.Repeat("b", 64), nil); err != nil {
		t.Fatal(err)
	}
	check(strings.Repeat("b", 64))
	if err := os.Truncate(path, 1); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestDownloadFlatModeVersionAcrossUpdates(t *testing.T) {
	out := t.TempDir()
	dst := legacyOutputDst(t, out)
	for i, body := range []string{"aaaa", "aaaa", "bbbb", "bbbb"} {
		full := []byte(body)
		hub := newFlatModeGatedHub(t, full, "model.bin", true)
		hub.open()
		cfg := flatModeSettings(out, hub.srv.URL, "1MB")
		if i == 1 {
			// Simulate an existing installation from before version tracking.
			if err := os.Remove(localVersionPath(cfg.OwnershipDir, dst)); err != nil {
				t.Fatal(err)
			}
		}
		res := runFlatModeDownload(context.Background(), cfg)
		if res.err != nil {
			t.Fatal(res.err)
		}
		if got, want := hub.payloads.Load(), int64(1-i%2); got != want {
			t.Fatalf("run %d: payload GETs = %d, want %d", i, got, want)
		}
		assertExactFile(t, dst, full)
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := LocalFileVersion(cfg.OwnershipDir, dst, info); got != singleTestSHA(full) {
			t.Fatalf("run %d: unexpected installed version %q", i, got)
		}
	}
}
