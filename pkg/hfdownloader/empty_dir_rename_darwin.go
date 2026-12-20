// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package hfdownloader

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// renameNoReplaceAt renames oldName to newName inside parent without replacing
// an existing newName. Darwin has no directory-fd relative no-replace rename in
// the standard surface used here, so the held parent is first re-bound to its
// opening pathname and the rename fails closed if that binding moved.
func renameNoReplaceAt(parent *os.Root, oldName, newName string) error {
	held, err := parent.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Stat(parent.Name())
	if err != nil || !os.SameFile(held, current) {
		return fmt.Errorf("refuse restore through the moved directory %s", parent.Name())
	}
	return unix.RenamexNp(filepath.Join(parent.Name(), oldName), filepath.Join(parent.Name(), newName), unix.RENAME_EXCL)
}
