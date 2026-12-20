//go:build windows

// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"syscall"
	"unsafe"
)

var moveFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("MoveFileExW")

const (
	moveFileReplaceExisting = 0x1
	// moveFileWriteThrough flushes the move itself before returning, matching
	// the Unix parent-directory sync.
	moveFileWriteThrough = 0x8
)

// renameStateFile replaces newpath with oldpath. The move is written through
// before it returns, so a process kill or orderly reboot never loses an
// acknowledged write; Windows documents no directory-sync equivalent, so the
// flushed move is the strongest power-loss claim made here (Unix syncs the
// parent directory: see state_replace_unix.go).
func renameStateFile(oldpath, newpath string) error {
	oldPtr, err := syscall.UTF16PtrFromString(oldpath)
	if err != nil {
		return err
	}
	newPtr, err := syscall.UTF16PtrFromString(newpath)
	if err != nil {
		return err
	}
	// The temp file is created beside the target, so replacement stays on one
	// volume.
	result, _, callErr := moveFileEx.Call(
		uintptr(unsafe.Pointer(oldPtr)),
		uintptr(unsafe.Pointer(newPtr)),
		moveFileReplaceExisting|moveFileWriteThrough,
	)
	if result == 0 {
		return callErr
	}
	return nil
}

// syncStateDir is a no-op on Windows: the platform documents no directory-sync
// equivalent, so the write-through move remains the strongest claim.
func syncStateDir(string) error { return nil }
