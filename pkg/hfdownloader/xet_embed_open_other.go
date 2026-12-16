// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package hfdownloader

import (
	"errors"
	"os"
)

// openXetHelperFile fails closed on a platform with neither a no-follow open
// (Unix) nor a final-object handle (Windows): a link at the cache path could
// otherwise be verified instead of the private extracted copy. Extraction
// reports the failure and the caller keeps the HTTP transport.
func openXetHelperFile(path string) (*os.File, error) {
	return nil, &os.PathError{Op: "open", Path: path, Err: errors.ErrUnsupported}
}

// isXetHelperSymlinkError is always false when the platform cannot open the
// final object: the refusal is an extraction failure, not a replaceable
// mismatch.
func isXetHelperSymlinkError(error) bool {
	return false
}
