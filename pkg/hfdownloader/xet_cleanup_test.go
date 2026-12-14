// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Explicit-cancel cleanup of a preserved Xet pair: the established
// CleanupPartialsOnCancel policy decides whether cleanup runs, and ownership
// decides whether the pair may be removed.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCancelCleanupXetPairOwnership(t *testing.T) {
	payload := []byte("xet cancel cleanup payload")
	units := []RangeProgress{{Start: 0, End: int64(len(payload)) - 1}}
	tests := []struct {
		name      string
		cleanup   bool
		foreign   bool
		preserved bool
	}{
		{"policy on removes an owned pair", true, false, false},
		{"policy on preserves a foreign pair", true, true, true},
		{"policy off preserves an owned pair", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "model.bin")
			it := xetDownloadItem(payload)
			job := Job{Repo: "owner/repo"}
			if tt.foreign {
				seedForeignXetResumePair(t, dst+".incomplete", it, job, xetTestCommit, units)
			} else {
				seedXetResumePair(t, dst+".incomplete", it, job, xetTestCommit, units)
			}
			domain := acquireTestDomain(t, dst)
			cfg := Settings{OutputDir: root}
			if tt.cleanup {
				cfg.CleanupPartialsOnCancel = func() bool { return true }
			}

			cleanupPartialsOnCancel(cfg, dst, domain)

			for _, p := range []string{dst + ".incomplete", dst + ".incomplete.meta"} {
				_, err := os.Stat(p)
				if preserved := err == nil; preserved != tt.preserved {
					t.Errorf("%s preserved = %v, want %v (stat err %v)", filepath.Base(p), preserved, tt.preserved, err)
				}
			}
		})
	}
}

// A direct cancel during an active Xet transfer follows the same policy as the
// HTTP route: an explicit cancel with cleanup enabled removes the owned pair,
// while a disabled policy, an internal abort, or a foreign owner preserves it.
func TestDownloadXetCancelCleanupPolicy(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	tests := []struct {
		name      string
		policy    bool
		abort     bool
		foreign   bool
		preserved bool
	}{
		{"policy on removes an owned pair", true, false, false, false},
		{"policy off preserves an owned pair", false, false, false, true},
		{"internal abort preserves an owned pair", true, true, false, true},
		{"foreign pair is preserved", true, false, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
			cacheDir := t.TempDir()
			repo := ownershipContractRepo(t, cacheDir)
			cfg := xetCacheSettings(cacheDir, srv.URL)
			if tt.policy {
				cfg.CleanupPartialsOnCancel = func() bool { return true }
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			ready := make(chan xetUnit, 1)
			cfg.xet = xetTestTransport(&blockingXetDriver{payload: payload, ready: ready})
			result := make(chan ownershipContractOutcome, 1)
			go func() { result <- runOwnershipContractDownload(ctx, cfg) }()

			select {
			case <-ready:
			case <-time.After(60 * time.Second):
				t.Fatal("the driver never checkpointed its first unit")
			}
			if tt.foreign {
				// The record of this live run carries the current fence, and an
				// exact fence is ownership proof by design: clear it and the
				// self identity to model a pair whose owner is unproven here.
				meta, err := readStagingMeta(repo.IncompleteMetaPath(sha))
				if err != nil {
					t.Fatal(err)
				}
				meta.Instance = "foreign-instance"
				meta.Host = "foreign-host"
				meta.PID = 1
				meta.LockFenced = false
				meta.OwnershipFence = ""
				if err := writeStagingMeta(repo.IncompleteMetaPath(sha), meta); err != nil {
					t.Fatal(err)
				}
			}
			if tt.abort {
				cancel(abortError(errors.New("injected internal abort")))
			} else {
				cancel(nil)
			}
			out := <-result
			if !errors.Is(out.err, context.Canceled) {
				t.Fatalf("Download error = %v, want cancellation", out.err)
			}
			for _, p := range []string{repo.IncompletePath(sha), repo.IncompleteMetaPath(sha)} {
				_, err := os.Stat(p)
				if preserved := err == nil; preserved != tt.preserved {
					t.Errorf("%s preserved = %v, want %v (stat err %v)", filepath.Base(p), preserved, tt.preserved, err)
				}
			}
		})
	}
}
