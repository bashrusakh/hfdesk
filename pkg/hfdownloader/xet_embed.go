// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The embedded Xet helper (issue #143, option 2): the release helper can
// travel inside the HFDesk executable and is materialized on first use as a
// private, content-addressed file in the user cache. The installed helper next
// to the executable stays the FIRST choice (xet_install.go); this file is only
// the fallback when external discovery finds nothing.
//
// The embed input is xetbin/binaries. Payload files are named
// hfdesk-xet_<goos>_<goarch>[.exe], are gitignored, and are never committed:
// a committed .keep keeps the directory (and `//go:embed all:xetbin/binaries`)
// non-empty in a source checkout. A build embeds every payload present at
// compile time, so release packaging must place exactly the matching one.
//
// Nothing here is a public setting, and no path or payload reaches a log
// record: the extraction target is an implementation detail of the helper
// boundary.

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const (
	// xetHelperPayloadDir is the embedded directory of helper payloads,
	// relative to this package (xetbin/binaries, so release packaging has one
	// clearly named input directory).
	xetHelperPayloadDir = "xetbin/binaries"

	// xetHelperCacheOwner and xetHelperCacheGroup place the extracted helper
	// under <UserCacheDir>/HFDesk/xet-helper, next to the other per-user
	// HFDesk cache state.
	xetHelperCacheOwner = "HFDesk"
	xetHelperCacheGroup = "xet-helper"

	// xetHelperDigestPrefixBytes is how much of the payload SHA-256 names its
	// content-addressed directory (16 hex characters). The file itself is
	// always re-verified against the full digest, so a prefix collision can
	// only cause a rewrite, never trust in the wrong bytes.
	xetHelperDigestPrefixBytes = 8
)

//go:embed all:xetbin/binaries
var xetHelperEmbedded embed.FS

// xetEmbeddedHelperFS is the embedded payload source. It is a package
// variable (not a public setting) so tests can inject a fake payload.
var xetEmbeddedHelperFS fs.FS = xetHelperEmbedded

// xetHelperCacheDir resolves the user cache root. It is a package variable so
// tests can redirect it and never touch the real user cache.
var xetHelperCacheDir = os.UserCacheDir

// errXetEmbeddedHelperAbsent reports that this build carries no helper payload
// for the running platform. It is a capability miss, not a failure: the caller
// keeps the HTTP transport, exactly like an installation without the helper.
var errXetEmbeddedHelperAbsent = errors.New("no embedded xet helper for this platform")

// xetEmbeddedHelperName is the payload file name for the running platform.
func xetEmbeddedHelperName() string {
	name := xetHelperBaseName + "_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// xetEmbeddedHelperPath is the slash-separated embed path of that payload.
func xetEmbeddedHelperPath() string {
	return xetHelperPayloadDir + "/" + xetEmbeddedHelperName()
}

// xetEmbeddedHelperErrorSummary reduces an extraction error to a bounded,
// redacted phrase. The underlying error may embed a cache path or a file name,
// so it is classified, never quoted.
func xetEmbeddedHelperErrorSummary(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errXetEmbeddedHelperAbsent):
		return "not bundled for this platform"
	case errors.Is(err, os.ErrPermission):
		return "the user cache is not writable"
	case errors.Is(err, os.ErrInvalid):
		return "the user cache entry is not a private directory"
	default:
		return "could not be extracted"
	}
}

// extractEmbeddedXetHelper materializes the embedded helper for the running
// platform and returns its verified absolute path. It returns
// errXetEmbeddedHelperAbsent when the build carries no payload for this
// platform; any other error is an extraction failure (unusable user cache,
// refused cache layout, I/O). Both are capability misses for the caller.
//
// The target is content-addressed: <UserCacheDir>/HFDesk/xet-helper/<sha256
// prefix>/hfdesk-xet[.exe]. A matching regular file is reused without a write;
// anything else at the target - a symlink, a directory, different bytes, or
// lost executable permission - is replaced through a fresh temporary file and
// an atomic rename. The returned path is verified against the full payload
// digest, so a caller never receives unverified bytes.
func extractEmbeddedXetHelper() (string, error) {
	payload, err := fs.ReadFile(xetEmbeddedHelperFS, xetEmbeddedHelperPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", errXetEmbeddedHelperAbsent
		}
		return "", fmt.Errorf("read the embedded xet helper: %w", err)
	}
	if len(payload) == 0 {
		return "", errXetEmbeddedHelperAbsent
	}
	digest := sha256.Sum256(payload)

	cacheRoot, err := xetHelperCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve the user cache directory: %w", err)
	}
	// The owner directory is shared with other HFDesk cache state: it is
	// created when missing but never re-permissioned here. The two directories
	// this file owns are private to the user.
	owner := filepath.Join(cacheRoot, xetHelperCacheOwner)
	if err := ensureXetHelperDir(owner, false); err != nil {
		return "", err
	}
	group := filepath.Join(owner, xetHelperCacheGroup)
	if err := ensureXetHelperDir(group, true); err != nil {
		return "", err
	}
	dir := filepath.Join(group, hex.EncodeToString(digest[:xetHelperDigestPrefixBytes]))
	if err := ensureXetHelperDir(dir, true); err != nil {
		return "", err
	}

	target := filepath.Join(dir, xetHelperExecutableName())
	matches, err := xetHelperFileMatches(target, digest)
	if err != nil {
		return "", err
	}
	if matches {
		return target, nil
	}
	if err := writeEmbeddedXetHelper(dir, target, payload, digest); err != nil {
		return "", err
	}
	return target, nil
}

// ensureXetHelperDir requires path to be a real directory (never a symlink)
// and creates it 0700 when missing. With private, an existing directory's
// group/other bits are tightened to 0700 on Unix. Errors name the base name
// only: a cache path may embed a user name.
func ensureXetHelperDir(path string, private bool) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("xet helper cache path %s: %w", filepath.Base(path), os.ErrInvalid)
		}
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(path, 0o700); err != nil {
			return err
		}
		// Another extractor may have won the create; re-observe instead of
		// trusting MkdirAll's no-error result.
		if info, err = os.Lstat(path); err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("xet helper cache path %s: %w", filepath.Base(path), os.ErrInvalid)
		}
	default:
		return err
	}
	if private && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// xetHelperFileMatches reports whether target is a regular file (never a
// symlink) whose bytes hash to want and that is executable by its owner. A
// mismatch is not an error: the caller replaces it. The open file is checked
// against the inspected entry, so a path swapped between Lstat and Open is a
// mismatch rather than a read through the new target.
func xetHelperFileMatches(target string, want [sha256.Size]byte) (bool, error) {
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
		return false, nil
	}
	f, err := os.Open(target)
	if err != nil {
		return false, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, opened) {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	var got [sha256.Size]byte
	copy(got[:], h.Sum(nil))
	return got == want, nil
}

// writeEmbeddedXetHelper writes payload to a private temporary file in dir,
// makes it durable and owner-executable, renames it over target and verifies
// the result. The rename is the publication: it never follows a symlink at
// target, and a concurrent extractor that wins the same content-addressed name
// wrote the same bytes, so the post-rename verification accepts either winner.
func writeEmbeddedXetHelper(dir, target string, payload []byte, digest [sha256.Size]byte) error {
	tmp, err := os.CreateTemp(dir, ".hfdesk-xet-*.tmp")
	if err != nil {
		return fmt.Errorf("create a temporary xet helper: %w", err)
	}
	tmpName := tmp.Name()
	discard := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(payload); err != nil {
		discard()
		return fmt.Errorf("write the xet helper: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		discard()
		return fmt.Errorf("sync the xet helper: %w", err)
	}
	if runtime.GOOS != "windows" {
		// Read-only and executable for the owner. The helper is never edited
		// in place: different bytes get a different content-addressed path.
		if err := tmp.Chmod(0o500); err != nil {
			discard()
			return fmt.Errorf("make the xet helper executable: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close the xet helper: %w", err)
	}
	if err := publishXetHelper(tmpName, target, digest); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("publish the xet helper: %w", err)
	}
	// A winner accepted without a rename leaves this extractor's temporary
	// file behind; after a successful rename the name is already gone.
	_ = os.Remove(tmpName)
	matches, err := xetHelperFileMatches(target, digest)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("the extracted xet helper failed verification: %w", os.ErrInvalid)
	}
	return nil
}

// publishXetHelper publishes tmpName as target. On Unix the rename atomically
// replaces whatever entry is there (including a symlink) and cannot fail for
// an existing target. Windows cannot replace a target that is open or running,
// so a concurrent extractor's verified winner is accepted as publication, and
// otherwise the unverified entry is removed and the rename retried a bounded
// number of times. Removing it is safe: a mismatch is either invalid or
// re-extracted by the next attempt.
func publishXetHelper(tmpName, target string, digest [sha256.Size]byte) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}
		if err = os.Rename(tmpName, target); err == nil {
			return nil
		}
		// Another extractor may have published the same content-addressed
		// payload already; on Windows its open file is what blocks the rename.
		if matches, matchErr := xetHelperFileMatches(target, digest); matchErr == nil && matches {
			return nil
		}
		if removeErr := os.Remove(target); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			continue
		}
	}
	return err
}
