// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// renameNoReplaceAt renames oldName to newName inside parent without replacing
// an existing newName. Windows has no directory-handle relative rename in the
// standard surface used here, so the held parent is first re-bound to its
// opening pathname and the rename fails closed if that binding moved. The
// extended-length form keeps a previously valid path usable past MAX_PATH.
func renameNoReplaceAt(parent *os.Root, oldName, newName string) error {
	held, err := parent.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Stat(parent.Name())
	if err != nil || !os.SameFile(held, current) {
		return fmt.Errorf("refuse restore through the moved directory %s", parent.Name())
	}
	from, err := windows.UTF16PtrFromString(windowsExtendedPath(filepath.Join(parent.Name(), oldName)))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(windowsExtendedPath(filepath.Join(parent.Name(), newName)))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, 0)
}
