// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
	"github.com/bashrusakh/hfdesk/pkg/smartdl"
)

// selectedCacheFiles serves analysis only. Library discovery can search all
// roots, but an update must inspect the destination the job will write.
func selectedCacheFiles(cfg Config, repo string, kind hfdownloader.RepoType, route string) ([]CachedFileInfo, error) {
	_, local, _, err := resolveDownloadDestination(cfg, DownloadRequest{
		Repo: repo, Dataset: kind == hfdownloader.RepoTypeDataset, RouteKey: route,
	})
	if err != nil {
		return nil, err
	}
	files := []CachedFileInfo{}
	roots := localCacheRoots(cfg.cacheRoot(), cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes)
	if local != "" {
		dir, err := hfdownloader.DestinationBase(local, repo)
		if err != nil {
			return nil, err
		}
		// Only boundaries strictly below the selected repository can exclude its files.
		root := localCacheRoot{Path: dir}
		excluded := root.excludedSubroots(roots)
		metadata := hfdownloader.DefaultOwnershipDir()
		err = walkLocalCacheRepo(dir, excluded, func(path string, info os.FileInfo, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || info.IsDir() {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				info, err = os.Stat(path)
				if err != nil {
					return nil
				}
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			name, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			if inCacheBlobsNamespace(dir, name) && isBlobStagingArtifactName(filepath.Base(path)) {
				return nil
			}
			files = append(files, CachedFileInfo{
				Name: name, Size: info.Size(), SHA256: hfdownloader.LocalFileVersion(metadata, path, info),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
		// Model inventory requires a recognized weight or a recorded download.
		// Dataset layouts have no universal weight/file extension.
		if kind == hfdownloader.RepoTypeModel {
			for _, file := range files {
				// WeightFileModelKey reports recognized weight formats even
				// when their names cannot be reduced to a unique model key.
				// GGUF companions also count as selectable artifacts.
				_, weight, _ := smartdl.WeightFileModelKey(file.Name)
				if file.SHA256 != "" || weight || smartdl.IsGGUFFileName(file.Name) {
					return files, nil
				}
			}
			return []CachedFileInfo{}, nil
		}
		return files, nil
	}

	cache := cfg.cache()
	rd, err := cache.Repo(repo, kind)
	if err != nil {
		return nil, err
	}
	// Index published blobs once. SameFile covers symlinks and hard links
	// without trusting arbitrary link targets or hashing model weights.
	type stamp struct{ size, mtime int64 }
	key := func(info os.FileInfo) stamp {
		return stamp{info.Size(), info.ModTime().UnixNano()}
	}
	blobs := make(map[stamp][]os.FileInfo)
	entries, err := os.ReadDir(rd.BlobsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if isBlobStagingArtifactName(entry.Name()) {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			blobs[key(info)] = append(blobs[key(info)], info)
		}
	}

	// Selective downloads from different commits coexist in the friendly
	// view. Fall back to the referenced snapshot for Hub-only entries.
	seen := make(map[string]bool)
	collect := func(dir string, excluded []string) error {
		return walkLocalCacheRepo(dir, excluded, func(path string, info os.FileInfo, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || info.IsDir() {
				return err
			}
			name, err := filepath.Rel(dir, path)
			if err != nil || seen[name] || name == hfdownloader.ManifestFilename {
				return err
			}
			target, err := os.Stat(path)
			if err != nil || !target.Mode().IsRegular() {
				return nil
			}
			file := CachedFileInfo{Name: name, Size: target.Size()}
			published := false
			for _, blob := range blobs[key(target)] {
				if os.SameFile(target, blob) {
					published = true
					if _, err := hex.DecodeString(blob.Name()); len(blob.Name()) == 64 && err == nil {
						file.SHA256 = blob.Name()
					}
					break
				}
			}
			if info.Mode()&os.ModeSymlink != 0 && !published {
				return nil
			}
			seen[name] = true
			files = append(files, file)
			return nil
		})
	}
	friendly := localCacheRoot{Path: rd.FriendlyPath()}
	if err := collect(friendly.Path, friendly.excludedSubroots(roots)); err != nil {
		return nil, err
	}
	snapshots, err := rd.ListSnapshots()
	if err != nil {
		return nil, err
	}
	commit, err := rd.ReadRef("main")
	if err != nil {
		return nil, err
	}
	if commit == "" {
		commit, err = rd.ReadRef("master")
		if err != nil {
			return nil, err
		}
	}
	// With no ref, preserve the legacy first-snapshot fallback. ListSnapshots
	// follows os.ReadDir ordering, so this is deterministic without merging revisions.
	if commit == "" && len(snapshots) > 0 {
		commit = snapshots[0]
	}
	for _, snapshot := range snapshots {
		if snapshot == commit {
			dir, err := rd.SnapshotDir(snapshot)
			if err != nil {
				return nil, err
			}
			err = collect(dir, nil)
			return files, err
		}
	}
	return files, nil
}
