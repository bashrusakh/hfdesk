// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin && !windows

package hfdownloader

import (
	"fmt"
	"os"
)

// renameNoReplaceAt is unavailable on this platform: there is no atomic
// no-replace rename to rely on, so a rollback fails closed (the isolated entry
// is kept and reported) instead of risking to replace a recreated name.
func renameNoReplaceAt(*os.Root, string, string) error {
	return fmt.Errorf("atomic no-replace rename is unavailable on this platform")
}
