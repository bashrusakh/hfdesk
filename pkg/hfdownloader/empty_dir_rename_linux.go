// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package hfdownloader

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplaceAt renames oldName to newName inside parent without replacing
// an existing newName. It is anchored in the held parent handle.
func renameNoReplaceAt(parent *os.Root, oldName, newName string) error {
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return unix.Renameat2(int(dir.Fd()), oldName, int(dir.Fd()), newName, unix.RENAME_NOREPLACE)
}
