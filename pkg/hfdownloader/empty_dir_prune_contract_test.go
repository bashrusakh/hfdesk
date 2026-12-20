// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writePruneFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func requirePruneGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived pruning, stat err=%v", path, err)
		}
	}
}

func requirePruneKept(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("%s was removed by pruning: %v", path, err)
		}
	}
}

func pruneSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// pruneNestedFixture creates a repository with one nested snapshot entry, its
// blob and its friendly projection.
func pruneNestedFixture(t *testing.T) (*RepoDir, string, string, string) {
	t.Helper()
	cache := NewHFCache(selectedDeleteCacheRoot(t))
	repo, err := cache.Repo("owner/model", RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	blob := repo.BlobPath("blob-a")
	writePruneFile(t, blob, "payload")
	snapshot := filepath.Join(repo.SnapshotsDir(), "version-a", "nested", "deep", "model-Q4_K_M.gguf")
	pruneSymlink(t, blob, snapshot)
	friendly := filepath.Join(repo.FriendlyPath(), "nested", "deep", "model-Q4_K_M.gguf")
	pruneSymlink(t, snapshot, friendly)
	return repo, blob, snapshot, friendly
}

func deleteNestedSelection(t *testing.T, repo *RepoDir) SelectedGGUFDeleteResult {
	t.Helper()
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "nested/deep/model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(result.Errors) != 0 || !result.Attempted {
		t.Fatalf("selected deletion did not complete: %+v", result)
	}
	return result
}

// The HF structural layout survives a prune: the repository directory,
// snapshots/, blobs/, refs/ and the snapshot commit directory are never
// removed. Only the emptied friendly-view model directory goes.
func TestPruneSelectedGGUFChainsKeepsHFStructuralLayout(t *testing.T) {
	repo, blob, snapshot, friendly := selectedDeleteFixture(t)
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(result.Errors) != 0 || !result.Attempted {
		t.Fatalf("selected deletion did not complete: %+v", result)
	}
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, blob, friendly)
	requirePruneKept(t, filepath.Dir(snapshot), repo.SnapshotsDir(), repo.BlobsDir(), repo.RefsDir(), repo.Path(), repo.cache.HubDir())
}

// Only the friendly-view chain is pruned; the snapshot commit directory and
// its chain are structural and survive.
func TestPruneSelectedGGUFChainsPrunesFriendlyChainsOnly(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	result := deleteNestedSelection(t, repo)
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t,
		filepath.Join(repo.FriendlyPath(), "nested"),
		repo.FriendlyPath())
	requirePruneKept(t,
		filepath.Join(repo.SnapshotsDir(), "version-a", "nested"),
		filepath.Join(repo.SnapshotsDir(), "version-a"),
		repo.SnapshotsDir(), repo.BlobsDir(), repo.RefsDir(), repo.Path(),
		filepath.Dir(repo.FriendlyPath()), repo.cache.ModelsDir())
}

// Any content, and any symlink, keeps its directory: the prune never follows
// or removes a link and never removes a directory holding something.
func TestPruneSelectedGGUFChainsKeepsContentAndSymlinks(t *testing.T) {
	repo, blob, _, _ := pruneNestedFixture(t)
	nested := filepath.Join(repo.SnapshotsDir(), "version-a", "nested")
	writePruneFile(t, filepath.Join(nested, "keep.txt"), "content")
	otherBlob := repo.BlobPath("blob-other")
	writePruneFile(t, otherBlob, "other payload")
	alias := filepath.Join(nested, "alias")
	pruneSymlink(t, otherBlob, alias)
	friendlyNested := filepath.Join(repo.FriendlyPath(), "nested")
	writePruneFile(t, filepath.Join(friendlyNested, "keep.txt"), "content")
	result := deleteNestedSelection(t, repo)
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, blob)
	requirePruneKept(t, nested, alias, otherBlob, filepath.Join(nested, "keep.txt"), friendlyNested, filepath.Join(friendlyNested, "keep.txt"))
}

// A configured local root is a whole protected subtree: the chain stops at it
// even when it is completely empty, and nothing inside it is removed.
func TestPruneSelectedGGUFChainsKeepsProtectedSubtree(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	protectedSnapshot := filepath.Join(repo.SnapshotsDir(), "version-a", "nested")
	protectedFriendly := filepath.Join(repo.FriendlyPath(), "nested")
	result := deleteNestedSelection(t, repo)
	prune := repo.PruneSelectedGGUFChains(context.Background(), result, protectedSnapshot, protectedFriendly)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneKept(t, protectedSnapshot, protectedFriendly,
		filepath.Join(protectedSnapshot, "deep"), filepath.Join(protectedFriendly, "deep"), repo.FriendlyPath())
}

// The app-owned friendly-view manifest is content: it keeps the model
// directory even when it was the only other tenant.
// The app-owned manifest of this repository is removed with the emptied model
// directory (the accepted product decision); the HF layout stays untouched.
func TestPruneSelectedGGUFChainsRemovesOwnedManifestWithModelDir(t *testing.T) {
	repo, _, _, _ := selectedDeleteFixture(t)
	manifest := &DownloadManifest{Version: "1.0", Type: "model", Repo: "owner/model", Branch: "main", Commit: "version-a"}
	if _, err := manifest.Write(repo.FriendlyPath()); err != nil {
		t.Fatal(err)
	}
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(result.Errors) != 0 {
		t.Fatalf("selected deletion errors: %v", result.Errors)
	}
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, repo.FriendlyPath(), filepath.Join(repo.FriendlyPath(), ManifestFilename))
	requirePruneKept(t, repo.Path(), repo.SnapshotsDir(), repo.BlobsDir(), repo.RefsDir(),
		filepath.Join(repo.SnapshotsDir(), "version-a"))
}

// Anything but the exactly verified manifest keeps the model directory: a
// foreign file, or a manifest describing another repository.
func TestPruneSelectedGGUFChainsKeepsUnownedManifestContent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   string
		extra  string
		remove bool
	}{
		{name: "foreign file beside the manifest", repo: "owner/model", extra: "README.md"},
		{name: "manifest of another repository", repo: "other/model"},
		{name: "unparseable manifest", repo: "owner/model", extra: "unparseable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _, _ := selectedDeleteFixture(t)
			manifestPath := filepath.Join(repo.FriendlyPath(), ManifestFilename)
			if tc.extra == "unparseable" {
				writePruneFile(t, manifestPath, "invalid: [yaml")
			} else {
				manifest := &DownloadManifest{Version: "1.0", Type: "model", Repo: tc.repo, Branch: "main", Commit: "version-a"}
				if _, err := manifest.Write(repo.FriendlyPath()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.extra != "" && tc.extra != "unparseable" {
				writePruneFile(t, filepath.Join(repo.FriendlyPath(), tc.extra), "foreign")
			}
			result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
			if tc.extra != "unparseable" && len(result.Errors) != 0 {
				t.Fatalf("selected deletion errors: %v", result.Errors)
			}
			_ = repo.PruneSelectedGGUFChains(context.Background(), result)
			requirePruneKept(t, repo.FriendlyPath(), manifestPath)
		})
	}
}

// A failing manifest removal keeps the directory and is reported, never
// failing the deletion.
func TestPruneSelectedGGUFChainsReportsManifestRemovalFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permission denial is not reliable on Windows or as root")
	}
	repo, _, _, _ := selectedDeleteFixture(t)
	manifest := &DownloadManifest{Version: "1.0", Type: "model", Repo: "owner/model", Branch: "main", Commit: "version-a"}
	if _, err := manifest.Write(repo.FriendlyPath()); err != nil {
		t.Fatal(err)
	}
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(result.Errors) != 0 {
		t.Fatalf("selected deletion errors: %v", result.Errors)
	}
	if err := os.Chmod(repo.FriendlyPath(), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(repo.FriendlyPath(), 0o755); err != nil {
			t.Errorf("restore friendly permissions: %v", err)
		}
	})
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) == 0 {
		t.Fatal("a failed manifest removal was not reported")
	}
	requirePruneKept(t, repo.FriendlyPath(), filepath.Join(repo.FriendlyPath(), ManifestFilename))
}

// Refs are never removed by the prune, not even one naming a snapshot that is
// gone, and the structural roots survive.
func TestPruneSelectedGGUFChainsKeepsRefsAndStructuralRoots(t *testing.T) {
	repo, blob, snapshot, _ := selectedDeleteFixture(t)
	if err := repo.WriteRef("main", "version-a"); err != nil {
		t.Fatal(err)
	}
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(result.Errors) != 0 {
		t.Fatalf("selected deletion errors: %v", result.Errors)
	}
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, blob)
	requirePruneKept(t, filepath.Join(repo.RefsDir(), "main"), repo.RefsDir(), repo.BlobsDir(),
		filepath.Dir(snapshot), repo.SnapshotsDir(), repo.Path())
}

// Only the chains of the actually removed entries are pruned: a foreign empty
// directory that is not on one survives.
func TestPruneSelectedGGUFChainsOnlyPrunesRemovedEntries(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	foreign := filepath.Join(repo.FriendlyPath(), "foreign-empty")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	result := deleteNestedSelection(t, repo)
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneKept(t, foreign, filepath.Join(repo.SnapshotsDir(), "version-a", "nested"))
	requirePruneGone(t, filepath.Join(repo.FriendlyPath(), "nested"))
}

// A copy-fallback snapshot entry shares no file with the blob, so the first
// deletion legitimately removes the blob. The structural directories must
// survive for the second selected deletion to keep working.
func TestPruneSelectedGGUFChainsTwoSuccessiveDeletesShareBlob(t *testing.T) {
	cache := NewHFCache(selectedDeleteCacheRoot(t))
	repo, err := cache.Repo("owner/model", RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	blob := repo.BlobPath("blob-shared")
	writePruneFile(t, blob, "shared payload")
	first := filepath.Join(repo.SnapshotsDir(), "version-a", "model-Q4_K_M.gguf")
	pruneSymlink(t, blob, first)
	second := filepath.Join(repo.SnapshotsDir(), "version-b", "model-Q4_K_M.gguf")
	writePruneFile(t, second, "shared payload")

	firstResult := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-a"}}})
	if len(firstResult.Errors) != 0 {
		t.Fatalf("first selected deletion errors: %v", firstResult.Errors)
	}
	requirePruneGone(t, blob)
	prune := repo.PruneSelectedGGUFChains(context.Background(), firstResult)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	secondResult := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "model-Q4_K_M.gguf", Versions: []string{"version-b"}}})
	if len(secondResult.Errors) != 0 {
		t.Fatalf("second selected deletion must still work after pruning: %v", secondResult.Errors)
	}
	requirePruneGone(t, second)
}

// The ref and its snapshot directory survive the prune, so sync/repair can
// still restore an unselected manifest entry that the removed snapshot used to
// address.
func TestPruneSelectedGGUFChainsPreservesRefForRepair(t *testing.T) {
	cache := NewHFCache(selectedDeleteCacheRoot(t))
	repo, err := cache.Repo("owner/model", RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	const commit = "version-a"
	writePruneFile(t, filepath.Join(repo.SnapshotsDir(), "version-b", "other.gguf"), "other snapshot")
	retained := strings.Repeat("b", 64)
	writePruneFile(t, repo.BlobPath(retained), "retained payload")
	writePruneFile(t, filepath.Join(repo.SnapshotsDir(), commit, "selected.gguf"), "selected payload")
	if err := repo.WriteRef("main", commit); err != nil {
		t.Fatal(err)
	}
	manifest := &DownloadManifest{
		Version: "1.0", Type: "model", Repo: "owner/model", Branch: "main", Commit: commit,
		Files: []ManifestFile{{Name: "unselected.gguf", Blob: "blobs/" + retained, Size: int64(len("retained payload"))}},
	}
	if _, err := manifest.Write(repo.FriendlyPath()); err != nil {
		t.Fatal(err)
	}
	result := repo.DeleteSelectedGGUF([]SelectedGGUFEntry{{Path: "selected.gguf", Versions: []string{commit}}})
	if len(result.Errors) != 0 {
		t.Fatalf("selected deletion errors: %v", result.Errors)
	}
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneKept(t, filepath.Join(repo.SnapshotsDir(), commit), filepath.Join(repo.RefsDir(), "main"))
	syncResult, err := cache.Sync(SyncOptions{})
	if err != nil {
		t.Fatalf("sync after prune: %v", err)
	}
	if len(syncResult.Errors) != 0 {
		t.Fatalf("sync errors after prune: %v", syncResult.Errors)
	}
	if _, err := os.Lstat(filepath.Join(repo.SnapshotsDir(), commit, "unselected.gguf")); err != nil {
		t.Fatalf("repair did not restore the manifest entry the surviving ref addresses: %v", err)
	}
}

// Protection compares filesystem identity, not only spelling: a directory
// alias of a protected path is still protected, and an unrelated path is not.
func TestPruneProtectionUsesFilesystemIdentity(t *testing.T) {
	base := t.TempDir()
	model := filepath.Join(base, "owner", "model")
	if err := os.MkdirAll(filepath.Join(model, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(base, "inside-alias")
	pruneSymlink(t, filepath.Join(model, "sub"), inside)
	above := filepath.Join(base, "above-alias")
	pruneSymlink(t, filepath.Join(base, "owner"), above)
	for _, alias := range []string{inside, above} {
		if !protectedPathOverlap(model, []string{alias}) {
			t.Errorf("directory alias %s of a protected path was not protected", alias)
		}
	}
	unrelated := filepath.Join(base, "unrelated")
	if err := os.MkdirAll(unrelated, 0o755); err != nil {
		t.Fatal(err)
	}
	if protectedPathOverlap(model, []string{unrelated}) {
		t.Fatal("an unrelated directory was treated as protected")
	}
}

// The remove primitive has rmdir semantics: a regular file is never unlinked
// and a non-empty directory is refused. A symlink is never unlinked either on
// Unix; Windows RemoveDirectory does remove a directory link itself, which is
// covered by its documented platform behavior instead.
func TestRemoveEmptyDirAtNeverUnlinksNonDirectory(t *testing.T) {
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	file := filepath.Join(base, "file")
	writePruneFile(t, file, "payload")
	if err := removeEmptyDirAt(root, "file"); err == nil {
		t.Fatal("rmdir semantics removed a regular file")
	}
	requirePruneKept(t, file)
	nonEmpty := filepath.Join(base, "non-empty")
	writePruneFile(t, filepath.Join(nonEmpty, "child"), "content")
	if err := removeEmptyDirAt(root, "non-empty"); err == nil {
		t.Fatal("rmdir semantics removed a non-empty directory")
	}
	requirePruneKept(t, nonEmpty, filepath.Join(nonEmpty, "child"))
	empty := filepath.Join(base, "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeEmptyDirAt(root, "empty"); err != nil {
		t.Fatalf("rmdir semantics refused an empty directory: %v", err)
	}
	requirePruneGone(t, empty)
}

// A non-directory swapped in between the identity check and the isolation
// rename is never unlinked: the replacement survives.
func TestPruneSelectedGGUFChainsNeverUnlinksSwappedNonDirectory(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	swapped := filepath.Join(repo.FriendlyPath(), "nested", "deep")
	result := deleteNestedSelection(t, repo)
	pruneBeforeRemoveHook = func(dir string) {
		if filepath.Clean(dir) != filepath.Clean(swapped) {
			return
		}
		if err := os.Remove(swapped); err != nil {
			t.Errorf("fixture could not empty the chain directory: %v", err)
			return
		}
		if err := os.WriteFile(swapped, []byte("replacement"), 0o644); err != nil {
			t.Errorf("fixture could not install the replacement: %v", err)
		}
	}
	t.Cleanup(func() { pruneBeforeRemoveHook = nil })
	prune := repo.PruneSelectedGGUFChains(context.Background(), result)
	for _, removed := range prune.Removed {
		if filepath.Clean(removed) == filepath.Clean(swapped) {
			t.Fatal("a swapped non-directory was reported as removed")
		}
	}
	if got, err := os.ReadFile(swapped); err != nil || string(got) != "replacement" {
		t.Fatalf("the replacement non-directory was unlinked: content=%q err=%v", got, err)
	}
}

// The removal is bound to the expected identity: a different directory at the
// same name is never removed.
func TestRemoveVerifiedDirRejectsReplacedDirectory(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	candidate := filepath.Join(dir, "candidate")
	other := filepath.Join(dir, "other")
	for _, name := range []string{candidate, other} {
		if err := os.MkdirAll(name, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.Lstat(other)
	if err != nil {
		t.Fatal(err)
	}
	removed, warning := removeVerifiedDir(context.Background(), root, "candidate", expected, nil)
	if removed || warning != "" {
		t.Fatalf("a replaced directory was handled as the expected one: removed=%v warning=%q", removed, warning)
	}
	requirePruneKept(t, candidate, other)
}

// The flat local prune removes an emptied model folder and stops at the
// configured source root above it.
func TestPruneEmptyLocalChainsRemovesEmptiedModelFolder(t *testing.T) {
	mustOwnershipLocks(t)
	admission, err := OpenFlatAdmission(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	member := filepath.Join(model, "nested", "model-Q4_K_M.gguf")
	writePruneFile(t, member, "gguf")
	admitted, err := os.OpenRoot(model)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	if err := os.Remove(member); err != nil {
		t.Fatal(err)
	}
	prune := PruneEmptyLocalChains(context.Background(), admission, admitted, model, []string{member}, nil)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, filepath.Join(model, "nested"))
	requirePruneKept(t, model)
	bound, err := admitted.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if err := admitted.Close(); err != nil {
		t.Fatal(err)
	}
	prune = RemoveEmptyModelRoot(context.Background(), admission, model, bound, "")
	if len(prune.Warnings) != 0 {
		t.Fatalf("model folder removal reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, model)
	requirePruneKept(t, filepath.Join(root, "owner"), root)
}

// Content and a protected configured root keep the model folder, and a foreign
// empty directory off the removed chain is never pruned.
func TestPruneEmptyLocalChainsKeepsContentAndProtectedRoots(t *testing.T) {
	mustOwnershipLocks(t)
	admission, err := OpenFlatAdmission(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	member := filepath.Join(model, "nested", "model-Q4_K_M.gguf")
	writePruneFile(t, member, "gguf")
	weight := filepath.Join(model, "keep.gguf")
	writePruneFile(t, weight, "kept")
	foreign := filepath.Join(model, "foreign-empty")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(model, "configured-root")
	if err := os.MkdirAll(protected, 0o755); err != nil {
		t.Fatal(err)
	}
	admitted, err := os.OpenRoot(model)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	if err := os.Remove(member); err != nil {
		t.Fatal(err)
	}
	prune := PruneEmptyLocalChains(context.Background(), admission, admitted, model, []string{member}, nil, protected)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, filepath.Join(model, "nested"))
	requirePruneKept(t, weight, protected, foreign, model)
}

// A live writer admission in the model tree refuses the per-candidate tree
// admission, so the folder survives.
func TestPruneEmptyLocalChainsRefusesLiveWriter(t *testing.T) {
	mustOwnershipLocks(t)
	admission, err := OpenFlatAdmission(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	member := filepath.Join(model, "nested", "model-Q4_K_M.gguf")
	writePruneFile(t, member, "gguf")
	admitted, err := os.OpenRoot(model)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	writerRelease, err := admission.AdmitFileWrites(context.Background(), []string{filepath.Join(model, "nested", "writer.gguf")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(member); err != nil {
		t.Fatal(err)
	}
	prune := PruneEmptyLocalChains(context.Background(), admission, admitted, model, []string{member}, nil)
	if len(prune.Warnings) == 0 {
		t.Fatal("a live writer admission did not refuse the prune")
	}
	requirePruneKept(t, model, filepath.Join(model, "nested"))
	writerRelease()
}

// A reappeared name is never overwritten by a restore: the isolated entry is
// kept and reported instead.
func TestRestoreIsolatedDirNeverOverwrites(t *testing.T) {
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const isolated = ".hfdesk-prune-test"
	if err := os.MkdirAll(filepath.Join(base, isolated), 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(base, "candidate")
	if err := os.MkdirAll(name, 0o755); err != nil {
		t.Fatal(err)
	}
	warning := restoreIsolatedDir(root, "candidate", isolated)
	if warning == "" || !strings.Contains(warning, filepath.Join(base, isolated)) {
		t.Fatalf("a kept isolated entry was not reported: %q", warning)
	}
	requirePruneKept(t, name, filepath.Join(base, isolated))
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if warning := restoreIsolatedDir(root, "candidate", isolated); warning != "" {
		t.Fatalf("restore into a vacant name failed: %q", warning)
	}
	requirePruneKept(t, name)
	requirePruneGone(t, filepath.Join(base, isolated))
}

// A symlink at an intermediate component is refused instead of being followed
// into a sibling model's tree.
func TestOpenVerifiedDirPathRefusesIntermediateSymlink(t *testing.T) {
	base := t.TempDir()
	owner := filepath.Join(base, "owner")
	model := filepath.Join(owner, "model")
	sibling := filepath.Join(owner, "sibling")
	for _, dir := range []string{model, filepath.Join(sibling, "sub")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pruneSymlink(t, sibling, filepath.Join(model, "nested"))
	root, err := os.OpenRoot(owner)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if dir, owned, warning := openVerifiedDirPath(root, filepath.Join("model", "nested")); dir != nil || warning != "" {
		if dir != nil && owned {
			dir.Close()
		}
		t.Fatalf("an intermediate symlink was followed: dir=%v warning=%q", dir, warning)
	}
	realDir := filepath.Join(model, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, owned, warning := openVerifiedDirPath(root, filepath.Join("model", "real"))
	if dir == nil || warning != "" {
		t.Fatalf("a real directory path was refused: dir=%v warning=%q", dir, warning)
	}
	if owned {
		dir.Close()
	}
}

// A configured root equal to the friendly model directory protects the whole
// subtree: nothing in it is removed.
func TestPruneSelectedGGUFChainsKeepsProtectedModelRoot(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	result := deleteNestedSelection(t, repo)
	prune := repo.PruneSelectedGGUFChains(context.Background(), result, repo.FriendlyPath())
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneKept(t, repo.FriendlyPath(),
		filepath.Join(repo.FriendlyPath(), "nested"),
		filepath.Join(repo.FriendlyPath(), "nested", "deep"))
}

// A symlinked refs tree is never entered: the prune does not touch refs at all,
// so the link and the empty directories in its target survive.
func TestPruneSelectedGGUFChainsNeverFollowsSymlinkedRefsRoot(t *testing.T) {
	outside := t.TempDir()
	outsideEmpty := filepath.Join(outside, "empty-sub")
	if err := os.MkdirAll(outsideEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, _, _, _ := pruneNestedFixture(t)
	if err := os.Remove(repo.RefsDir()); err != nil {
		t.Fatal(err)
	}
	pruneSymlink(t, outside, repo.RefsDir())
	result := deleteNestedSelection(t, repo)
	_ = repo.PruneSelectedGGUFChains(context.Background(), result)
	if info, err := os.Lstat(repo.RefsDir()); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("refs symlink changed: info=%v err=%v", info, err)
	}
	requirePruneKept(t, outsideEmpty)
}

// RemoveEmptyModelRoot removes only the expected, empty directory; a
// different directory at the same path survives.
func TestRemoveEmptyModelRootRejectsReplacedDirectory(t *testing.T) {
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	other := filepath.Join(root, "owner", "other")
	for _, dir := range []string{model, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.Lstat(other)
	if err != nil {
		t.Fatal(err)
	}
	prune := RemoveEmptyModelRoot(context.Background(), nil, model, expected, "")
	if len(prune.Warnings) != 0 {
		t.Fatalf("replacement removal reported failures: %v", prune.Warnings)
	}
	requirePruneKept(t, model, other)
}

// A candidate directory carrying an expected identity from the unlink time is
// kept when the current directory is a replacement.
func TestPruneEmptyLocalChainsKeepsReplacedParentIdentity(t *testing.T) {
	mustOwnershipLocks(t)
	admission, err := OpenFlatAdmission(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	member := filepath.Join(model, "nested", "model-Q4_K_M.gguf")
	writePruneFile(t, member, "gguf")
	other := filepath.Join(model, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	replacement, err := os.Lstat(other)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := os.OpenRoot(model)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	if err := os.Remove(member); err != nil {
		t.Fatal(err)
	}
	prune := PruneEmptyLocalChains(context.Background(), admission, admitted, model, []string{member},
		map[string]os.FileInfo{filepath.Join(model, "nested"): replacement})
	if len(prune.Removed) != 0 {
		t.Fatalf("a replaced parent was pruned: %v", prune.Removed)
	}
	requirePruneKept(t, filepath.Join(model, "nested"), model)
}

// A canceled request context stops the prune before any removal.
func TestPruneSelectedGGUFChainsHonorsCanceledContext(t *testing.T) {
	repo, _, _, _ := pruneNestedFixture(t)
	result := deleteNestedSelection(t, repo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prune := repo.PruneSelectedGGUFChains(ctx, result)
	if len(prune.Warnings) == 0 {
		t.Fatal("a canceled context was not reported")
	}
	requirePruneKept(t, filepath.Join(repo.FriendlyPath(), "nested", "deep"), repo.FriendlyPath())
}

// The "kept" memo is invalidated by a removal below it: two chains meeting at
// a shared ancestor remove that ancestor on the second chain instead of
// stopping at the first chain's memo.
func TestPruneEmptyLocalChainsInvalidatesMemoAfterRemoval(t *testing.T) {
	mustOwnershipLocks(t)
	admission, err := OpenFlatAdmission(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	model := filepath.Join(root, "owner", "model")
	first := filepath.Join(model, "a", "b", "first.gguf")
	second := filepath.Join(model, "a", "c", "second.gguf")
	writePruneFile(t, first, "gguf")
	writePruneFile(t, second, "gguf")
	admitted, err := os.OpenRoot(model)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	for _, member := range []string{first, second} {
		if err := os.Remove(member); err != nil {
			t.Fatal(err)
		}
	}
	prune := PruneEmptyLocalChains(context.Background(), admission, admitted, model, []string{first, second}, nil)
	if len(prune.Warnings) != 0 {
		t.Fatalf("empty pruning reported failures: %v", prune.Warnings)
	}
	requirePruneGone(t, filepath.Join(model, "a"))
	requirePruneKept(t, model)
}

// observingTreeAdmission records whether the tree admission was requested
// while the lone manifest was still present.
type observingTreeAdmission struct {
	t        *testing.T
	manifest string
	err      error
	called   bool
}

func (o *observingTreeAdmission) AdmitTreeRemoval(context.Context, string) (func(), error) {
	o.called = true
	if _, err := os.Lstat(o.manifest); err != nil {
		o.t.Errorf("manifest was unlinked before the tree admission: %v", err)
	}
	if o.err != nil {
		return nil, o.err
	}
	return func() {}, nil
}

// The tree admission is taken before the lone manifest is unlinked: while it is
// held the manifest is still present, and a refusal keeps both.
func TestRemoveEmptyModelRootHoldsAdmissionBeforeManifestRemoval(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "admission granted"},
		{name: "admission refused", err: errors.New("live writer owns the tree")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			model := filepath.Join(root, "owner", "model")
			if err := os.MkdirAll(model, 0o755); err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(model, ManifestFilename)
			manifest := &DownloadManifest{Version: "1.0", Type: "model", Repo: "owner/model", Branch: "main", Commit: "commit"}
			if _, err := manifest.Write(model); err != nil {
				t.Fatal(err)
			}
			expected, err := os.Lstat(model)
			if err != nil {
				t.Fatal(err)
			}
			admission := &observingTreeAdmission{t: t, manifest: manifestPath, err: tc.err}
			prune := RemoveEmptyModelRoot(context.Background(), admission, model, expected, "owner/model")
			if !admission.called {
				t.Fatal("the tree admission was not requested")
			}
			if tc.err != nil {
				if len(prune.Warnings) == 0 || !strings.Contains(prune.Warnings[0], tc.err.Error()) {
					t.Fatalf("refused admission was not reported: %v", prune.Warnings)
				}
				requirePruneKept(t, model, manifestPath)
				return
			}
			requirePruneGone(t, model, manifestPath)
		})
	}
}

// The reopened manifest directory is bound to the identity observed before:
// a swapped link cannot redirect the manifest removal into a sibling.
func TestRemoveOwnedManifestBindsDirectoryIdentity(t *testing.T) {
	base := t.TempDir()
	parent, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	model := filepath.Join(base, "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	expected, err := os.Lstat(model)
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(base, "sibling")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := &DownloadManifest{Version: "1.0", Type: "model", Repo: "owner/model", Branch: "main", Commit: "commit"}
	if _, err := manifest.Write(sibling); err != nil {
		t.Fatal(err)
	}
	// Redirect the model name at a sibling holding an owned manifest after the
	// identity was observed.
	if err := os.Remove(model); err != nil {
		t.Fatal(err)
	}
	pruneSymlink(t, "sibling", model)
	removed, warning := removeOwnedManifestIfOnlyEntry(parent, "model", expected, "owner/model")
	if removed || warning != "" {
		t.Fatalf("manifest of the redirected sibling was handled: removed=%v warning=%q", removed, warning)
	}
	if _, err := os.Lstat(filepath.Join(sibling, ManifestFilename)); err != nil {
		t.Fatalf("sibling manifest was removed through the swapped link: %v", err)
	}
}
