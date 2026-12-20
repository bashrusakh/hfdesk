// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package hfdownloader

import (
	"os"
	"syscall"
)

// openManifestEntry opens name below root without blocking when the entry was
// replaced by a FIFO after the caller's regular-file check.
func openManifestEntry(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
