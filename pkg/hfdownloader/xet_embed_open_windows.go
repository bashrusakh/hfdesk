// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package hfdownloader

import (
	"errors"
	"os"
	"syscall"
)

const (
	// fileFlagOpenReparsePoint is FILE_FLAG_OPEN_REPARSE_POINT: open the final
	// path component itself instead of the object a reparse point redirects
	// to. The syscall package does not export it.
	fileFlagOpenReparsePoint = 0x00200000

	// fileAttributeReparsePoint is FILE_ATTRIBUTE_REPARSE_POINT: the opened
	// object is itself a reparse point (a symlink, junction, mount point, ...).
	fileAttributeReparsePoint = 0x00000400
)

// errXetHelperReparsePoint reports that the cache entry is itself a reparse
// point. Like the Unix no-follow refusal (ELOOP) it is a mismatch for the
// caller to replace, not an extraction failure.
var errXetHelperReparsePoint = errors.New("xet helper cache entry is a reparse point")

// openXetHelperFile opens path read-only on the final object itself.
// FILE_FLAG_OPEN_REPARSE_POINT makes CreateFile open a reparse point instead of
// following it, and the opened handle's attributes are refused when they carry
// FILE_ATTRIBUTE_REPARSE_POINT, so verification never re-resolves the path and
// a link to an external file can never stand in for the private extracted
// copy. FILE_FLAG_BACKUP_SEMANTICS is deliberately absent, so a directory
// cannot be opened. Sharing read, write and delete matches the ordinary open
// and lets a concurrent extractor replace or remove the entry.
func openXetHelperFile(path string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		fileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(handle), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	attributes, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("the Windows file attributes are unavailable")}
	}
	if attributes.FileAttributes&fileAttributeReparsePoint != 0 {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: errXetHelperReparsePoint}
	}
	return f, nil
}

// isXetHelperSymlinkError reports the reparse-point refusal: it is a mismatch
// for the caller to replace, not an extraction failure.
func isXetHelperSymlinkError(err error) bool {
	return errors.Is(err, errXetHelperReparsePoint)
}
