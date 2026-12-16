// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package hfdownloader

import (
	"fmt"
	"os"
)

// syncClaimDirEntry orders a directory entry change (a record's rename or
// removal) durable by syncing the directory itself: syncing a file persists
// its data, never its name. Every failure is returned: a caller acknowledges a
// checkpoint only when the directory sync succeeded.
func syncClaimDirEntry(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return d.Close()
}
