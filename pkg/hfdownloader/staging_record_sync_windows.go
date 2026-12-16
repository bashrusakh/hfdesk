// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

// syncClaimDirEntry has no supported implementation on Windows:
// FlushFileBuffers fails for a directory handle, so a rename or removal of a
// record cannot be explicitly flushed. The record file itself is synced
// before its rename; the durability of the directory entry is left to the
// platform's metadata journal. Callers keep the same ordering and failure
// rule as on Unix; only this platform's sync is a no-op.
func syncClaimDirEntry(string) error { return nil }
