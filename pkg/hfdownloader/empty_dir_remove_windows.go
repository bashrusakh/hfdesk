// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// windowsExtendedPath returns path in extended-length form so direct Win32
// calls get the same long-path handling as Go's os.Root operations. Relative
// paths are returned unchanged.
func windowsExtendedPath(path string) string {
	if strings.HasPrefix(path, `\\?\`) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(path, `\\`)
	}
	if filepath.IsAbs(path) {
		return `\\?\` + path
	}
	return path
}

// removeEmptyDirAt removes rel inside root with RemoveDirectory. The OS
// resolves the path again; RemoveDirectory never removes a regular file, and a
// directory reparse point (junction or directory symlink) is itself removed,
// never its target. That last platform behavior is documented, not denied:
// callers must verify the entry before removing it.
//
// The held root identifies the directory independently of its opening
// pathname; a moved alias is refused instead of removing through the new
// target. This check is not atomic with RemoveDirectory (a Windows path API is
// all the standard library exposes), so it narrows the residual instead of
// claiming to close it.
func removeEmptyDirAt(root *os.Root, rel string) error {
	held, err := root.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Stat(root.Name())
	if err != nil || !os.SameFile(held, current) {
		return fmt.Errorf("refuse removal through the moved directory alias %s", root.Name())
	}
	path, err := windows.UTF16PtrFromString(windowsExtendedPath(filepath.Join(root.Name(), rel)))
	if err != nil {
		return err
	}
	return windows.RemoveDirectory(path)
}
