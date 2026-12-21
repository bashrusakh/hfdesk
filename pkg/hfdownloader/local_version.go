// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// Flat outputs have neither a blob name nor a per-file manifest. Keep one
// advisory record per destination outside the payload, beside the external
// ownership state. Never consult it for verification, skipping or deletion.
func localVersionPath(root, path string) string {
	abs, err := filepath.Abs(path)
	if err != nil || root == "" {
		return ""
	}
	return filepath.Join(root, fmt.Sprintf("version-%x", sha256.Sum256([]byte(abs))))
}

func recordLocalVersion(root, path, digest string, verified os.FileInfo) error {
	if !canonicalSHA256(digest) {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	// Hash-based skips happen before writer admission. Never attach that
	// result to a replacement that appeared while the old file was read.
	if verified != nil && (!os.SameFile(info, verified) || verified.Size() != info.Size() || !verified.ModTime().Equal(info.ModTime())) {
		return nil
	}
	data := fmt.Sprintf("%d %d %s", info.Size(), info.ModTime().UnixNano(), digest)
	return writeFileAtomic(localVersionPath(root, path), []byte(data))
}

// LocalFileVersion returns the last downloaded LFS version only while the
// observed file still matches its recorded size and modification time.
func LocalFileVersion(root, path string, info os.FileInfo) string {
	if !info.Mode().IsRegular() {
		return ""
	}
	record := localVersionPath(root, path)
	fi, err := os.Lstat(record)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 128 {
		return ""
	}
	data, err := os.ReadFile(record)
	if err != nil {
		return ""
	}
	var size, modified int64
	var digest string
	if _, err := fmt.Sscan(string(data), &size, &modified, &digest); err != nil ||
		size != info.Size() || modified != info.ModTime().UnixNano() || !canonicalSHA256(digest) {
		return ""
	}
	return digest
}
