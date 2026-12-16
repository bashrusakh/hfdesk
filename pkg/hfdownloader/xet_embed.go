// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The embedded Xet helper (issue #143, option 2): the release helper can
// travel inside the HFDesk executable and is materialized on first use as a
// private, content-addressed file in the user cache. Helper selection is owned
// by xet_install.go: a build carrying this payload launches only the verified
// extracted copy, never an adjacent installed helper; without a payload the
// adjacent helper is used unverified.
//
// The embed input is xetbin/binaries. Payload files are named
// hfdesk-xet_<goos>_<goarch>[.exe], or the gzip form of that name with a .gz
// suffix, are gitignored, and are never committed: a committed .keep keeps the
// directory (and `//go:embed all:xetbin/binaries`) non-empty in a source
// checkout. A build embeds every payload present at compile time, so release
// packaging must place exactly the matching one. cmd/hfdesk-xet-pack produces
// the gzip form; when a platform's raw and gzip payloads are both embedded the
// gzip form wins deterministically (exactly one payload is expected in
// practice).
//
// A gzip payload is decompressed in memory under a fixed hard size bound,
// and the SHA-256 of the DECOMPRESSED helper bytes is what names the cache
// directory and what is verified before anything is published. A corrupt or
// oversized stream is an extraction failure, never a capability miss.
//
// After a verified extraction the helper cache is pruned best-effort: only
// sibling content-addressed version directories are candidates, the current
// version and at most two most recently modified others are kept, and every
// error is ignored. Pruning is not a security or liveness boundary: a running
// helper may keep an old version alive (Windows then reports a sharing
// violation, which is ignored), and a failed removal only leaves residue.
//
// Integrity is decided from the opened handle, not from path identity: the
// handle's type, mode and SHA-256 are inspected together, so a concurrent
// atomic publication of the same content-addressed bytes between an earlier
// path observation and the open is accepted. The handle is opened on the final
// object itself where the platform can express that (Unix O_NOFOLLOW, Windows
// FILE_FLAG_OPEN_REPARSE_POINT), so a link at the cache path is never verified
// in place of the private extracted copy. Publication itself is no-replace
// (a hard link) where the filesystem supports it, so a concurrent extractor
// never replaces a file that already carries the payload. The cache is
// per-user: another process of the same user can still replace the verified
// path before the helper is launched, which is the residual same-user trust
// bound of the cache.
//
// Nothing here is a public setting, and no path or payload reaches a log
// record: the extraction target is an implementation detail of the helper
// boundary.

import (
	"bytes"
	"compress/gzip"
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
	"sort"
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

	// xetHelperPruneKeepOthers is how many stale content-addressed version
	// directories survive pruning besides the current one.
	xetHelperPruneKeepOthers = 2
)

// xetHelperMaxPayloadBytes bounds the helper payload held in memory, whether
// it is embedded raw or decompressed from gzip (a gzip bomb is rejected before
// anything is written). It is a package variable, not a public setting, so
// tests can exercise the bound without producing a huge stream. The real
// helper is ~17 MiB today; the bound leaves room for growth.
var xetHelperMaxPayloadBytes int64 = 64 << 20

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

// xetEmbeddedHelperGzipPath is the slash-separated embed path of the gzip form
// of that payload. When both forms exist the gzip form is the one used.
func xetEmbeddedHelperGzipPath() string {
	return xetEmbeddedHelperPath() + ".gz"
}

// readEmbeddedXetHelperPayload returns this platform's helper bytes from the
// embedded payload source, decompressing the gzip form when present. A
// missing payload is errXetEmbeddedHelperAbsent; a present but corrupt or
// oversized payload is an error, and the raw form is not silently substituted
// for a broken gzip one.
func readEmbeddedXetHelperPayload() ([]byte, error) {
	compressed, err := fs.ReadFile(xetEmbeddedHelperFS, xetEmbeddedHelperGzipPath())
	switch {
	case err == nil:
		return decompressXetHelperPayload(compressed)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("read the embedded xet helper: %w", err)
	}
	payload, err := fs.ReadFile(xetEmbeddedHelperFS, xetEmbeddedHelperPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errXetEmbeddedHelperAbsent
		}
		return nil, fmt.Errorf("read the embedded xet helper: %w", err)
	}
	if int64(len(payload)) > xetHelperMaxPayloadBytes {
		return nil, fmt.Errorf("the embedded xet helper exceeds the size limit: %w", os.ErrInvalid)
	}
	return payload, nil
}

// decompressXetHelperPayload inflates a gzip helper payload under the hard
// size bound. Reading to EOF makes gzip verify its checksum, so a truncated or
// corrupted stream is an error; a stream that hits the bound is rejected
// before the bound can be exceeded.
func decompressXetHelperPayload(compressed []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("decompress the embedded xet helper: %w", err)
	}
	defer reader.Close()
	payload, err := io.ReadAll(io.LimitReader(reader, xetHelperMaxPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("decompress the embedded xet helper: %w", err)
	}
	if int64(len(payload)) > xetHelperMaxPayloadBytes {
		return nil, fmt.Errorf("the embedded xet helper exceeds the size limit: %w", os.ErrInvalid)
	}
	return payload, nil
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
	payload, err := readEmbeddedXetHelperPayload()
	if err != nil {
		return "", err
	}
	return extractXetHelperPayload(payload)
}

// extractXetHelperPayload materializes an already-read payload. The caller
// reads it once so selection and extraction act on the same bytes.
func extractXetHelperPayload(payload []byte) (string, error) {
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
		pruneXetHelperVersions(group, filepath.Base(dir))
		return target, nil
	}
	if err := writeEmbeddedXetHelper(dir, target, payload, digest); err != nil {
		return "", err
	}
	pruneXetHelperVersions(group, filepath.Base(dir))
	return target, nil
}

// ensureXetHelperDir requires path to be a real directory (never a symlink)
// and creates it 0700 when missing. With private, an existing directory's
// group/other bits are tightened to 0700 on Unix. Windows has no POSIX mode
// bits: the directory inherits the per-user cache ACL, and ACL hardening is
// outside this boundary. Errors name the base name only: a cache path may
// embed a user name.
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

// xetHelperRemoveAll removes one stale version directory. It is a package
// variable so tests can inject a failing remover (a Windows sharing violation
// for a running helper is the real-world case).
var xetHelperRemoveAll = removeXetHelperVersionDir

// isXetHelperDigestName reports whether name has the shape of a
// content-addressed version directory (the hex digest prefix).
func isXetHelperDigestName(name string) bool {
	if len(name) != 2*xetHelperDigestPrefixBytes {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// pruneXetHelperVersions best-effort removes old content-addressed version
// directories under group, keeping current and the xetHelperPruneKeepOthers
// most recently modified others. Only real directories with a digest-shaped
// name are candidates, so the current version is never removed even when it is
// the oldest, and no file or symlink is ever touched. Every error is ignored:
// pruning must never fail a download, and on Windows a running helper's .exe
// cannot be deleted at all. Concurrent extractors may race here; the worst
// outcome is that a version another process was about to start is gone, which
// is a capability miss (HTTP fallback), never a wrong-bytes publication.
func pruneXetHelperVersions(group, current string) {
	entries, err := os.ReadDir(group)
	if err != nil {
		return
	}
	type version struct {
		name     string
		modified time.Time
	}
	stale := make([]version, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == current || !entry.IsDir() || !isXetHelperDigestName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		stale = append(stale, version{name: name, modified: info.ModTime()})
	}
	// Newest first; the name breaks mtime ties deterministically.
	sort.Slice(stale, func(i, j int) bool {
		if stale[i].modified.Equal(stale[j].modified) {
			return stale[i].name > stale[j].name
		}
		return stale[i].modified.After(stale[j].modified)
	})
	for i := xetHelperPruneKeepOthers; i < len(stale); i++ {
		_ = xetHelperRemoveAll(filepath.Join(group, stale[i].name))
	}
}

// removeXetHelperVersionDir removes one pruned version directory. On Windows a
// published helper is read-only, which blocks deletion, so that attribute is
// cleared first (best-effort); a running helper still fails with a sharing
// violation, which pruning ignores.
func removeXetHelperVersionDir(path string) error {
	if runtime.GOOS == "windows" {
		_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Type()&os.ModeSymlink == 0 {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	}
	return os.RemoveAll(path)
}

// xetHelperOpenFile opens the helper for content verification. It is a package
// variable so tests can force a replacement immediately before the open. The
// platform default opens the final object itself: Unix O_NOFOLLOW, Windows
// FILE_FLAG_OPEN_REPARSE_POINT with the opened handle's attributes refused when
// they are a reparse point. A platform with neither refuses the open.
var xetHelperOpenFile = openXetHelperFile

// xetHelperFileMatches reports whether target is a regular file (never a
// symlink where the platform can refuse one) whose bytes hash to want and
// that, where the platform has an executable mode bit, is executable by its
// owner. A mismatch is not an error: the caller repairs or replaces it.
//
// The decision is made from the opened handle, never from path identity: the
// handle's type, mode and content are inspected after the open. A concurrent
// extractor may atomically publish the same content-addressed bytes between an
// earlier path observation and this open; that replacement is accepted because
// the bytes actually opened are the verified ones. On Windows the handle is
// opened on the final object and a reparse point is refused, so the content
// digest is always taken from the cache entry itself.
func xetHelperFileMatches(target string, want [sha256.Size]byte) (bool, error) {
	f, err := xetHelperOpenFile(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isXetHelperSymlinkError(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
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
// makes it durable and applies the platform's helper hardening, publishes it
// at target and verifies the result. Publication prefers a no-replace hard
// link, so a concurrent extractor that already published the same
// content-addressed bytes keeps its file; the post-publication verification
// accepts either winner because it judges content, not inode identity.
func writeEmbeddedXetHelper(dir, target string, payload []byte, digest [sha256.Size]byte) error {
	tmp, err := os.CreateTemp(dir, ".hfdesk-xet-*.tmp")
	if err != nil {
		return fmt.Errorf("create a temporary xet helper: %w", err)
	}
	tmpName := tmp.Name()
	discard := func() {
		_ = tmp.Close()
		removeXetHelperFile(tmpName)
	}
	if _, err := tmp.Write(payload); err != nil {
		discard()
		return fmt.Errorf("write the xet helper: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		discard()
		return fmt.Errorf("sync the xet helper: %w", err)
	}
	if err := hardenXetHelperFile(tmp); err != nil {
		discard()
		return fmt.Errorf("protect the xet helper: %w", err)
	}
	if err := tmp.Close(); err != nil {
		removeXetHelperFile(tmpName)
		return fmt.Errorf("close the xet helper: %w", err)
	}
	hardLinked, err := publishXetHelper(tmpName, target, digest)
	if err != nil {
		removeXetHelperFile(tmpName)
		return fmt.Errorf("publish the xet helper: %w", err)
	}
	// A winner accepted without publication leaves this extractor's temporary
	// file behind; after a hard link it is a second name for the published
	// file, and after a rename it is already gone.
	removeXetHelperFile(tmpName)
	if hardLinked && runtime.GOOS == "windows" {
		// A hard link shares the read-only attribute with the temporary name,
		// so removing that name cleared it; restore the platform hardening on
		// the published file before verification.
		if err := os.Chmod(target, 0o400); err != nil {
			return fmt.Errorf("protect the xet helper: %w", err)
		}
	}
	matches, err := xetHelperFileMatches(target, digest)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("the extracted xet helper failed verification: %w", os.ErrInvalid)
	}
	return nil
}

// xetHelperRename, xetHelperRemove and xetHelperLink are the publication
// seams. They are package variables so tests can inject the Windows failure
// modes (an open or running target refuses rename and removal), a filesystem
// without hard links, and the exact publication a concurrent extractor wins.
var (
	xetHelperRename = os.Rename
	xetHelperRemove = os.Remove
	xetHelperLink   = os.Link
)

// publishXetHelper publishes tmpName as target. The primary publication is a
// no-replace hard link: it either creates the name or fails with fs.ErrExist,
// so a concurrent extractor's already published file is never replaced, and a
// loser of the race opens and verifies that winner instead. hardLinked reports
// that publication was the link, which matters on Windows where the temporary
// name shares the published file's read-only attribute.
//
// Only a missing or mismatched target falls back to the bounded replacing
// publication: on Unix the rename atomically replaces whatever entry is there
// (including a symlink) and cannot fail for an existing target. Windows cannot
// replace a target that is open or running, so a verified concurrent winner is
// accepted as publication, and otherwise the mismatched entry is removed and
// the rename retried a bounded number of times. Removing it is safe: a
// mismatch is either invalid or re-extracted by the next attempt, and every
// rename source is this extractor's payload-verified temporary file. If it
// cannot be replaced, the error is returned and the stale file is never handed
// to the caller: the extraction fails and the caller keeps the HTTP transport.
func publishXetHelper(tmpName, target string, digest [sha256.Size]byte) (hardLinked bool, err error) {
	if linkErr := xetHelperLink(tmpName, target); linkErr == nil {
		return true, nil
	} else if matches, matchErr := xetHelperFileMatches(target, digest); matchErr == nil && matches {
		return false, nil
	}
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}
		if err = xetHelperRename(tmpName, target); err == nil {
			return false, nil
		}
		// Another extractor may have published the same content-addressed
		// payload already; on Windows its open file is what blocks the rename.
		if matches, matchErr := xetHelperFileMatches(target, digest); matchErr == nil && matches {
			return false, nil
		}
		// A published helper is read-only on Windows, which blocks both the
		// rename and the removal until the attribute is cleared.
		clearXetHelperReadOnly(target)
		if removeErr := xetHelperRemove(target); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			continue
		}
	}
	return false, err
}

// hardenXetHelperFile applies the strongest protection the standard library
// exposes on this platform to the written helper. Unix: read and execute for
// the owner only (0500); the helper is never edited in place, different bytes
// get a different content-addressed path. Windows has no POSIX mode bits -
// os.Chmod only toggles the read-only attribute, which is set here. ACLs,
// Defender and SmartScreen are outside this boundary: the file inherits the
// per-user cache directory's ACL and nothing here configures or bypasses them.
func hardenXetHelperFile(f *os.File) error {
	if runtime.GOOS == "windows" {
		return f.Chmod(0o400)
	}
	return f.Chmod(0o500)
}

// clearXetHelperReadOnly clears the Windows read-only attribute before a
// mismatched target or a temporary file is removed. Unix needs nothing: the
// rename replaces the target atomically and the mode belongs to the old inode.
// Only a real regular file is touched, so a symlink target never re-attributes
// the file it points at; removing the link itself needs no attribute change.
func clearXetHelperReadOnly(path string) {
	if runtime.GOOS != "windows" {
		return
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	_ = os.Chmod(path, 0o600)
}

// removeXetHelperFile removes a file this package created, clearing the
// Windows read-only attribute first. Errors are ignored: this is cleanup.
func removeXetHelperFile(path string) {
	clearXetHelperReadOnly(path)
	_ = os.Remove(path)
}
