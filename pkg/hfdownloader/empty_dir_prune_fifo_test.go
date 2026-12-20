// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package hfdownloader

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func mustManifestFIFO(t *testing.T, path string) {
	t.Helper()
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
}

// A FIFO named like the manifest never blocks the prune while it holds the
// caller's locks: it is not a regular file, so it is kept without opening it.
func TestRemoveEmptyModelRootNeverBlocksOnManifestFIFO(t *testing.T) {
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(model, ManifestFilename)
	mustManifestFIFO(t, fifo)
	expected, err := os.Lstat(model)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan ModelTreePruneResult, 1)
	go func() {
		done <- RemoveEmptyModelRoot(context.Background(), nil, model, expected, "owner/model")
	}()
	select {
	case prune := <-done:
		if len(prune.Removed) != 0 {
			t.Fatalf("directories were removed around a FIFO manifest: %v", prune.Removed)
		}
		if _, err := os.Lstat(fifo); err != nil {
			t.Fatalf("FIFO manifest was removed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("manifest pruning blocked on a FIFO")
	}
}

// The manifest open itself is non-blocking on this platform, covering a FIFO
// that replaces the manifest after the regular-file check.
func TestOpenManifestEntryNeverBlocksOnFIFO(t *testing.T) {
	dir := t.TempDir()
	mustManifestFIFO(t, filepath.Join(dir, ManifestFilename))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() {
		file, err := openManifestEntry(root, ManifestFilename)
		if file != nil {
			_ = file.Close()
		}
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("opening a FIFO manifest blocked")
	}
}
