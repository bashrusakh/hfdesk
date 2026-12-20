// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// TreeRemovalAdmission is the non-waiting exclusive tree admission of one
// ownership realm. The caller supplies the admission of every realm that can
// write the storage being pruned.
type TreeRemovalAdmission interface {
	AdmitTreeRemoval(ctx context.Context, target string) (func(), error)
}

// ModelTreePruneResult reports the directories one post-deletion prune removed
// and the best-effort warnings for paths it kept.
type ModelTreePruneResult struct {
	Removed  []string
	Warnings []string
}

func (r *ModelTreePruneResult) merge(other ModelTreePruneResult) {
	r.Removed = append(r.Removed, other.Removed...)
	r.Warnings = append(r.Warnings, other.Warnings...)
}

func (r *ModelTreePruneResult) finish() {
	sort.Strings(r.Removed)
	sort.Strings(r.Warnings)
}

// pathWithinOrEqual is pathWithin with the base itself included.
func pathWithinOrEqual(base, candidate string) bool {
	rel, err := filepath.Rel(base, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// normalizedProtectedRoots resolves protection boundaries without following
// their final entry. ok=false means a caller-supplied root could not be
// resolved, so pruning must fail closed instead of risking a configured root.
func normalizedProtectedRoots(roots []string) ([]string, bool) {
	protected := make([]string, 0, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			return nil, false
		}
		protected = append(protected, abs)
	}
	return protected, true
}

// identityContains reports whether ancestor is path itself or one of its
// ancestors, comparing existing components by filesystem identity. ok=false
// means an identity could not be inspected, so callers must fail closed.
func identityContains(ancestor, path string) (contained, ok bool) {
	resolve := func(name string) (string, bool) {
		resolved, err := filepath.EvalSymlinks(name)
		if err == nil {
			return resolved, true
		}
		if os.IsNotExist(err) {
			return name, true
		}
		return name, false
	}
	ancestor, ok = resolve(ancestor)
	if !ok {
		return false, false
	}
	path, ok = resolve(path)
	if !ok {
		return false, false
	}
	ancestorInfo, err := os.Stat(ancestor)
	if err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		return false, false
	}
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, statErr := os.Stat(current)
		if statErr == nil && os.SameFile(ancestorInfo, info) {
			return true, true
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			return false, false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false, true
		}
	}
}

// protectedPathOverlap reports whether dir is a protected path, lies inside
// one, or contains one. Spelling is compared first (a configured root that
// does not exist yet is still a boundary), then filesystem identity, so a
// case-insensitive volume or a directory alias cannot bypass the rule. An
// identity that cannot be inspected protects the path.
func protectedPathOverlap(dir string, protected []string) bool {
	for _, root := range protected {
		if pathWithinOrEqual(root, dir) || pathWithinOrEqual(dir, root) {
			return true
		}
		if contained, ok := identityContains(root, dir); !ok || contained {
			return true
		}
		if contained, ok := identityContains(dir, root); !ok || contained {
			return true
		}
	}
	return false
}

// openDirOnly opens rel as a directory traversal component: a concurrent
// replacement with a FIFO fails immediately instead of waiting for a peer.
func openDirOnly(root *os.Root, rel string) (*os.File, error) {
	if rel == "." {
		return root.Open(".")
	}
	return root.Open(rel + string(filepath.Separator) + ".")
}

// openVerifiedDirPath opens rel below root one component at a time, refusing
// any symlink component and binding each opened level to the entry it was
// inspected as. The returned root is the verified directory and owned reports
// whether the caller must close it (it is never the caller's root).
func openVerifiedDirPath(root *os.Root, rel string) (dir *os.Root, owned bool, warning string) {
	rel = filepath.Clean(rel)
	if rel == "." {
		return root, false, ""
	}
	current, ownedCurrent := root, false
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		before, err := current.Lstat(component)
		if err != nil {
			if ownedCurrent {
				current.Close()
			}
			if os.IsNotExist(err) {
				return nil, false, ""
			}
			return nil, false, fmt.Sprintf("inspect %s: %v", component, err)
		}
		if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
			if ownedCurrent {
				current.Close()
			}
			return nil, false, ""
		}
		next, err := current.OpenRoot(component + string(filepath.Separator) + ".")
		if err != nil {
			if ownedCurrent {
				current.Close()
			}
			if os.IsNotExist(err) {
				return nil, false, ""
			}
			return nil, false, fmt.Sprintf("open %s: %v", component, err)
		}
		after, statErr := next.Stat(".")
		if statErr != nil || !os.SameFile(before, after) {
			next.Close()
			if ownedCurrent {
				current.Close()
			}
			return nil, false, ""
		}
		if ownedCurrent {
			current.Close()
		}
		current, ownedCurrent = next, true
	}
	return current, ownedCurrent, ""
}

// inspectEmptyDir proves name under root still is a real, non-symlinked,
// completely empty directory. A nil info with gone=false means the entry was
// kept (content, a symlink, or it changed while inspected).
func inspectEmptyDir(root *os.Root, name string) (info os.FileInfo, gone bool, warning string) {
	info, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, ""
		}
		return nil, false, fmt.Sprintf("inspect %s: %v", name, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, ""
	}
	handle, err := openDirOnly(root, name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, ""
		}
		return nil, false, fmt.Sprintf("open %s: %v", name, err)
	}
	opened, statErr := handle.Stat()
	entries, readErr := handle.ReadDir(-1)
	_ = handle.Close()
	if statErr != nil || !os.SameFile(info, opened) {
		return nil, false, ""
	}
	if readErr != nil {
		return nil, false, fmt.Sprintf("read %s: %v", name, readErr)
	}
	if len(entries) > 0 {
		return nil, false, ""
	}
	return info, false, ""
}

// randomPruneName returns an unpredictable single-component name for the
// isolate-then-remove step.
func randomPruneName() (string, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return ".hfdesk-prune-" + hex.EncodeToString(suffix[:]), nil
}

// joinPruneWarnings keeps both diagnostics instead of dropping one.
func joinPruneWarnings(first, second string) string {
	switch {
	case first == "":
		return second
	case second == "":
		return first
	default:
		return first + "; " + second
	}
}

// restoreIsolatedDir renames an isolated entry back only when its original
// name is still vacant and the platform can restore without replacing: an
// entry that reappeared there is never overwritten. It reports the kept
// isolated path when it could not restore.
func restoreIsolatedDir(parent *os.Root, name, isolated string) string {
	isolatedPath := filepath.Join(parent.Name(), isolated)
	if _, err := parent.Lstat(name); err == nil {
		return fmt.Sprintf("kept the isolated entry at %s: the original name %s was recreated", isolatedPath, filepath.Join(parent.Name(), name))
	} else if !os.IsNotExist(err) {
		return fmt.Sprintf("kept the isolated entry at %s: inspect %s: %v", isolatedPath, filepath.Join(parent.Name(), name), err)
	}
	if err := renameNoReplaceAt(parent, isolated, name); err != nil {
		return fmt.Sprintf("kept the isolated entry at %s: restore %s: %v", isolatedPath, filepath.Join(parent.Name(), name), err)
	}
	return ""
}

// pruneBeforeRemoveHook is the test seam between the identity check and the
// isolation rename, used to prove a swapped-in non-directory is never unlinked.
var pruneBeforeRemoveHook func(dir string)

// removeVerifiedDir removes name under the verified parent only after proving
// it is the same real, non-symlinked, empty directory as expected (when
// non-nil). The verified entry is renamed to an unpredictable name in the same
// parent and re-verified there, so the final rmdir targets the checked object
// rather than a pathname that could be swapped; a failed removal is restored
// only into a vacant name. The removal is rmdir-only and never unlinks a
// non-directory. When admission is non-nil its tree admission is held for the
// removal window.
//
// Residual, not atomicity: a non-participant can swap the entry between the
// identity check and the rename. That is the same accepted residual as the
// existing partial-cleanup prune: it can at worst remove a different empty
// directory inside the verified parent, never a file or a directory outside it.
func removeVerifiedDir(ctx context.Context, parent *os.Root, name string, expected os.FileInfo, admission TreeRemovalAdmission) (removed bool, warning string) {
	info, gone, warning := inspectEmptyDir(parent, name)
	if warning != "" || gone || info == nil {
		return gone, warning
	}
	if expected != nil && !os.SameFile(expected, info) {
		return false, ""
	}
	if admission != nil {
		release, err := admission.AdmitTreeRemoval(ctx, filepath.Join(parent.Name(), name))
		if err != nil {
			return false, fmt.Sprintf("keep directory %s: %v", filepath.Join(parent.Name(), name), err)
		}
		defer release()
	}
	isolated, err := randomPruneName()
	if err != nil {
		return false, "create prune name: " + err.Error()
	}
	if pruneBeforeRemoveHook != nil {
		pruneBeforeRemoveHook(filepath.Join(parent.Name(), name))
	}
	if err := parent.Rename(name, isolated); err != nil {
		if os.IsNotExist(err) {
			return true, ""
		}
		return false, fmt.Sprintf("isolate %s: %v", filepath.Join(parent.Name(), name), err)
	}
	current, isolatedGone, isolatedWarning := inspectEmptyDir(parent, isolated)
	if isolatedWarning != "" || isolatedGone || current == nil || !os.SameFile(info, current) {
		return false, joinPruneWarnings(isolatedWarning, restoreIsolatedDir(parent, name, isolated))
	}
	if err := removeEmptyDirAt(parent, isolated); err != nil {
		if os.IsNotExist(err) {
			return true, restoreIsolatedDir(parent, name, isolated)
		}
		return false, joinPruneWarnings(fmt.Sprintf("remove empty directory %s: %v", filepath.Join(parent.Name(), name), err), restoreIsolatedDir(parent, name, isolated))
	}
	return true, ""
}

// pruneEmptyAncestorDirs removes start and its completely empty real ancestors
// while they stay strictly below boundary. anchor is the directory root was
// opened at and every path is expressed in its namespace.
//
// Each candidate's parent path is opened one component at a time without
// following a symlink. parentIdentities carries the identities observed when
// the deletion held the entries (keyed by absolute directory); a candidate
// with an expected identity is removed only while it still is that directory.
// admission, when non-nil, is taken per candidate after it proved empty;
// checked memoizes directories already kept.
func pruneEmptyAncestorDirs(ctx context.Context, root *os.Root, anchor, start, boundary string, protected []string, admission TreeRemovalAdmission, checked map[string]bool, parentIdentities map[string]os.FileInfo) ModelTreePruneResult {
	result := ModelTreePruneResult{}
	anchor, start, boundary = filepath.Clean(anchor), filepath.Clean(start), filepath.Clean(boundary)
	if !pathWithinOrEqual(anchor, start) || !pathWithinOrEqual(boundary, start) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("refuse to prune %s: outside its boundary %s", start, boundary))
		return result
	}
	for dir := start; pathWithinOrEqual(boundary, dir); dir = filepath.Dir(dir) {
		if err := ctx.Err(); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("empty-directory pruning stopped: %v", err))
			return result
		}
		if dir == boundary || checked[dir] {
			return result
		}
		if protectedPathOverlap(dir, protected) {
			checked[dir] = true
			return result
		}
		rel, err := filepath.Rel(anchor, dir)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return result
		}
		parentRel, name := filepath.Dir(rel), filepath.Base(rel)
		parent, owned, warning := openVerifiedDirPath(root, parentRel)
		if warning != "" {
			checked[dir] = true
			result.Warnings = append(result.Warnings, warning)
			return result
		}
		if parent == nil {
			checked[dir] = true
			return result
		}
		removed, warning := removeVerifiedDir(ctx, parent, name, parentIdentities[dir], admission)
		if owned {
			parent.Close()
		}
		if warning != "" {
			checked[dir] = true
			result.Warnings = append(result.Warnings, warning)
			return result
		}
		if !removed {
			checked[dir] = true
			return result
		}
		result.Removed = append(result.Removed, dir)
		// The memo recorded ancestors as kept while this directory existed;
		// removing it may have emptied them, so a later chain must re-check
		// them. A kept directory with no removal below it stays validly kept.
		for ancestor := filepath.Dir(dir); ancestor != boundary && pathWithinOrEqual(boundary, ancestor); ancestor = filepath.Dir(ancestor) {
			delete(checked, ancestor)
		}
	}
	return result
}

// openBoundRoot opens anchor as an os.Root only when it still is the real,
// non-symlinked directory that was inspected (and, when expected is non-nil,
// the same directory identity). os.OpenRoot follows a final symlink, so the
// opened handle is bound back with os.SameFile.
func openBoundRoot(anchor string, expected os.FileInfo) (*os.Root, ModelTreePruneResult, bool) {
	result := ModelTreePruneResult{}
	info, err := os.Lstat(anchor)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("inspect %s: %v", anchor, err))
		}
		return nil, result, false
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("refuse to prune %s: not a real directory", anchor))
		return nil, result, false
	}
	if expected != nil && !os.SameFile(expected, info) {
		// The directory is not the one the deletion observed: keep it.
		return nil, result, false
	}
	root, err := os.OpenRoot(anchor)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("open %s: %v", anchor, err))
		}
		return nil, result, false
	}
	opened, statErr := root.Stat(".")
	if statErr != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		result.Warnings = append(result.Warnings, fmt.Sprintf("refuse to prune %s: directory changed while opening", anchor))
		return nil, result, false
	}
	return root, result, true
}

// PruneSelectedGGUFChains prunes the empty parent chains of the friendly-view
// entries a selected-GGUF deletion actually removed, and removes the
// friendly-view model directory itself once it is empty.
//
// The HF structural layout is never pruned: the repository directory,
// snapshots/, blobs/, refs/, every ref file and every snapshot commit
// directory survive. Removed blobs and snapshot entries have no prunable
// chain: a blob's parent is blobs/ and a snapshot entry's parent is at least
// its commit directory, both structural roots.
//
// Only completely empty real directories are removed: any content (the
// friendly-view manifest, README/config, staging or lock artifacts, a foreign
// file) or any symlink keeps its directory and every ancestor. protectedRoots
// are configured local roots projected inside the friendly tree: each one,
// and everything inside or above it, is never removed.
//
// The caller must already hold the cache-owned tree admission for
// r.FriendlyPath() (the selected-GGUF HF deletion does) and the flat admission
// when the friendly tree is also a flat destination; this method takes no
// further admission. It is best-effort: warnings never fail the deletion.
func (r *RepoDir) PruneSelectedGGUFChains(ctx context.Context, result SelectedGGUFDeleteResult, protectedRoots ...string) ModelTreePruneResult {
	prune := ModelTreePruneResult{}
	if r == nil || r.cache == nil || len(result.Removed) == 0 {
		return prune
	}
	if ctx == nil {
		ctx = context.Background()
	}
	protected, ok := normalizedProtectedRoots(protectedRoots)
	if !ok {
		prune.Warnings = append(prune.Warnings, "empty-directory pruning skipped: a configured local root could not be resolved")
		return prune
	}
	friendlyRoot, err := filepath.Abs(r.FriendlyPath())
	if err != nil {
		prune.Warnings = append(prune.Warnings, "friendly view path could not be resolved: "+err.Error())
		return prune
	}
	ownerDir := filepath.Dir(friendlyRoot)
	anchors := map[string]*os.Root{}
	defer func() {
		for _, root := range anchors {
			if root != nil {
				_ = root.Close()
			}
		}
	}()
	anchorFor := func(dir string, expected os.FileInfo) (*os.Root, bool) {
		if root, cached := anchors[dir]; cached {
			return root, root != nil
		}
		root, opened, ok := openBoundRoot(dir, expected)
		prune.merge(opened)
		anchors[dir] = root
		return root, ok
	}
	checked := map[string]bool{}
	friendlyTouched := false
	for _, name := range result.Removed {
		abs, err := filepath.Abs(filepath.Clean(name))
		if err != nil {
			prune.Warnings = append(prune.Warnings, fmt.Sprintf("inspect removed path %s: %v", name, err))
			continue
		}
		if !pathWithin(friendlyRoot, abs) {
			continue
		}
		friendlyTouched = true
		root, ok := anchorFor(friendlyRoot, result.FriendlyRoot)
		if !ok {
			continue
		}
		prune.merge(pruneEmptyAncestorDirs(ctx, root, friendlyRoot, filepath.Dir(abs), friendlyRoot, protected, nil, checked, nil))
	}
	if friendlyTouched {
		root, ok := anchorFor(friendlyRoot, result.FriendlyRoot)
		if !ok {
			prune.finish()
			return prune
		}
		bound, statErr := root.Stat(".")
		if statErr == nil {
			// Close the target handle before the final removal: on Windows an
			// open root without delete sharing would keep the directory.
			_ = root.Close()
			anchors[friendlyRoot] = nil
			if owner, ok := anchorFor(ownerDir, nil); ok {
				prune.merge(removeModelRoot(ctx, owner, filepath.Base(friendlyRoot), bound, r.RepoID(), nil, protected))
			}
		}
	}
	prune.finish()
	return prune
}

// removeOwnedManifestIfOnlyEntry removes the app-owned manifest when it is the
// only entry of name under parent and belongs to manifestRepoID. The directory
// is opened as a directory traversal component and bound back to expected with
// os.SameFile, so a swapped link cannot redirect the removal into a sibling.
// The content is read through the held root and must parse as an HFDesk
// manifest of that repository (ManifestBelongsToRepo, the same rule the repair
// path uses); the name alone is never authority. Any other content, or a
// manifest of another repository, is ordinary content and is left untouched.
func removeOwnedManifestIfOnlyEntry(parent *os.Root, name string, expected os.FileInfo, manifestRepoID string) (removed bool, warning string) {
	if manifestRepoID == "" {
		return false, ""
	}
	root, err := parent.OpenRoot(name + string(filepath.Separator) + ".")
	if err != nil {
		if os.IsNotExist(err) {
			return false, ""
		}
		return false, fmt.Sprintf("inspect %s: %v", filepath.Join(parent.Name(), name), err)
	}
	defer root.Close()
	if expected != nil {
		opened, statErr := root.Stat(".")
		if statErr != nil || !opened.IsDir() || !os.SameFile(expected, opened) {
			return false, ""
		}
	}
	handle, err := openDirOnly(root, ".")
	if err != nil {
		return false, fmt.Sprintf("read %s: %v", filepath.Join(parent.Name(), name), err)
	}
	entries, readErr := handle.ReadDir(-1)
	_ = handle.Close()
	if readErr != nil {
		return false, fmt.Sprintf("read %s: %v", filepath.Join(parent.Name(), name), readErr)
	}
	if len(entries) != 1 || entries[0].Name() != ManifestFilename || entries[0].IsDir() || entries[0].Type()&os.ModeSymlink != 0 {
		return false, ""
	}
	// Require a regular, non-symlink entry before opening it: a FIFO named like
	// the manifest must never block this prune. The open is additionally
	// non-blocking where the platform supports it, covering a replacement in
	// the interval between this check and the open.
	info, err := root.Lstat(ManifestFilename)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, ""
	}
	manifestFile, err := openManifestEntry(root, ManifestFilename)
	if err != nil {
		return false, fmt.Sprintf("read manifest %s: %v", filepath.Join(root.Name(), ManifestFilename), err)
	}
	opened, statErr := manifestFile.Stat()
	if statErr != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		_ = manifestFile.Close()
		return false, ""
	}
	data, readErr := io.ReadAll(manifestFile)
	closeErr := manifestFile.Close()
	if readErr != nil {
		return false, fmt.Sprintf("read manifest %s: %v", filepath.Join(root.Name(), ManifestFilename), readErr)
	}
	if closeErr != nil {
		return false, fmt.Sprintf("read manifest %s: %v", filepath.Join(root.Name(), ManifestFilename), closeErr)
	}
	manifest, err := ParseManifest(data)
	if err != nil || !ManifestBelongsToRepo(manifest, manifestRepoID) {
		return false, ""
	}
	// Re-check the name still is the regular file just read before unlinking it.
	current, err := root.Lstat(ManifestFilename)
	if err != nil || !current.Mode().IsRegular() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(opened, current) {
		return false, ""
	}
	if err := root.Remove(ManifestFilename); err != nil {
		return false, fmt.Sprintf("remove app-owned manifest %s: %v", filepath.Join(root.Name(), ManifestFilename), err)
	}
	return true, ""
}

// removeModelRoot removes name inside parent (a verified directory root) only
// when the parent entry still is the directory expected and that directory is
// completely empty. A lone app-owned manifest of manifestRepoID is removed
// first: the emptied model folder is removed together with it (the accepted
// product decision), while any other content keeps the directory. The
// inspected identity is compared with expected again, so a replacement that
// appears between the entry check and the emptiness check is never removed.
// The removal is rmdir-only; on Unix it is anchored in the parent handle, on
// Windows it is a path-based RemoveDirectory bounded by an identity re-check
// (see removeEmptyDirAt).
func removeModelRoot(ctx context.Context, parent *os.Root, name string, expected os.FileInfo, manifestRepoID string, admission TreeRemovalAdmission, protected []string) ModelTreePruneResult {
	result := ModelTreePruneResult{}
	target := filepath.Join(parent.Name(), name)
	if expected == nil || protectedPathOverlap(target, protected) {
		return result
	}
	entry, err := parent.Lstat(name)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("inspect %s: %v", target, err))
		}
		return result
	}
	if !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, entry) {
		return result
	}
	// Take the tree admission before touching the manifest: a refused
	// admission must leave the folder with its repair manifest intact.
	if admission != nil {
		release, err := admission.AdmitTreeRemoval(ctx, target)
		if err != nil {
			if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
				result.Warnings = append(result.Warnings, fmt.Sprintf("keep model folder %s: %v", target, err))
			}
			return result
		}
		defer release()
	}
	if _, warning := removeOwnedManifestIfOnlyEntry(parent, name, entry, manifestRepoID); warning != "" {
		// The manifest is still there: keep the directory.
		result.Warnings = append(result.Warnings, warning)
		return result
	}
	info, gone, warning := inspectEmptyDir(parent, name)
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
		return result
	}
	if gone || info == nil || !os.SameFile(expected, info) {
		// Content, or a replacement of the expected directory, keeps it.
		return result
	}
	if err := removeEmptyDirAt(parent, name); err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("remove empty directory %s: %v", target, err))
		}
		return result
	}
	result.Removed = append(result.Removed, target)
	return result
}

// PruneEmptyLocalChains prunes the empty parent chains of the removed members
// of one local model folder. The folder itself is removed by
// RemoveEmptyModelRoot once the caller has closed its admitted handle.
//
// admission must cover every realm that can write the storage (the cache-owned
// realm for a friendly-view model directory, the flat realm as well when that
// directory is also a flat destination, the flat realm for any other local
// root) and is taken per candidate directory. admitted is the caller's handle
// for modelRoot: it is never closed here and is bound back to modelRoot with
// os.SameFile before anything is removed. parentIdentities carries the
// unlink-time identities of the selected entries' parent directories, keyed by
// absolute path. protectedRoots follow the rule in PruneSelectedGGUFChains;
// the configured root above the model folder is never removed.
//
// Best effort: a refused admission keeps the directory with a warning, and no
// warning turns into a deletion error.
func PruneEmptyLocalChains(ctx context.Context, admission TreeRemovalAdmission, admitted *os.Root, modelRoot string, removed []string, parentIdentities map[string]os.FileInfo, protectedRoots ...string) ModelTreePruneResult {
	result := ModelTreePruneResult{}
	if admission == nil || admitted == nil {
		result.Warnings = append(result.Warnings, "empty-directory pruning skipped: no admission or admitted model folder")
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}
	modelRoot, err := filepath.Abs(filepath.Clean(modelRoot))
	if err != nil {
		result.Warnings = append(result.Warnings, "model folder path could not be resolved: "+err.Error())
		return result
	}
	protected, ok := normalizedProtectedRoots(protectedRoots)
	if !ok {
		result.Warnings = append(result.Warnings, "empty-directory pruning skipped: a configured local root could not be resolved")
		return result
	}
	admittedInfo, err := admitted.Stat(".")
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("inspect the admitted model folder: %v", err))
		return result
	}
	bound, err := os.Lstat(modelRoot)
	if err != nil || !bound.IsDir() || bound.Mode()&os.ModeSymlink != 0 || !os.SameFile(admittedInfo, bound) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("refuse to prune %s: the admitted model folder changed", modelRoot))
		return result
	}
	checked := map[string]bool{}
	for _, name := range removed {
		abs, err := filepath.Abs(filepath.Clean(name))
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("inspect %s: %v", name, err))
			continue
		}
		if !pathWithin(modelRoot, abs) {
			continue
		}
		result.merge(pruneEmptyAncestorDirs(ctx, admitted, modelRoot, filepath.Dir(abs), modelRoot, protected, admission, checked, parentIdentities))
	}
	result.finish()
	return result
}

// RemoveEmptyModelRoot removes modelRoot when it still is the directory
// expected and is completely empty, under admission. The caller must have
// closed any open handle on modelRoot first: Windows refuses to remove a
// directory while a handle without delete sharing is open. Nothing above
// modelRoot is removed.
func RemoveEmptyModelRoot(ctx context.Context, admission TreeRemovalAdmission, modelRoot string, expected os.FileInfo, manifestRepoID string, protectedRoots ...string) ModelTreePruneResult {
	result := ModelTreePruneResult{}
	if expected == nil {
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}
	modelRoot, err := filepath.Abs(filepath.Clean(modelRoot))
	if err != nil {
		result.Warnings = append(result.Warnings, "model folder path could not be resolved: "+err.Error())
		return result
	}
	protected, ok := normalizedProtectedRoots(protectedRoots)
	if !ok {
		result.Warnings = append(result.Warnings, "empty-directory pruning skipped: a configured local root could not be resolved")
		return result
	}
	parent, err := os.OpenRoot(filepath.Dir(modelRoot))
	if err != nil {
		if !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings, fmt.Sprintf("open %s: %v", filepath.Dir(modelRoot), err))
		}
		return result
	}
	defer parent.Close()
	result.merge(removeModelRoot(ctx, parent, filepath.Base(modelRoot), expected, manifestRepoID, admission, protected))
	result.finish()
	return result
}
