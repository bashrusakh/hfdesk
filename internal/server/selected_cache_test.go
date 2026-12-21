// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

func TestSelectedCacheVersions(t *testing.T) {
	root, route := t.TempDir(), t.TempDir()
	cfg := Config{
		CacheDir:       root,
		DownloadRoutes: map[string]string{"llm": route},
		LocalScanDirs:  []string{filepath.Join(route, "owner")},
	}
	rd, err := cfg.cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	if err := rd.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	old, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	link := func(dir, name, digest string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(rd.BlobPath(digest), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, digest := range []string{old, next} {
		if err := os.WriteFile(rd.BlobPath(digest), []byte("abcd"), 0o600); err != nil {
			t.Fatal(err)
		}
		link(filepath.Join(rd.SnapshotsDir(), digest[:40]), "model.gguf", digest)
	}
	link(rd.FriendlyPath(), "other.gguf", old)
	gitBlob := strings.Repeat("c", 40)
	if err := os.WriteFile(rd.BlobPath(gitBlob), []byte("config"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(rd.SnapshotsDir(), next[:40])
	link(snapshot, "config.json", gitBlob)
	if err := os.Symlink(rd.BlobPath(gitBlob), filepath.Join(snapshot, "tokenizer.json")); err != nil {
		t.Logf("symlinks unavailable: %v", err)
	}
	nested := filepath.Join(rd.FriendlyPath(), "nested")
	cfg.LocalScanDirs = append(cfg.LocalScanDirs, filepath.Dir(rd.FriendlyPath()), nested)
	link(nested, "unrelated.gguf", old)
	if err := rd.WriteRef("main", next[:40]); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(route, "owner", "model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model.gguf"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestServerWithConfig(t, cfg)
	const url = "/api/cache/owner/model?type=model&destination=selected"
	read := func(query string) map[string]CachedFileInfo {
		t.Helper()
		w := cacheRequest(t, s, "GET", url+query, "")
		var response struct {
			Files []CachedFileInfo `json:"files"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatalf("cache response %d: %s", w.Code, w.Body.String())
		}
		result := make(map[string]CachedFileInfo)
		for _, file := range response.Files {
			result[file.Name] = file
		}
		return result
	}
	if got := read(""); got["model.gguf"].SHA256 != next || got["other.gguf"].SHA256 != old || got["config.json"].Size != 6 || got["config.json"].SHA256 != "" || got[filepath.Join("nested", "unrelated.gguf")].Name != "" {
		t.Fatalf("expected main plus previously installed artifact, got %+v", got)
	}
	if _, err := os.Lstat(filepath.Join(snapshot, "tokenizer.json")); err == nil {
		if got := read("")["tokenizer.json"]; got.Size != 6 || got.SHA256 != "" {
			t.Fatalf("published Git-blob symlink missing: %+v", got)
		}
	}
	if got := read("&routeKey=llm%2Fgguf"); len(got) != 1 || got["model.gguf"].Size != 5 || got["model.gguf"].SHA256 != "" {
		t.Fatalf("expected only the selected local copy, got %+v", got)
	}
	if err := os.Remove(filepath.Join(dir, "model.gguf")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := read("&routeKey=llm%2Fgguf"); len(got) != 0 {
		t.Fatalf("unrelated directory exposed: %+v", got)
	}
	// Imported non-GGUF weights qualify without an advisory digest.
	for _, name := range []string{"pytorch_model.bin", "weights.pt", "weights.pth", "model.onnx"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("weights"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := read("&routeKey=llm%2Fgguf")[name]; got.Size != 7 || got.SHA256 != "" {
			t.Fatalf("imported %s missing from selected inventory: %+v", name, got)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(rd.BlobPath(old), filepath.Join(dir, "model.gguf")); err == nil {
		if got := read("&routeKey=llm%2Fgguf")["model.gguf"]; got.Size != 4 {
			t.Fatalf("local linked weight missing: %+v", got)
		}
	}
	if w := cacheRequest(t, s, "GET", url+"&routeKey=invalid", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid route returned %d", w.Code)
	}
}

func TestSelectedDatasetFriendlyRoots(t *testing.T) {
	cfg := Config{CacheDir: t.TempDir()}
	rd, err := cfg.cache().Repo("owner/dataset", hfdownloader.RepoTypeDataset)
	if err != nil {
		t.Fatal(err)
	}
	dir := rd.FriendlyPath()
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "train.parquet"), filepath.Join(nested, "unrelated.parquet")} {
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.LocalScanDirs = []string{filepath.Dir(dir), nested}
	files, err := selectedCacheFiles(cfg, "owner/dataset", hfdownloader.RepoTypeDataset, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "train.parquet" {
		t.Fatalf("selected dataset should retain its friendly files without nested roots: %+v", files)
	}
}

func TestSelectedCacheWithoutRefsUsesOneSnapshot(t *testing.T) {
	cfg := Config{CacheDir: t.TempDir()}
	rd, err := cfg.cache().Repo("owner/model", hfdownloader.RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	for i, commit := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		dir, err := rd.SnapshotDir(commit)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		name := []string{"first.gguf", "second.gguf"}[i]
		if err := os.WriteFile(filepath.Join(dir, name), []byte("weights"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := selectedCacheFiles(cfg, "owner/model", hfdownloader.RepoTypeModel, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "first.gguf" {
		t.Fatalf("expected one deterministic snapshot, got %+v", files)
	}
}
