// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package hfdownloader

// syncClaimDirEntry is a no-op where the platform offers no directory sync.
// Such platforms also run without OS ownership locking (see
// ownership_realm_unsupported.go), so the durable-record guarantee is bounded
// by what the platform provides.
func syncClaimDirEntry(string) error { return nil }
