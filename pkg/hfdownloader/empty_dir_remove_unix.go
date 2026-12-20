// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package hfdownloader

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// removeEmptyDirAt removes rel inside root with rmdir semantics anchored at
// the directory that holds it: a non-directory is never unlinked. The parent
// is opened as a directory traversal component, so a concurrent FIFO
// replacement fails immediately instead of blocking.
func removeEmptyDirAt(root *os.Root, rel string) error {
	parentRel := filepath.Dir(rel)
	name := filepath.Base(rel)
	parentName := parentRel + string(filepath.Separator) + "."
	if parentRel == "." {
		parentName = "."
	}
	parent, err := root.Open(parentName)
	if err != nil {
		return err
	}
	defer parent.Close()
	return unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}
