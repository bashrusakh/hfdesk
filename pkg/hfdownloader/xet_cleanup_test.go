// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Explicit-cancel cleanup of a preserved Xet pair: the established
// CleanupPartialsOnCancel policy decides whether cleanup runs, and ownership
// decides whether the pair may be removed.

import (
	"os"
	"path/filepath"
	"testing"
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
