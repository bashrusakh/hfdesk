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
	cfg := Config{CacheDir: root, DownloadRoutes: map[string]string{"llm": route}}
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
	if got := read(""); len(got) != 2 || got["model.gguf"].SHA256 != next || got["other.gguf"].SHA256 != old {
		t.Fatalf("expected main plus previously installed artifact, got %+v", got)
	}
	if got := read("&routeKey=llm%2Fgguf"); len(got) != 1 || got["model.gguf"].Size != 5 || got["model.gguf"].SHA256 != "" {
		t.Fatalf("expected only the selected local copy, got %+v", got)
	}
	if w := cacheRequest(t, s, "GET", url+"&routeKey=invalid", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid route returned %d", w.Code)
	}
}
