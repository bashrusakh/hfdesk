// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package hfdownloader

import "os"

// openXetHelperFile opens path read-only. Windows has no O_NOFOLLOW equivalent
// in os, so a final reparse point is followed there; the handle's content
// digest is still the acceptance criterion.
func openXetHelperFile(path string) (*os.File, error) {
	return os.Open(path)
}

// isXetHelperSymlinkError is always false without a no-follow open: the
// platform cannot distinguish a refused link from any other open result.
func isXetHelperSymlinkError(error) bool {
	return false
}
