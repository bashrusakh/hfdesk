// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

// storeTestFile places one payload through the real cache store and returns it.
func storeTestFile(t *testing.T, rd *hfdownloader.RepoDir, name, version, contents string) *hfdownloader.StoreFileResult {
	t.Helper()
	temp := filepath.Join(t.TempDir(), "download")
	if err := os.WriteFile(temp, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	stored, err := rd.StoreDownloadedFile(temp, name, version, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// Deleting the last selected HF entry removes the emptied friendly-view model
// directory, while the HF structural layout is never pruned.
func TestSelectedHFDeletePrunesFriendlyModelDirOnly(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "nested/model-Q4_K_M.gguf", "version-a", "gguf")
	if err := rd.WriteRef("main", "version-a"); err != nil {
		t.Fatal(err)
	}
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(rd.FriendlyPath()); !os.IsNotExist(err) {
		t.Errorf("emptied friendly model directory remains: %v", err)
	}
	for _, kept := range []string{
		rd.Path(), rd.SnapshotsDir(), rd.BlobsDir(), rd.RefsDir(),
		filepath.Join(rd.SnapshotsDir(), "version-a"),
		filepath.Join(cacheRoot, "models", "owner"), filepath.Join(cacheRoot, "hub"), cacheRoot,
	} {
		if info, err := os.Lstat(kept); err != nil || !info.IsDir() {
			t.Errorf("boundary %s must survive as a real directory: info=%v err=%v", kept, info, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(rd.RefsDir(), "main")); err != nil {
		t.Errorf("ref file was pruned: %v", err)
	}
}

// A configured local root on the pruned friendly chain is a boundary: the
// chain stops at it and the friendly model directory survives.
func TestSelectedHFDeletePruneKeepsConfiguredDescendantRoot(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "nested/model-Q4_K_M.gguf", "version-a", "gguf")
	configured := filepath.Join(rd.FriendlyPath(), "missing-root")
	s.configMu.Lock()
	s.config.LocalScanDirs = []string{configured}
	s.configMu.Unlock()
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(rd.FriendlyPath(), "nested")); !os.IsNotExist(err) {
		t.Errorf("emptied friendly chain remains: %v", err)
	}
	if info, err := os.Lstat(rd.FriendlyPath()); err != nil || !info.IsDir() {
		t.Errorf("friendly model directory holding a configured boundary was pruned: info=%v err=%v", info, err)
	}
}

// A configured root equal to the model root protects everything inside it, and
// configured roots under blobs/ or refs/ are never removed either.
func TestSelectedHFDeletePruneKeepsConfiguredRootAnywhereInRepo(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "nested/model-Q4_K_M.gguf", "version-a", "gguf")
	protectedBlobs := filepath.Join(rd.BlobsDir(), "configured-root")
	protectedRefs := filepath.Join(rd.RefsDir(), "configured-root")
	for _, dir := range []string{protectedBlobs, protectedRefs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	foreign := filepath.Join(protectedRefs, "README")
	if err := os.WriteFile(foreign, []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.configMu.Lock()
	s.config.LocalScanDirs = []string{protectedBlobs, protectedRefs}
	s.configMu.Unlock()
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	for _, kept := range []string{protectedBlobs, protectedRefs, foreign, rd.Path()} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("configured root content %s was removed: %v", kept, err)
		}
	}

	// The snapshot structure is never pruned, so every configured root inside
	// it is untouched by construction.
	for _, kept := range []string{rd.SnapshotsDir(), filepath.Join(rd.SnapshotsDir(), "version-a")} {
		if info, err := os.Lstat(kept); err != nil || !info.IsDir() {
			t.Errorf("HF structural directory %s was removed: info=%v err=%v", kept, info, err)
		}
	}
}

// A configured root that contains the model tree does not disable pruning: the
// prune never walks above the model roots, so it cannot remove that root.
func TestSelectedHFDeletePrunesWhenConfiguredRootContainsModelTree(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot, LocalDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "nested/model-Q4_K_M.gguf", "version-a", "gguf")
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(rd.FriendlyPath()); !os.IsNotExist(err) {
		t.Errorf("emptied friendly model directory remains: %v", err)
	}
	if info, err := os.Lstat(cacheRoot); err != nil || !info.IsDir() {
		t.Errorf("configured root containing the model tree must survive: info=%v err=%v", info, err)
	}
}

// Content that survived the selected deletion keeps its directory and every
// ancestor: a friendly file, a snapshot entry and a ref all stay.
func TestSelectedHFDeleteKeepsModelTreesWithRemainingContent(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "model-Q4_K_M.gguf", "version-a", "gguf")
	readme := filepath.Join(rd.FriendlyPath(), "README.md")
	if err := os.WriteFile(readme, []byte("ordinary friendly file"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(rd.SnapshotsDir(), "version-a", "config.json")
	if err := os.WriteFile(config, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rd.WriteRef("main", "version-a"); err != nil {
		t.Fatal(err)
	}
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	for _, kept := range []string{readme, config, filepath.Join(rd.RefsDir(), "main"), rd.Path(), rd.FriendlyPath()} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("retained content %s was pruned: %v", kept, err)
		}
	}
}

// Deleting the last selected local entry removes the emptied model folder but
// not the configured source root or its owner directory.
func TestSelectedLocalDeletePrunesEmptiedModelFolder(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, filepath.Join(repoDir, "nested"), "model-Q4_K_M.gguf")
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(repoDir); !os.IsNotExist(err) {
		t.Errorf("emptied model folder remains: %v", err)
	}
	for _, kept := range []string{filepath.Join(root, "owner"), root} {
		if info, err := os.Lstat(kept); err != nil || !info.IsDir() {
			t.Errorf("configured boundary %s must survive: info=%v err=%v", kept, info, err)
		}
	}
}

// A local model folder holding foreign content survives; only the emptied
// selected-file directory is pruned.
func TestSelectedLocalDeleteKeepsModelFolderWithForeignContent(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, filepath.Join(repoDir, "nested"), "model-Q4_K_M.gguf")
	readme := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(readme, []byte("user content"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(repoDir, "nested")); !os.IsNotExist(err) {
		t.Errorf("emptied selected-file directory remains: %v", err)
	}
	if got, err := os.ReadFile(readme); err != nil || string(got) != "user content" {
		t.Errorf("foreign content changed: content=%q err=%v", got, err)
	}
	if info, err := os.Lstat(repoDir); err != nil || !info.IsDir() {
		t.Errorf("model folder with foreign content was removed: info=%v err=%v", info, err)
	}
}

// A configured local root nested in the model folder is a boundary: it and its
// content survive while the emptied chain below it is pruned.
func TestSelectedLocalDeletePruneKeepsConfiguredDescendantRoot(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, repoDir, "model-Q4_K_M.gguf")
	descendant := filepath.Join(repoDir, "configured-root")
	if err := os.MkdirAll(descendant, 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(descendant, "README")
	if err := os.WriteFile(foreign, []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root, descendant}})
	body := selectedGroupRequest(t, s, "owner/model", root, "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	for _, kept := range []string{descendant, foreign, repoDir} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("configured descendant subtree %s was removed: %v", kept, err)
		}
	}
}

// A configured boundary that does not exist yet still keeps the model folder
// that contains it: removing the folder would remove the configured path.
func TestSelectedLocalDeletePruneKeepsMissingConfiguredBoundary(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, repoDir, "model-Q4_K_M.gguf")
	missing := filepath.Join(repoDir, "configured-missing")
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root, missing}})
	body := selectedGroupRequest(t, s, "owner/model", root, "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if info, err := os.Lstat(repoDir); err != nil || !info.IsDir() {
		t.Errorf("model folder holding a configured boundary path was pruned: info=%v err=%v", info, err)
	}
}

// A live writer admission in the model folder refuses the local prune: the
// folder survives and nothing the writer owns is disturbed.
func TestSelectedLocalDeletePruneRefusesLiveWriter(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, filepath.Join(repoDir, "nested"), "model-Q4_K_M.gguf")
	writerPath := filepath.Join(repoDir, "sibling-Q5_K_M.gguf")
	admission, err := hfdownloader.OpenFlatAdmission(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	writerRelease, err := admission.AdmitFileWrites(context.Background(), []string{writerPath})
	if err != nil {
		t.Fatal(err)
	}
	defer writerRelease()
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "nested/model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(repoDir, "nested", "model-Q4_K_M.gguf")); !os.IsNotExist(err) {
		t.Errorf("selected file remains: %v", err)
	}
	if info, err := os.Lstat(repoDir); err != nil || !info.IsDir() {
		t.Errorf("model folder under a live writer admission was pruned: info=%v err=%v", info, err)
	}
}

// A partial (207) deletion keeps the failed member and its directory.
func TestSelectedLocalDeletePartialKeepsFailedMemberDirectory(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	groupDir := filepath.Join(repoDir, "split")
	names := []string{"model-Q4_K_M-00001-of-00002.gguf", "model-Q4_K_M-00002-of-00002.gguf"}
	for _, name := range names {
		writeSelectionFile(t, groupDir, name)
	}
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "split/"+names[0])
	s.selectedDeleteHooks.removeEntry = func(parent *os.Root, name string) error {
		if name == names[1] {
			return errors.New("injected unlink failure")
		}
		return parent.Remove(name)
	}
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusMultiStatus {
		t.Fatalf("partial delete status=%d body=%s, want 207", w.Code, w.Body.String())
	}
	var result selectedDeleteResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Removed) != 1 || len(result.Remaining) != 1 {
		t.Fatalf("partial response does not match effects: %+v", result)
	}
	if _, err := os.Lstat(filepath.Join(groupDir, names[1])); err != nil {
		t.Fatalf("failed member was removed: %v", err)
	}
	if info, err := os.Lstat(groupDir); err != nil || !info.IsDir() {
		t.Errorf("directory holding the failed member was pruned: info=%v err=%v", info, err)
	}
}

// A cache-realm writer in the friendly-view model folder refuses the prune too:
// the friendly view is written by cache-owned friendly links, so the local
// branch may not rely on the flat realm alone.
func TestSelectedLocalDeletePruneRefusesCacheRealmWriter(t *testing.T) {
	cacheRoot := t.TempDir()
	modelDir := filepath.Join(cacheRoot, "models", "owner", "model")
	writeSelectionFile(t, modelDir, "model-Q4_K_M.gguf")
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	admission, err := hfdownloader.OpenCacheAdmission(context.Background(), cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	writerRelease, err := admission.AdmitFileWrite(context.Background(), filepath.Join(modelDir, "sibling-Q5_K_M.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	defer writerRelease()
	body := selectedGroupRequest(t, s, "owner/model", filepath.Join(cacheRoot, "models"), "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(modelDir, "model-Q4_K_M.gguf")); !os.IsNotExist(err) {
		t.Errorf("selected file remains: %v", err)
	}
	if info, err := os.Lstat(modelDir); err != nil || !info.IsDir() {
		t.Errorf("friendly-view model folder under a cache-realm writer was pruned: info=%v err=%v", info, err)
	}
}

// The boundary projection walks existing ancestors by filesystem identity, so
// an aliased spelling still yields the real relative boundary and a configured
// root above the tree is not projected.
func TestConfiguredTreeBoundaryProjectsByIdentity(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "cache", "models")
	model := filepath.Join(tree, "owner", "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	symlinkOrSkip(t, tree, alias)
	parts, contained, ok := relativeComponentsByIdentity(tree, filepath.Join(alias, "owner", "model", "missing"))
	if !ok || !contained {
		t.Fatalf("aliased boundary not projected: parts=%v contained=%t ok=%t", parts, contained, ok)
	}
	want := []string{"owner", "model", "missing"}
	if len(parts) != len(want) {
		t.Fatalf("projected components=%v, want %v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("projected components=%v, want %v", parts, want)
		}
	}
	if _, contained, ok := relativeComponentsByIdentity(tree, base); !ok || contained {
		t.Fatalf("a root above the tree must not be projected: contained=%t ok=%t", contained, ok)
	}
}

// A flat writer in the friendly tree refuses the HF friendly prune: the same
// tree can be a flat download destination as well as a cache-owned friendly
// view, so the prune needs both realms.
func TestSelectedHFDeletePruneRefusesFlatWriterInFriendlyTree(t *testing.T) {
	cacheRoot := t.TempDir()
	s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
	rd, err := s.snapshotConfig().cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	storeTestFile(t, rd, "model-Q4_K_M.gguf", "version-a", "gguf")
	flat, err := hfdownloader.OpenFlatAdmission(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	writerRelease, err := flat.AdmitFileWrites(context.Background(), []string{filepath.Join(rd.FriendlyPath(), "sibling-Q5_K_M.gguf")})
	if err != nil {
		t.Fatal(err)
	}
	defer writerRelease()
	body := selectedGroupRequest(t, s, "owner/model", rd.Path(), "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if info, err := os.Lstat(rd.FriendlyPath()); err != nil || !info.IsDir() {
		t.Errorf("friendly model directory under a flat writer was pruned: info=%v err=%v", info, err)
	}
}

// A local scan root can point into the HF cache, making a snapshot commit
// directory look like an owner/model folder. Its cleanup belongs to the HF
// branch, so the local prune must leave it alone.
func TestSelectedLocalDeleteSkipsPruneInsideHubTree(t *testing.T) {
	cacheRoot := t.TempDir()
	commitDir := filepath.Join(cacheRoot, "hub", "models--owner--model", "snapshots", "version-a")
	writeSelectionFile(t, commitDir, "model-Q4_K_M.gguf")
	s := newTestServerWithConfig(t, Config{
		CacheDir:      cacheRoot,
		LocalScanDirs: []string{filepath.Join(cacheRoot, "hub", "models--owner--model")},
	})
	body := selectedGroupRequest(t, s, "snapshots/version-a", commitDir, "model-Q4_K_M.gguf")
	w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(commitDir, "model-Q4_K_M.gguf")); !os.IsNotExist(err) {
		t.Errorf("selected file remains: %v", err)
	}
	if info, err := os.Lstat(commitDir); err != nil || !info.IsDir() {
		t.Errorf("snapshot commit directory was pruned by the local branch: info=%v err=%v", info, err)
	}
}

// A settings write queued behind the handler's config read lock must not
// deadlock the prune: the handler may not take the same read lock again.
func TestSelectedLocalDeletePruneDoesNotReenterConfigLock(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	writeSelectionFile(t, filepath.Join(repoDir, "nested"), "model-Q4_K_M.gguf")
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	writerDone := make(chan struct{})
	s.selectedDeleteHooks.afterReservation = func() {
		go func() {
			s.configMu.Lock()
			s.configMu.Unlock()
			close(writerDone)
		}()
		// The handler already holds the read lock; give the writer time to
		// queue for the write lock before the prune runs.
		time.Sleep(100 * time.Millisecond)
	}
	body := selectedGroupRequest(t, s, "owner/model", root, "nested/model-Q4_K_M.gguf")
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	request := httptest.NewRequest(http.MethodDelete, "/api/cache-selection", strings.NewReader(string(body)))
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, request)
		response <- recorder
	}()
	select {
	case recorder := <-response:
		if recorder.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("selected-delete prune deadlocked on the recursive config read lock")
	}
	select {
	case <-writerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("settings writer never acquired the config lock")
	}
}

// A friendly-view model folder emptied down to this repository's manifest is
// removed together with the manifest; a manifest of another repository keeps
// the folder.
func TestSelectedLocalDeletePruneRemovesOnlyOwnedManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   string
		remove bool
	}{
		{name: "own manifest", repo: "owner/model", remove: true},
		{name: "foreign manifest", repo: "other/model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheRoot := t.TempDir()
			modelDir := filepath.Join(cacheRoot, "models", "owner", "model")
			writeSelectionFile(t, modelDir, "model-Q4_K_M.gguf")
			s := newTestServerWithConfig(t, Config{CacheDir: cacheRoot})
			manifest := &hfdownloader.DownloadManifest{Version: "1.0", Type: "model", Repo: tc.repo, Branch: "main", Commit: "commit"}
			if _, err := manifest.Write(modelDir); err != nil {
				t.Fatal(err)
			}
			body := selectedGroupRequest(t, s, "owner/model", filepath.Join(cacheRoot, "models"), "model-Q4_K_M.gguf")
			w := cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
			if w.Code != http.StatusOK {
				t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
			}
			manifestPath := filepath.Join(modelDir, hfdownloader.ManifestFilename)
			if tc.remove {
				if _, err := os.Lstat(modelDir); !os.IsNotExist(err) {
					t.Errorf("emptied friendly model folder with its own manifest remains: %v", err)
				}
				if _, err := os.Lstat(manifestPath); !os.IsNotExist(err) {
					t.Errorf("own manifest remains: %v", err)
				}
				return
			}
			if _, err := os.Lstat(manifestPath); err != nil {
				t.Errorf("foreign manifest was removed: %v", err)
			}
			if info, err := os.Lstat(modelDir); err != nil || !info.IsDir() {
				t.Errorf("folder holding a foreign manifest was removed: info=%v err=%v", info, err)
			}
		})
	}
}

// A configured relative local root keeps its expected-identity guard: the
// prune resolves candidates as absolute paths, so the caller's identity map
// must be keyed in that same namespace.
func TestSelectedLocalDeletePruneBindsRelativeModelRoot(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	root := "local-root"
	repoDir := filepath.Join(root, "owner", "model")
	memberDir := filepath.Join(repoDir, "nested")
	writeSelectionFile(t, memberDir, "model-Q4_K_M.gguf")
	moved := filepath.Join(repoDir, "nested-moved")
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "nested/model-Q4_K_M.gguf")
	swapped := false
	s.selectedDeleteHooks.removeEntry = func(parent *os.Root, name string) error {
		if err := parent.Remove(name); err != nil {
			return err
		}
		if !swapped {
			swapped = true
			requireReplacementFixtureOperation(t, os.Rename(memberDir, moved))
			requireReplacementFixtureOperation(t, os.MkdirAll(memberDir, 0o755))
		}
		return nil
	}
	_ = cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if !swapped {
		t.Fatal("fixture never replaced the selected entry's parent")
	}
	if info, err := os.Lstat(memberDir); err != nil || !info.IsDir() {
		t.Fatalf("replacement under the relative model root was pruned: info=%v err=%v", info, err)
	}
}

// Every parent component captured by the pin containers carries its identity
// into the prune: a nested directory replaced after the unlink is kept, not
// only the removed entry's immediate parent.
func TestSelectedLocalDeletePruneBindsNestedParentIdentities(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "owner", "model")
	nested := filepath.Join(repoDir, "a", "b")
	writeSelectionFile(t, nested, "model-Q4_K_M.gguf")
	moved := filepath.Join(repoDir, "a-moved")
	s := newTestServerWithConfig(t, Config{CacheDir: filepath.Join(t.TempDir(), "cache"), LocalScanDirs: []string{root}})
	body := selectedGroupRequest(t, s, "owner/model", root, "a/b/model-Q4_K_M.gguf")
	swapped := false
	s.selectedDeleteHooks.removeEntry = func(parent *os.Root, name string) error {
		if err := parent.Remove(name); err != nil {
			return err
		}
		if !swapped {
			swapped = true
			requireReplacementFixtureOperation(t, os.Rename(filepath.Join(repoDir, "a"), moved))
			requireReplacementFixtureOperation(t, os.MkdirAll(filepath.Join(repoDir, "a"), 0o755))
		}
		return nil
	}
	_ = cacheRequest(t, s, http.MethodDelete, "/api/cache-selection", string(body))
	if !swapped {
		t.Fatal("fixture never replaced the selected entry's nested parent")
	}
	if info, err := os.Lstat(filepath.Join(repoDir, "a")); err != nil || !info.IsDir() {
		t.Fatalf("replaced intermediate parent was pruned: info=%v err=%v", info, err)
	}
}
