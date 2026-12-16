// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package hfdownloader

import (
	"errors"
	"os"
	"syscall"
)

// openXetHelperFile opens path read-only without following a final symlink, so
// verification inspects the cache entry itself rather than a link's target.
// O_NONBLOCK keeps the open from waiting for a writer on a FIFO planted at the
// path; the handle's type check rejects it immediately afterwards, and the
// flag is irrelevant for the regular files that are actually read.
func openXetHelperFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// isXetHelperSymlinkError reports the no-follow refusal of a symbolic link: it
// is a mismatch for the caller to replace, not an extraction failure.
func isXetHelperSymlinkError(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}
