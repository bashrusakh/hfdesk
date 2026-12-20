//go:build !windows

// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// renameStateFile replaces newpath with oldpath and does not return until the
// replacement is durable: the caller already synced the temp file's data, and
// the parent directory is synced here so the rename itself survives an abrupt
// power loss. A process kill or orderly reboot never loses an acknowledged
// write even without that sync; the directory sync extends the guarantee to
// power loss. Every failure after the rename is unconfirmed durability, never
// a failed replacement.
func renameStateFile(oldpath, newpath string) error {
	if err := os.Rename(oldpath, newpath); err != nil {
		return err
	}
	if err := syncStateDir(filepath.Dir(newpath)); err != nil {
		return fmt.Errorf("%w: %v", errStateReplaceUnsynced, err)
	}
	return nil
}

// syncStateDir flushes a directory's entries so entries created or renamed
// inside it survive power loss. Filesystems without directory sync are treated
// as satisfied, matching the strongest claim available there.
func syncStateDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", path, err)
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTSUP) {
		return fmt.Errorf("sync directory %s: %w", path, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close directory %s: %w", path, closeErr)
	}
	return nil
}
