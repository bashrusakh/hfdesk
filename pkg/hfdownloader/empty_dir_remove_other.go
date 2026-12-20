// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package hfdownloader

import (
	"fmt"
	"os"
)

// removeEmptyDirAt is unavailable on this platform: the prune reports it and
// keeps the directory instead of falling back to a removal that could unlink a
// non-directory.
func removeEmptyDirAt(*os.Root, string) error {
	return fmt.Errorf("directory removal is unsupported on this platform")
}
