// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package hfdownloader

import "os"

// openManifestEntry opens name below root. This platform has no FIFO open to
// block on; the caller's regular, non-symlink Lstat check is the guard.
func openManifestEntry(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
